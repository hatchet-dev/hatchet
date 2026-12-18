package middleware

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/internal/services/shared/routing"
	"github.com/hatchet-dev/hatchet/internal/services/shared/runtoken"
	"github.com/hatchet-dev/hatchet/pkg/analytics"
	pkgauthz "github.com/hatchet-dev/hatchet/pkg/auth/authz"
	authtoken "github.com/hatchet-dev/hatchet/pkg/auth/token"
	"github.com/hatchet-dev/hatchet/pkg/config/server"
	"github.com/hatchet-dev/hatchet/pkg/repository/fairpool"
)

type GRPCAuthN struct {
	config *server.ServerConfig

	l *zerolog.Logger
}

func NewAuthN(config *server.ServerConfig) *GRPCAuthN {
	return &GRPCAuthN{
		config: config,
		l:      config.Logger,
	}
}

// Middleware validates the bearer token in header and returns ctx carrying the tenant, its engine,
// the token id and the call source. It runs from the request gate, before any message is read.
func (a *GRPCAuthN) Middleware(ctx context.Context, header http.Header) (context.Context, error) {
	forbidden := connect.NewError(connect.CodeUnauthenticated, errors.New("invalid auth token"))
	token, err := bearerToken(header)

	if err != nil {
		a.l.Debug().Ctx(ctx).Err(err).Msgf("error getting bearer token from request: %s", err)
		return nil, forbidden
	}

	tenantId, tokenUUID, err := a.config.Auth.JWTManager.ValidateTenantToken(ctx, token)

	if errors.Is(err, authtoken.ErrCouldNotReadTokenFromDatabase) {
		return nil, a.couldNotCheckToken(ctx, err)
	}

	if err != nil {
		a.l.Debug().Ctx(ctx).Err(err).Msgf("error validating tenant token: %s", err)

		return nil, forbidden
	}

	dbToken, err := a.config.V1.APIToken().GetAPITokenById(ctx, tokenUUID)
	if err != nil {
		return nil, forbidden
	}
	ctx = context.WithValue(ctx, analytics.APITokenIDKey, tokenUUID)
	ctx = context.WithValue(ctx, analytics.TenantIDKey, tenantId)

	source := analytics.SourceGRPC
	if vals := header.Values(analytics.SourceMetadataKey); len(vals) > 0 {
		source = analytics.Source(vals[0])
	}
	ctx = context.WithValue(ctx, analytics.SourceKey, source)

	queriedTenant, err := a.config.V1.Tenant().GetTenantByID(ctx, tenantId)

	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, a.couldNotCheckToken(ctx, err)
	}

	if err != nil {
		a.l.Debug().Ctx(ctx).Err(err).Msgf("error getting tenant by id: %s", err)
		return nil, forbidden
	}

	principal, err := pkgauthz.TokenPrincipalFromRow(tokenUUID, tenantId, dbToken.ReadOnly, dbToken.Capabilities, dbToken.RunContext)
	if err != nil {
		a.l.Error().Ctx(ctx).Err(err).Msg("could not decode the run context of the token")
		return nil, forbidden
	}

	if err := runtoken.CheckOwningRun(ctx, a.config.V1, principal); err != nil {
		if errors.Is(err, runtoken.ErrRunEnded) {
			return nil, connect.NewError(connect.CodeUnauthenticated, err)
		}

		return nil, a.couldNotCheckToken(ctx, err)
	}

	ctx = pkgauthz.WithPrincipal(ctx, principal)
	ctx = routing.WithV2(ctx, queriedTenant.IsV2())

	return context.WithValue(ctx, "tenant", queriedTenant), nil
}

func (a *GRPCAuthN) couldNotCheckToken(ctx context.Context, err error) error {
	var limitErr *fairpool.LimitError
	if ctx.Err() != nil || errors.As(err, &limitErr) {
		return expectedStatus(ctx, err)
	}

	a.l.Error().Ctx(ctx).Err(err).Msg("could not check auth token against the database")

	return connect.NewError(connect.CodeInternal, errors.New("An internal error occurred."))
}

// bearerToken extracts the token from the first authorization header value. The scheme is
// matched case-insensitively.
func bearerToken(header http.Header) (string, error) {
	vals := header.Values("Authorization")
	if len(vals) == 0 {
		return "", errors.New("request unauthenticated with bearer")
	}

	scheme, token, found := strings.Cut(vals[0], " ")
	if !found {
		return "", errors.New("bad authorization string")
	}

	if !strings.EqualFold(scheme, "bearer") {
		return "", errors.New("request unauthenticated with bearer")
	}

	return token, nil
}
