package token

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/tink-crypto/tink-go/jwt"

	"github.com/hatchet-dev/hatchet/internal/permissions"
	"github.com/hatchet-dev/hatchet/pkg/auth/authz"
	"github.com/hatchet-dev/hatchet/pkg/encryption"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
)

var ErrCouldNotReadTokenFromDatabase = errors.New("could not read token from database")

type JWTManager interface {
	GenerateTenantToken(ctx context.Context, tenantId uuid.UUID, name string, internal bool, readOnly bool, expires *time.Time, opts ...GenerateOption) (*Token, error)
	ValidateTenantToken(ctx context.Context, token string) (uuid.UUID, uuid.UUID, error)
}

type TokenOpts struct {
	Issuer               string
	Audience             string
	ServerURL            string
	GRPCBroadcastAddress string
}

type jwtManagerImpl struct {
	encryption encryption.EncryptionService
	opts       *TokenOpts
	tokenRepo  v1.APITokenRepository
	verifier   *cachingVerifier
}

func NewJWTManager(encryptionSvc encryption.EncryptionService, tokenRepo v1.APITokenRepository, opts *TokenOpts) (JWTManager, error) {
	verifier, err := jwt.NewVerifier(encryptionSvc.GetPublicJWTHandle())

	if err != nil {
		return nil, fmt.Errorf("failed to create JWT Verifier: %v", err)
	}

	tokenVerifier, err := newCachingVerifier(verifier)

	if err != nil {
		return nil, err
	}

	return &jwtManagerImpl{
		encryption: encryptionSvc,
		opts:       opts,
		tokenRepo:  tokenRepo,
		verifier:   tokenVerifier,
	}, nil
}

type generateOpts struct {
	tokenID         *uuid.UUID
	capabilities    []string
	hasCapabilities bool
	runContext      *authz.RunContext
	ephemeral       bool
}

// GenerateOption is variadic so callers in other repos keep compiling when options are added.
type GenerateOption func(*generateOpts)

// WithTokenID reserves the identity for a create request so its caller can
// revoke an undelivered token even when the create response is lost. The
// insert must still succeed; this never reissues an existing token.
func WithTokenID(id uuid.UUID) GenerateOption {
	return func(o *generateOpts) { o.tokenID = &id }
}

func WithCapabilities(capabilities []string) GenerateOption {
	return func(o *generateOpts) {
		o.capabilities = capabilities
		o.hasCapabilities = true
	}
}

func WithRunContext(rc authz.RunContext) GenerateOption {
	return func(o *generateOpts) {
		o.runContext = &rc
	}
}

func WithEphemeral() GenerateOption {
	return func(o *generateOpts) {
		o.ephemeral = true
	}
}

var (
	ErrInvalidCapabilities = errors.New("invalid capabilities")
	errInvalidRunContext   = errors.New("invalid run context")
)

func ValidateCapabilities(capabilities []string) error {
	if len(capabilities) == 0 {
		return fmt.Errorf("%w: capabilities cannot be empty; omit them to grant all", ErrInvalidCapabilities)
	}

	seen := make(map[string]struct{}, len(capabilities))

	for _, c := range capabilities {
		if _, dup := seen[c]; dup {
			return fmt.Errorf("%w: capability %q is listed more than once", ErrInvalidCapabilities, c)
		}

		seen[c] = struct{}{}

		ok, err := permissions.TokenCapabilityExists(c)
		if err != nil {
			return err
		}

		if !ok {
			return fmt.Errorf("%w: unknown capability %q", ErrInvalidCapabilities, c)
		}
	}

	return nil
}

type Token struct {
	TokenId   uuid.UUID
	ExpiresAt time.Time
	Token     string
}

func (j *jwtManagerImpl) createToken(ctx context.Context, tenantId uuid.UUID, name string, id *uuid.UUID, expires *time.Time) (*Token, error) {
	// Retrieve the JWT Signer primitive from privateKeysetHandle.
	signer, err := jwt.NewSigner(j.encryption.GetPrivateJWTHandle())

	if err != nil {
		return nil, fmt.Errorf("failed to create JWT Signer: %v", err)
	}

	tokenId, expiresAt, opts := j.getJWTOptionsForTenant(tenantId, id, expires)

	rawJWT, err := jwt.NewRawJWT(opts)

	if err != nil {
		return nil, fmt.Errorf("failed to create raw JWT: %v", err)
	}

	token, err := signer.SignAndEncode(rawJWT)

	if err != nil {
		return nil, fmt.Errorf("failed to sign and encode JWT: %v", err)
	}

	return &Token{
		TokenId:   tokenId,
		ExpiresAt: expiresAt,
		Token:     token,
	}, nil
}

func (j *jwtManagerImpl) GenerateTenantToken(ctx context.Context, tenantId uuid.UUID, name string, internal bool, readOnly bool, expires *time.Time, opts ...GenerateOption) (*Token, error) {
	var o generateOpts
	for _, opt := range opts {
		opt(&o)
	}

	var runContext []byte

	switch {
	case o.runContext != nil:
		if o.runContext.RunID == uuid.Nil || len(o.runContext.Workflows) == 0 {
			return nil, fmt.Errorf("%w: a run token needs the owning run id and a workflow list", errInvalidRunContext)
		}

		encoded, err := json.Marshal(o.runContext)
		if err != nil {
			return nil, fmt.Errorf("failed to encode run context: %w", err)
		}

		runContext = encoded
		internal = true
		o.ephemeral = true
		o.capabilities = []string{authz.RunTokenCapability}
	// An explicit empty list is a caller mistake, not a request for every capability.
	case o.hasCapabilities:
		if err := ValidateCapabilities(o.capabilities); err != nil {
			return nil, err
		}
	// The read-only flag only narrows gRPC, so storing "all" beside it would open every REST operation.
	case readOnly:
		o.capabilities = []string{authz.ReadOnlyCapability}
	default:
		o.capabilities = []string{authz.AllCapabilities}
	}

	token, err := j.createToken(ctx, tenantId, name, o.tokenID, expires)
	if err != nil {
		return nil, err
	}

	// write the token to the database
	_, err = j.tokenRepo.CreateAPIToken(ctx, &v1.CreateAPITokenOpts{
		ID:           token.TokenId,
		ExpiresAt:    token.ExpiresAt,
		TenantId:     &tenantId,
		Name:         &name,
		Internal:     internal,
		ReadOnly:     readOnly,
		Capabilities: o.capabilities,
		RunContext:   runContext,
		Ephemeral:    o.ephemeral,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to write token to database: %v", err)
	}

	return token, nil
}

func (j *jwtManagerImpl) ValidateTenantToken(ctx context.Context, token string) (tenantId uuid.UUID, tokenUUID uuid.UUID, err error) {
	// Verify the signed token.
	audience := j.opts.Audience

	validator, err := jwt.NewValidator(&jwt.ValidatorOpts{
		ExpectedAudience:      &audience,
		ExpectedIssuer:        &j.opts.Issuer,
		FixedNow:              time.Now(),
		ExpectIssuedInThePast: true,
	})

	if err != nil {
		return uuid.Nil, uuid.Nil, fmt.Errorf("failed to create JWT Validator: %v", err)
	}

	verifiedJwt, err := j.verifier.VerifyAndDecode(token, validator)

	if err != nil {
		return uuid.Nil, uuid.Nil, fmt.Errorf("failed to verify and decode JWT: %v", err)
	}

	// Read the token from the database and make sure it's not revoked
	if hasTokenId := verifiedJwt.HasStringClaim("token_id"); !hasTokenId {
		return uuid.Nil, uuid.Nil, fmt.Errorf("token does not have token_id claim")
	}

	tokenId, err := verifiedJwt.StringClaim("token_id")

	if err != nil {
		return uuid.Nil, uuid.Nil, fmt.Errorf("failed to read token_id claim: %v", err)
	}

	tokenIdUuid, err := uuid.Parse(tokenId)

	if err != nil {
		return uuid.Nil, uuid.Nil, fmt.Errorf("failed to parse token_id claim: %v", err)
	}

	// ensure the current server url matches the token, if present
	if hasServerURL := verifiedJwt.HasStringClaim("server_url"); hasServerURL {
		serverURL, err := verifiedJwt.StringClaim("server_url")

		if err != nil {
			return uuid.Nil, uuid.Nil, fmt.Errorf("failed to read server_url claim: %v", err)
		}

		if serverURL != j.opts.ServerURL {
			return uuid.Nil, uuid.Nil, fmt.Errorf("server_url claim does not match")
		}
	}

	// read the token from the database
	dbToken, err := j.tokenRepo.GetAPITokenById(ctx, tokenIdUuid)

	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, uuid.Nil, fmt.Errorf("token does not exist: %w", err)
	}

	if err != nil {
		return uuid.Nil, uuid.Nil, fmt.Errorf("%w: %w", ErrCouldNotReadTokenFromDatabase, err)
	}

	if dbToken.Revoked {
		return uuid.Nil, uuid.Nil, fmt.Errorf("token has been revoked")
	}

	if expiresAt := dbToken.ExpiresAt.Time; expiresAt.Before(time.Now().UTC()) {
		return uuid.Nil, uuid.Nil, fmt.Errorf("token has expired")
	}

	// ensure the subject of the token matches the tenantId
	if hasSubject := verifiedJwt.HasSubject(); !hasSubject {
		return uuid.Nil, uuid.Nil, fmt.Errorf("token does not have subject claim")
	}

	subject, err := verifiedJwt.Subject()

	if err != nil {
		return uuid.Nil, uuid.Nil, fmt.Errorf("failed to read subject claim: %v", err)
	}

	parsedSubject, err := uuid.Parse(subject)

	if err != nil {
		return uuid.Nil, uuid.Nil, fmt.Errorf("failed to parse subject claim: %v", err)
	}

	if dbToken.TenantId == nil || *dbToken.TenantId != parsedSubject {
		return uuid.Nil, uuid.Nil, fmt.Errorf("subject claim does not match token tenant_id")
	}

	return parsedSubject, dbToken.ID, nil
}

func (j *jwtManagerImpl) getJWTOptionsForTenant(tenantId uuid.UUID, id *uuid.UUID, expires *time.Time) (tokenId uuid.UUID, expiresAt time.Time, opts *jwt.RawJWTOptions) {

	if expires != nil {
		expiresAt = *expires
	} else {
		expiresAt = time.Now().Add(90 * 24 * time.Hour)
	}

	iAt := time.Now()
	audience := j.opts.Audience
	subject := tenantId
	issuer := j.opts.Issuer
	if id == nil {
		tokenId = uuid.New()
	} else {
		tokenId = *id
	}

	subjectString := subject.String()
	opts = &jwt.RawJWTOptions{
		IssuedAt:  &iAt,
		Audience:  &audience,
		Subject:   &subjectString,
		ExpiresAt: &expiresAt,
		Issuer:    &issuer,
		CustomClaims: map[string]interface{}{
			"token_id":               tokenId.String(),
			"server_url":             j.opts.ServerURL,
			"grpc_broadcast_address": j.opts.GRPCBroadcastAddress,
		},
	}

	return
}
