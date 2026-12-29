//go:build !e2e && !load && !rampup && !integration

package repository_test

import (
	"context"
	"os"
	"testing"

	"github.com/hatchet-dev/hatchet/pkg/repository"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestOptInRemovesDeletedMember(t *testing.T) {
	pool, cleanup := repository.SetupPostgresWithMigration(t)
	defer cleanup()

	ctx := repository.TestContext(t)
	tenantID := repository.CreateLimitTestTenant(t, pool)
	userID := repository.CreateTestUser(t, pool)
	_, err := pool.Exec(ctx, `INSERT INTO "TenantMember" (id, "tenantId", "userId", role)
		VALUES (gen_random_uuid(), $1, $2, 'MEMBER')`, tenantID, userID)
	require.NoError(t, err)

	logger := zerolog.Nop()
	repo, stop, err := repov2.NewRepository(ctx, pool, nil, &logger)
	require.NoError(t, err)

	// Stop the ticker so only explicit refreshes can change the set.
	stop()
	tenants := repo.Tenants()
	refresh := tenants.(interface{ Refresh(context.Context) error }).Refresh

	require.NoError(t, refresh(ctx), "invariant: a database without the v2 schema refreshes cleanly")
	require.False(t, tenants.IsV2(tenantID))

	// The schema is installed while the process runs.
	schema, err := os.ReadFile("../../sql/schema/v2.sql")
	require.NoError(t, err)
	_, err = pool.Exec(ctx, string(schema))
	require.NoError(t, err)

	checkMembers := func(want int) {
		t.Helper()
		require.NoError(t, repo.Tenants().OptIn(ctx, tenantID))
		var count int
		require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM v2_tenant_member WHERE tenant_id = $1", tenantID).Scan(&count))
		require.Equal(t, want, count)
	}

	// The fault: the database has no v2 partitions, so the tenant cannot be placed.
	require.Error(t, repo.Tenants().OptIn(ctx, tenantID))
	var tenantRows int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM v2_tenant WHERE id = $1", tenantID).Scan(&tenantRows))
	require.Zero(t, tenantRows, "invariant: a tenant that cannot be placed on a partition is not opted in")

	_, err = pool.Exec(ctx, "SELECT v2_create_partition(p::smallint) FROM generate_series(0, 63) p")
	require.NoError(t, err)

	checkMembers(1)

	var placements int
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT count(*) FROM v2_tenant_namespace WHERE tenant_id = $1 AND namespace = $2", tenantID, repov2.DefaultNamespace).Scan(&placements))
	require.Equal(t, 1, placements, "invariant: opt-in places the tenant's default namespace on a partition")

	_, err = pool.Exec(ctx, `DELETE FROM "TenantMember" WHERE "tenantId" = $1`, tenantID)
	require.NoError(t, err)
	checkMembers(0)

	require.NoError(t, refresh(ctx))
	require.True(t, tenants.IsV2(tenantID))
	_, err = pool.Exec(ctx, "DELETE FROM v2_tenant WHERE id = $1", tenantID)
	require.NoError(t, err)
	require.NoError(t, refresh(ctx))
	require.True(t, tenants.IsV2(tenantID))
}
