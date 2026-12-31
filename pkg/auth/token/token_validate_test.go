//go:build !e2e && !load && !rampup && !integration

package token_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/auth/token"
	"github.com/hatchet-dev/hatchet/pkg/encryption"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

type rowTokenRepo struct {
	stubAPITokenRepository
	row   *sqlcv1.APIToken
	reads int
}

func (r *rowTokenRepo) GetAPITokenById(_ context.Context, _ uuid.UUID) (*sqlcv1.APIToken, error) {
	r.reads++

	if r.row == nil {
		return nil, pgx.ErrNoRows
	}

	return r.row, nil
}

func TestValidateTenantTokenReadsTheTokenRowOnEveryCall(t *testing.T) {
	master, private, public, _, err := encryption.GenerateLocalKeys()
	require.NoError(t, err)

	enc, err := encryption.NewLocalEncryption(master, private, public)
	require.NoError(t, err)

	tenantID, otherTenantID := uuid.New(), uuid.New()

	for name, change := range map[string]func(repo *rowTokenRepo){
		"revoked":      func(repo *rowTokenRepo) { repo.row.Revoked = true },
		"expired":      func(repo *rowTokenRepo) { repo.row.ExpiresAt.Time = time.Now().UTC().Add(-time.Minute) },
		"deleted":      func(repo *rowTokenRepo) { repo.row = nil },
		"other tenant": func(repo *rowTokenRepo) { repo.row.TenantId = &otherTenantID },
	} {
		t.Run(name, func(t *testing.T) {
			repo := &rowTokenRepo{}

			manager, err := token.NewJWTManager(enc, repo, &token.TokenOpts{Issuer: "hatchet", Audience: "hatchet", ServerURL: "http://localhost:8080"})
			require.NoError(t, err)

			generated, err := manager.GenerateTenantToken(t.Context(), tenantID, "test token", false, false, nil)
			require.NoError(t, err)

			repo.row = &sqlcv1.APIToken{
				ID:        generated.TokenId,
				TenantId:  &tenantID,
				ExpiresAt: pgtype.Timestamp{Time: time.Now().UTC().Add(time.Hour), Valid: true},
			}

			for range 2 {
				gotTenantID, gotTokenID, err := manager.ValidateTenantToken(t.Context(), generated.Token)
				require.NoError(t, err)
				require.Equal(t, tenantID, gotTenantID)
				require.Equal(t, generated.TokenId, gotTokenID)
			}

			change(repo)

			_, _, err = manager.ValidateTenantToken(t.Context(), generated.Token)
			require.Error(t, err)
			require.Equal(t, 3, repo.reads)
		})
	}
}
