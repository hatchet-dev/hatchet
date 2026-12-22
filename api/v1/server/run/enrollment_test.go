//go:build !authdisabled

package run

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/pkg/auth/cookie"
	"github.com/hatchet-dev/hatchet/pkg/config/database"
	"github.com/hatchet-dev/hatchet/pkg/config/server"
	"github.com/hatchet-dev/hatchet/pkg/encryption"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/fairpool"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

type enrollmentRepo struct {
	repository.Repository
	tenants      enrollmentTenants
	installation installationRepo
}

func (r *enrollmentRepo) Tenant() repository.TenantRepository { return &r.tenants }
func (r *enrollmentRepo) User() repository.UserRepository     { return enrollmentUsers{} }
func (r *enrollmentRepo) Sync() repository.SyncRepository     { return r.installation }

type enrollmentTenants struct {
	repository.TenantRepository
	role enums.TenantMemberRole
}

func (r *enrollmentTenants) GetTenantByID(_ context.Context, id uuid.UUID) (*sqlcv1.Tenant, error) {
	return &sqlcv1.Tenant{ID: id}, nil
}

func (r *enrollmentTenants) GetTenantMemberByUserID(_ context.Context, tenant, user uuid.UUID) (*sqlcv1.PopulateTenantMembersRow, error) {
	return &sqlcv1.PopulateTenantMembersRow{TenantId: tenant, UserId: user, Role: r.role}, nil
}

type enrollmentUsers struct{ repository.UserRepository }

type installationRepo struct {
	repository.SyncRepository
	tenant, subject, local uuid.UUID
}

func (u installationRepo) AuthenticateShardCloudUser(_ context.Context, tenant, subject uuid.UUID) (*sqlcv1.User, error) {
	if tenant != u.tenant || subject != u.subject {
		return nil, pgx.ErrNoRows
	}
	return &sqlcv1.User{ID: u.local}, nil
}

func (enrollmentUsers) GetUserByID(_ context.Context, id uuid.UUID) (*sqlcv1.User, error) {
	return &sqlcv1.User{ID: id, EmailVerified: true}, nil
}

func (installationRepo) Pool() fairpool.Handle { return installationDB{} }

type installationDB struct{ fairpool.Handle }

func (db installationDB) QueryRow(context.Context, string, ...any) pgx.Row { return db }
func (installationDB) Scan(dest ...any) error {
	*dest[0].(*string) = "standalone"
	return dest[1].(*pgtype.Text).Scan("encrypted-seed")
}

type installationEncryption struct{ encryption.EncryptionService }

func (installationEncryption) DecryptString(string, string) (string, error) {
	return base64.RawURLEncoding.EncodeToString(make([]byte, ed25519.SeedSize)), nil
}

type dashboardExchange struct{ tenant, user uuid.UUID }

func (d dashboardExchange) ValidateExchangeToken(context.Context, string) (*uuid.UUID, *uuid.UUID, error) {
	return &d.tenant, &d.user, nil
}

func TestEnrollmentHTTP(t *testing.T) {
	l := zerolog.Nop()
	repo := &enrollmentRepo{}
	store, err := cookie.NewUserSessionStore(
		cookie.WithSessionRepository(struct {
			repository.UserSessionRepository
		}{}),
		cookie.WithCookieSecrets(uuid.NewString()[:32], uuid.NewString()[:32]),
		cookie.WithCookieDomain("localhost"),
	)
	require.NoError(t, err)
	config := &server.ServerConfig{
		Layer:        &database.Layer{V1: repo},
		Logger:       &l,
		SessionStore: store,
		Pylon:        &server.PylonConfig{},
		Encryption:   installationEncryption{},
		Auth:         server.AuthConfig{ConfigFile: server.ConfigFileAuth{BasicAuthEnabled: true}},
		Runtime: server.ConfigFileRuntime{
			AllowCreateTenant: true, AllowInvites: true, AllowSignup: true, AllowChangePassword: true,
			ServerURL: "https://api.private.test:8443/", GRPCBroadcastAddress: "grpc.private.test:7070",
		},
	}
	tenant, user := uuid.New(), uuid.New()
	tenantPath := "/api/v1/tenants/" + tenant.String()
	pairPath := tenantPath + "/cloud-enrollment"
	const cloud = "https://dashboard.example"

	e, err := NewAPIServer(config).getCoreEchoService()
	require.NoError(t, err)
	request := func(method, path, origin string, withSession, exchange bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Origin", origin)
		if withSession {
			session, err := store.Get(req, store.GetName())
			require.NoError(t, err)
			session.Values["authenticated"] = true
			session.Values["user_id"] = user.String()
		}
		if exchange {
			req.Header.Set("Authorization", "Bearer dashboard")
			req.Header.Set("X-Exchange-Token", "true")
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}

	repo.tenants.role = enums.TenantMemberRoleOWNER
	require.Equal(t, http.StatusNotFound, request("GET", pairPath, "", true, false).Code, "no enrollment hook on fleet API")

	var client *server.CloudBinding
	var lookupErr error
	config.Auth.CloudEnrollment = func(context.Context) (*server.CloudBinding, error) {
		return client, lookupErr
	}
	e, err = NewAPIServer(config).getCoreEchoService()
	require.NoError(t, err)
	repo.tenants.role = enums.TenantMemberRoleADMIN
	require.Equal(t, http.StatusUnauthorized, request("GET", pairPath, "", true, false).Code)
	repo.tenants.role = enums.TenantMemberRoleOWNER
	pair := request("GET", pairPath, "", true, false)
	require.Equal(t, http.StatusOK, pair.Code, pair.Body.String())
	require.Equal(t, "no-store", pair.Header().Get("Cache-Control"))
	var info map[string]string
	require.NoError(t, json.Unmarshal(pair.Body.Bytes(), &info))
	require.Len(t, info, 5)
	require.Equal(t, "https://api.private.test:8443", info["apiUrl"])
	require.Equal(t, "grpc.private.test:7070", info["grpcHostPort"])
	require.NotEmpty(t, info["publicKey"])
	require.NotEmpty(t, info["fingerprint"])
	require.Equal(t, "standalone", info["status"])
	for _, invalid := range [][2]string{
		{"http://localhost:8080", "127.0.0.1:7070"},
		{"https://user@api.private.test", "grpc.private.test:65536"},
		{"https://api.private.test?token=private", "grpc.private.test/path:443"},
	} {
		config.Runtime.ServerURL, config.Runtime.GRPCBroadcastAddress = invalid[0], invalid[1]
		pair := request("GET", pairPath, "", true, false)
		require.Equal(t, http.StatusOK, pair.Code)
		require.NotContains(t, pair.Body.String(), "apiUrl")
		require.NotContains(t, pair.Body.String(), "grpcHostPort")
	}
	config.Runtime.ServerURL, config.Runtime.GRPCBroadcastAddress = info["apiUrl"], info["grpcHostPort"]
	before := request("GET", "/api/v1/meta", "", false, false)
	require.Equal(t, http.StatusOK, before.Code)
	require.Equal(t, "no-store", before.Header().Get("Cache-Control"))
	require.NotContains(t, before.Body.String(), "cloudFrontendUrl")
	require.NotContains(t, before.Body.String(), "private.test")

	lookupErr = errors.New("unavailable")
	require.Equal(t, http.StatusServiceUnavailable, request("GET", pairPath, "", true, false).Code)
	lookupErr = nil
	client = &server.CloudBinding{ExchangeTokenClient: dashboardExchange{tenant: tenant, user: user}, FrontendURL: cloud}
	require.Equal(t, http.StatusForbidden, request("OPTIONS", tenantPath, "https://cloud.hatchet.run", false, false).Code)
	require.Equal(t, http.StatusForbidden, request("GET", pairPath, "", true, false).Code)
	require.Equal(t, http.StatusForbidden, request("GET", pairPath, cloud, false, true).Code)
	for _, route := range []struct{ method, path string }{
		{"POST", "/api/v1/users/login"},
		{"POST", "/api/v1/users/register"},
		{"GET", "/api/v1/users/google/start"},
		{"GET", "/api/v1/users/google/callback?state=state&code=code"},
		{"GET", "/api/v1/users/github/start"},
		{"GET", "/api/v1/users/github/callback?state=state&code=code"},
	} {
		require.Equal(t, http.StatusMethodNotAllowed, request(route.method, route.path, "", false, false).Code, route.path)
	}
	require.Equal(t, http.StatusForbidden, request("OPTIONS", tenantPath, "https://other.example", false, false).Code)
	preflight := request("OPTIONS", tenantPath, cloud, false, false)
	require.Equal(t, http.StatusOK, preflight.Code)
	require.Equal(t, cloud, preflight.Header().Get("Access-Control-Allow-Origin"))
	require.Contains(t, preflight.Header().Get("Access-Control-Allow-Headers"), "x-exchange-token")
	require.Equal(t, http.StatusForbidden, request("GET", tenantPath, cloud, false, true).Code, "an existing local UUID does not authorize an unclaimed membership")
	repo.installation = installationRepo{tenant: tenant, subject: user, local: uuid.New()}
	get := request("GET", tenantPath, cloud, false, true)
	require.Equal(t, http.StatusOK, get.Code, get.Body.String())
	require.Equal(t, cloud, get.Header().Get("Access-Control-Allow-Origin"))
	require.Equal(t, http.StatusForbidden, request("GET", "/api/v1/tenants/"+uuid.NewString(), cloud, false, true).Code)
	var meta gen.APIMeta
	require.NoError(t, json.Unmarshal(request("GET", "/api/v1/meta", "", false, false).Body.Bytes(), &meta))
	require.Equal(t, &client.FrontendURL, meta.CloudFrontendUrl)
	require.Empty(t, *meta.Auth.Schemes)
	require.False(t, *meta.AllowSignup || *meta.AllowCreateTenant || *meta.AllowChangePassword || *meta.AllowInvites)
}
