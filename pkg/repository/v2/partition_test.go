//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The roller seals a closing chunk one grace period after the roll, so a writer must not keep
// resolving a chunk from a copy of placement older than that: these tests age the copy instead of
// waiting.

func placedTenant(t *testing.T, pool *pgxpool.Pool) uuid.UUID {
	t.Helper()

	tenantID := uuid.New()
	newTenant(t, pool, tenantID)
	require.NoError(t, newTestRepository(pool).Scheduler().PlaceTenants(context.Background()))

	return tenantID
}

func age(c *PartitionCache, by time.Duration) {
	c.mu.Lock()
	c.lastRefresh = c.lastRefresh.Add(-by)
	c.mu.Unlock()
}

// A hit from a copy that nothing refreshed for longer than the bound is refreshed first: the
// process's refresher has failed or stopped, and the partition rolled in the meantime.
func TestPartitionCache_StaleHit_IsRefreshed(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pool := startPostgres(t)
	tenantID := placedTenant(t, pool)

	cache := newTestRepository(pool).Partitions()
	require.NoError(t, cache.Refresh(ctx))

	before, err := cache.Resolve(ctx, tenantID, DefaultNamespace)
	require.NoError(t, err)

	// the partition's owner rolls it
	next := queryOne[int64](t, pool, `SELECT v2_activate_next_chunk($1::smallint)`, before.PartitionID)

	age(cache, time.Minute)

	after, err := cache.Resolve(ctx, tenantID, DefaultNamespace)
	require.NoError(t, err)

	assert.Equal(t, next, after.ChunkID,
		"invariant: a writer resolves a chunk from a copy of placement younger than the bound; a copy a minute old still gave chunk %d after the roll to %d",
		after.ChunkID, next)
}

// When the copy is past the bound and cannot be refreshed, the writer gets the error, not the
// chunk the old copy names.
func TestPartitionCache_StaleHit_RefreshFails_ReturnsTheError(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pool := startPostgres(t)
	tenantID := placedTenant(t, pool)

	// the process's own connection pool, which the test breaks
	own, err := pgxpool.NewWithConfig(ctx, pool.Config())
	require.NoError(t, err)

	cache := newTestRepository(own).Partitions()
	require.NoError(t, cache.Refresh(ctx))

	_, err = cache.Resolve(ctx, tenantID, DefaultNamespace)
	require.NoError(t, err)

	own.Close()
	age(cache, time.Minute)

	place, err := cache.Resolve(ctx, tenantID, DefaultNamespace)

	assert.Error(t, err,
		"invariant: a writer never resolves a chunk from a copy older than the bound; with the database unreachable it got chunk %d from a copy a minute old", place.ChunkID)
}

// A refresh that waited longer than the bound gives a copy that is already too old: what it read
// first may have rolled while it waited, so the writer gets an error and not that chunk.
func TestPartitionCache_SlowRefresh_IsNotFresh(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pool := startPostgres(t)
	tenantID := placedTenant(t, pool)

	cache := newTestRepository(pool).Partitions()
	cache.maxAge = 200 * time.Millisecond
	require.NoError(t, cache.Refresh(ctx))

	before, err := cache.Resolve(ctx, tenantID, DefaultNamespace)
	require.NoError(t, err)

	// the fault: the refresh reads the active chunks, then waits behind a lock on the placements
	lock, err := pool.Begin(ctx)
	require.NoError(t, err)

	defer lock.Rollback(ctx) // nolint: errcheck

	mustExec(t, lock, `LOCK TABLE v2_tenant_namespace IN ACCESS EXCLUSIVE MODE`)

	age(cache, time.Minute)

	var after Placement

	resolved := make(chan error, 1)

	go func() {
		var err error
		after, err = cache.Resolve(ctx, tenantID, DefaultNamespace)
		resolved <- err
	}()

	require.True(t, waitForLockWait(t, pool, "v2_tenant_namespace", resolved), "precondition: the refresh waits for the lock")

	// the partition rolls while the refresh waits, and the wait outlasts the bound
	next := queryOne[int64](t, pool, `SELECT v2_activate_next_chunk($1::smallint)`, before.PartitionID)

	time.Sleep(2 * cache.maxAge)
	require.NoError(t, lock.Rollback(ctx))

	err = <-resolved

	assert.Error(t, err,
		"invariant: a writer never resolves a chunk from a copy read longer than the bound ago; a refresh that waited %s gave chunk %d, rolled to %d meanwhile",
		2*cache.maxAge, after.ChunkID, next)
}
