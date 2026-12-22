//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	"github.com/hatchet-dev/hatchet/pkg/repository/v2/v2test"
)

// The tests in this file run the ownership side of the repository against Postgres with the v2
// schema. Each test starts its own database, so the owners of the 64 partitions in one test
// cannot leak into another.

func startPostgres(t testing.TB) *pgxpool.Pool {
	t.Helper()

	pool, stop, err := v2test.Start(context.Background(), false)
	require.NoError(t, err)
	t.Cleanup(stop)

	return pool
}

func newTestRepository(t testing.TB, pool *pgxpool.Pool) Repository {
	t.Helper()

	l := zerolog.Nop()
	repo, stop, err := NewRepository(context.Background(), pool, &l)
	require.NoError(t, err)
	t.Cleanup(stop)

	return repo
}

func mustExec(t testing.TB, db sqlcv2.DBTX, sql string, args ...any) {
	t.Helper()

	_, err := db.Exec(context.Background(), sql, args...)
	require.NoError(t, err)
}

func queryOne[T any](t testing.TB, db sqlcv2.DBTX, sql string, args ...any) T {
	t.Helper()

	var v T
	require.NoError(t, db.QueryRow(context.Background(), sql, args...).Scan(&v))

	return v
}

func newTenant(t testing.TB, db sqlcv2.DBTX, id uuid.UUID) {
	t.Helper()
	mustExec(t, db, `INSERT INTO v2_tenant (id, name, slug) VALUES ($1, 'tenant', $2)`, id, id.String())
}

// placeTenant places the tenant's default namespace on a partition, as opt-in does.
func placeTenant(t testing.TB, db sqlcv2.DBTX, tenantID uuid.UUID) {
	t.Helper()

	_, err := sqlcv2.New().AssignNamespace(context.Background(), db, sqlcv2.AssignNamespaceParams{TenantID: tenantID, Namespace: DefaultNamespace})
	require.NoError(t, err)
}

func placed(t testing.TB, db sqlcv2.DBTX, tenantID uuid.UUID) bool {
	t.Helper()
	return queryOne[bool](t, db, `SELECT EXISTS (SELECT 1 FROM v2_tenant_namespace WHERE tenant_id = $1 AND namespace = $2)`, tenantID, DefaultNamespace)
}

// hashAtIntMin is a tenant whose default namespace hashes to the one int4 abs() cannot negate:
// hashtext('6aa60f51-9ce4-43d4-8d6c-1b620280f934/default') = -2147483648, found by a search over
// random tenant ids.
var hashAtIntMin = uuid.MustParse("6aa60f51-9ce4-43d4-8d6c-1b620280f934")

func TestAssignNamespace_HashAtIntMinIsPlaced(t *testing.T) {
	t.Parallel()

	pool := startPostgres(t)

	require.Equal(t, int32(math.MinInt32), queryOne[int32](t, pool, `SELECT hashtext($1::text || '/' || $2)`, hashAtIntMin, DefaultNamespace),
		"precondition: the tenant's namespace hashes to INT_MIN")

	newTenant(t, pool, hashAtIntMin)

	placeTenant(t, pool, hashAtIntMin)
	assert.True(t, placed(t, pool, hashAtIntMin), "invariant: every namespace can be placed, whatever its hash")
}

// claimRaw runs one claim for process on conn and returns the partitions it holds afterwards.
func claimRaw(ctx context.Context, conn sqlcv2.DBTX, process uuid.UUID) ([]int16, error) {
	rows, err := conn.Query(ctx, `SELECT partition_id FROM v2_claim_partitions($1, INTERVAL '1 hour')`, process)

	if err != nil {
		return nil, err
	}

	return pgx.CollectRows(rows, pgx.RowTo[int16])
}

// Two schedulers whose first claims run at the same time: the later claim's snapshot predates the
// first claimer's process row, and must not read an owner it cannot see as gone, or it takes the
// partitions from a live owner.
func TestClaimPartitions_ConcurrentFirstClaims_DoNotTakeFromALiveOwner(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pool := startPostgres(t)

	// B's claim pauses after it has taken its snapshot and before it locks a partition row, for as
	// long as the test holds advisory lock 42
	mustExec(t, pool, `
		CREATE FUNCTION test_pause_claim() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF current_setting('test.pause_claim', true) = 'on' THEN
				PERFORM pg_advisory_lock(42);
				PERFORM pg_advisory_unlock(42);
			END IF;
			RETURN NULL;
		END;
		$$`)
	mustExec(t, pool, `CREATE TRIGGER test_pause_claim BEFORE UPDATE ON v2_partition FOR EACH STATEMENT EXECUTE FUNCTION test_pause_claim()`)

	gate, err := pool.Acquire(ctx)
	require.NoError(t, err)
	defer gate.Release()

	mustExec(t, gate, `SELECT pg_advisory_lock(42)`)

	// A claims every partition and has not committed yet
	a := uuid.New()

	first, err := pool.Begin(ctx)
	require.NoError(t, err)

	defer first.Rollback(ctx) // nolint: errcheck

	heldByA, err := claimRaw(ctx, first, a)
	require.NoError(t, err)
	require.Len(t, heldByA, 64)

	// B's claim starts and pauses
	b := uuid.New()

	conn, err := pool.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()

	mustExec(t, conn, `SET test.pause_claim = 'on'`)

	type result struct {
		held []int16
		err  error
	}

	claimed := make(chan result, 1)

	go func() {
		held, err := claimRaw(ctx, conn, b)
		claimed <- result{held, err}
	}()

	require.Eventually(t, func() bool {
		return queryOne[int64](t, pool, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`) > 0
	}, 10*time.Second, 10*time.Millisecond, "precondition: B's claim pauses")

	// A commits, then B goes on with its earlier snapshot
	require.NoError(t, first.Commit(ctx))
	mustExec(t, gate, `SELECT pg_advisory_unlock(42)`)

	got := <-claimed
	require.NoError(t, got.err)

	assert.Empty(t, got.held,
		"invariant: a claim never takes a partition from a live owner; B came away with %d of the 64 partitions A had claimed and committed", len(got.held))
}

// Deleting an expired process releases its partitions, so an owner always names a process row and a
// claim never has to read a missing row as an expired owner. The delete measures expiry on the
// database clock, keeps a lease that is live or only recently expired, and gives up without waiting
// while a batch holds one of the partitions it would release.
func TestDeleteExpiredProcesses_ReleasesTheirPartitions(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pool := startPostgres(t)
	processes := newTestRepository(t, pool).Processes()

	a, b, live := uuid.New(), uuid.New(), uuid.New()

	heldByA, err := claimRaw(ctx, pool, a)
	require.NoError(t, err)
	require.Len(t, heldByA, 64)

	// a dispatcher that heartbeats normally, with the 6s lease the pool uses
	require.NoError(t, processes.Heartbeat(ctx, live, sqlcv2.V2ProcessKindDISPATCHER, 6*time.Second))

	// A stalls: its lease ran out a minute ago
	mustExec(t, pool, `UPDATE v2_process SET expires_at = now() - INTERVAL '1 minute' WHERE process_id = $1`, a)

	deleted, err := processes.DeleteExpired(ctx, 2*time.Minute)
	require.NoError(t, err)
	assert.Zero(t, deleted, "invariant: a lease expired for less than the cutoff is kept; A's expired a minute ago and the cutoff is two")

	// a batch of A's is still in flight on partition 0
	generation := queryOne[int64](t, pool, `SELECT generation FROM v2_partition WHERE id = 0`)
	batch, err := pool.Begin(ctx)
	require.NoError(t, err)

	defer batch.Rollback(ctx) // nolint: errcheck

	mustExec(t, batch, `SELECT v2_assert_partition_owner(0::smallint, $1, $2)`, a, generation)

	_, err = processes.DeleteExpired(ctx, 18*time.Second)
	require.ErrorIs(t, err, ErrPartitionLocked, "invariant: the delete does not wait for a partition a batch holds")

	stillOwned := queryOne[int64](t, pool, `SELECT count(*) FROM v2_partition WHERE owner_process_id = $1`, a)
	assert.EqualValues(t, 64, stillOwned,
		"invariant: a delete that gives up releases nothing; A owns %d of its 64 partitions", stillOwned)

	require.NoError(t, batch.Rollback(ctx))

	deleted, err = processes.DeleteExpired(ctx, 18*time.Second)
	require.NoError(t, err)
	assert.Equal(t, 1, deleted, "invariant: A, expired for a minute, is deleted and the live dispatcher is kept")

	liveRows := queryOne[int64](t, pool, `SELECT count(*) FROM v2_process WHERE process_id = $1`, live)
	assert.EqualValues(t, 1, liveRows, "invariant: a process whose lease is live is never swept")

	orphaned := queryOne[int64](t, pool, `
		SELECT count(*) FROM v2_partition p
		WHERE p.owner_process_id IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM v2_process s WHERE s.process_id = p.owner_process_id)`)

	assert.Zero(t, orphaned,
		"invariant: every partition owner names a process row; %d partitions still name A after its row was deleted", orphaned)

	heldByB, err := claimRaw(ctx, pool, b)
	require.NoError(t, err)

	assert.Len(t, heldByB, 64,
		"invariant: a deleted process's partitions are claimable; B claimed %d of the 64 A held", len(heldByB))
}

// BenchmarkFence times the ownership check a batch runs first, in a transaction of its own.
func BenchmarkFence(b *testing.B) {
	ctx := context.Background()
	pool := startPostgres(b)
	processID := uuid.New()

	grants, err := newTestRepository(b, pool).Scheduler().ClaimPartitions(ctx, processID, time.Hour)
	require.NoError(b, err)

	grant := grants[0]

	for b.Loop() {
		tx, err := pool.Begin(ctx)
		require.NoError(b, err)

		_, err = tx.Exec(ctx, `SELECT v2_assert_partition_owner($1, $2, $3)`, grant.PartitionID, processID, grant.Generation)
		require.NoError(b, err)
		require.NoError(b, tx.Commit(ctx))
	}
}
