//go:build !e2e && !load && !rampup && !integration

package repository

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/fairpool"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func TestOptInToV2(t *testing.T) {
	pool, cleanup := setupPostgresWithMigration(t)
	defer cleanup()

	ctx := ctx(t)
	queries := sqlcv1.New()
	tenants := newTenantRepository(&sharedRepository{pool: fairpool.Ungated(pool), queries: queries}, time.Minute)
	tenantID, otherTenantID := createLimitTestTenant(t, pool), createLimitTestTenant(t, pool)

	anyOptedIn, err := tenants.AnyOptedInToV2(ctx)
	require.NoError(t, err)
	require.False(t, anyOptedIn)

	require.NoError(t, tenants.OptInToV2(ctx, tenantID))

	anyOptedIn, err = tenants.AnyOptedInToV2(ctx)
	require.NoError(t, err)
	require.True(t, anyOptedIn)

	require.Error(t, tenants.OptInToV2(ctx, uuid.New()))

	for id, want := range map[uuid.UUID]bool{tenantID: true, otherTenantID: false} {
		tenant, err := queries.GetTenantByID(ctx, pool, id)
		require.NoError(t, err)
		require.Equal(t, want, tenant.IsV2())
	}
}
