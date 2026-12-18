//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	"github.com/hatchet-dev/hatchet/pkg/repository/v2/v2test"
)

// The tests in this file run the ownership side of the repository (claims, rolling, sealing,
// placement) against Postgres with the v2 schema. Each test starts its own database, so the
// owners of the 64 partitions in one test cannot leak into another.

func startPostgres(t testing.TB) *pgxpool.Pool {
	t.Helper()

	pool, stop, err := v2test.Start(context.Background(), false)
	require.NoError(t, err)
	t.Cleanup(stop)

	return pool
}

func newTestRepository(pool *pgxpool.Pool) Repository {
	l := zerolog.Nop()
	return NewRepository(pool, nil, &l)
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

// activeChunk is the partition's active chunk and the table its events go to.
func activeChunk(t testing.TB, db sqlcv2.DBTX, partitionID int16) (int64, string) {
	t.Helper()

	var (
		id    int64
		table string
	)

	err := db.QueryRow(context.Background(), `
		SELECT c.id, c.table_name
		FROM v2_partition p JOIN v2_stream_chunk c ON c.id = p.active_chunk_id
		WHERE p.id = $1`, partitionID).Scan(&id, &table)
	require.NoError(t, err)

	return id, table
}

// insertEvent writes one event row into a chunk table, as a writer that resolved that chunk does.
func insertEvent(ctx context.Context, db sqlcv2.DBTX, table string) error {
	_, err := db.Exec(ctx,
		fmt.Sprintf("INSERT INTO %s (tenant_namespace_id, topic_id, kind, payload) VALUES (1, $1, 1, '')", pgx.Identifier{table}.Sanitize()),
		uuid.Must(uuid.NewV7()))

	return err
}

// waitForLockWait waits until a backend whose query contains fragment waits on a lock, or done
// fires first. It reports whether it saw the wait.
func waitForLockWait(t testing.TB, db sqlcv2.DBTX, fragment string, done <-chan error) bool {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)

	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			t.Logf("finished without waiting on a lock: %v", err)
			return false
		default:
		}

		n := queryOne[int64](t, db, `
			SELECT count(*) FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND query LIKE '%' || $1 || '%' AND pid <> pg_backend_pid()`, fragment)

		if n > 0 {
			return true
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("neither finished nor waited on a lock within 10 s: %s", fragment)

	return false
}

func newTenant(t testing.TB, db sqlcv2.DBTX, id uuid.UUID) {
	t.Helper()
	mustExec(t, db, `INSERT INTO v2_tenant (id, name, slug) VALUES ($1, 'tenant', $2)`, id, id.String())
}

func placed(t testing.TB, db sqlcv2.DBTX, tenantID uuid.UUID) bool {
	t.Helper()
	return queryOne[bool](t, db, `SELECT EXISTS (SELECT 1 FROM v2_tenant_namespace WHERE tenant_id = $1 AND namespace = $2)`, tenantID, DefaultNamespace)
}

// A tenant whose placement fails must not keep the other tenants unplaced.
func TestPlaceTenants_OneFails_OthersArePlaced(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pool := startPostgres(t)
	repo := newTestRepository(pool)

	first, second := uuid.New(), uuid.New()
	newTenant(t, pool, first)
	newTenant(t, pool, second)

	// the fault: the database refuses the first placement it is asked for, whichever tenant that is
	mustExec(t, pool, `CREATE SEQUENCE test_placement_attempts`)
	mustExec(t, pool, `
		CREATE FUNCTION test_refuse_placement() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF nextval('test_placement_attempts') = 1 THEN
				RAISE EXCEPTION 'placement refused';
			END IF;
			RETURN NEW;
		END;
		$$`)
	mustExec(t, pool, `CREATE TRIGGER test_refuse_placement BEFORE INSERT ON v2_tenant_namespace FOR EACH ROW EXECUTE FUNCTION test_refuse_placement()`)

	err := repo.Scheduler().PlaceTenants(ctx)
	require.Error(t, err, "the refused placement is reported")

	placedCount := 0

	for _, tenantID := range []uuid.UUID{first, second} {
		if placed(t, pool, tenantID) {
			placedCount++
		}
	}

	assert.Equal(t, 1, placedCount,
		"invariant: every tenant that can be placed is placed in one tick, whatever happens to the others; one placement was refused and %d of the two tenants are placed", placedCount)
}

// hashAtIntMin is a tenant whose default namespace hashes to the one int4 abs() cannot negate:
// hashtext('6aa60f51-9ce4-43d4-8d6c-1b620280f934/default') = -2147483648, found by a search over
// random tenant ids.
var hashAtIntMin = uuid.MustParse("6aa60f51-9ce4-43d4-8d6c-1b620280f934")

func TestPlaceTenants_NamespaceHashAtIntMinIsPlaced(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pool := startPostgres(t)
	repo := newTestRepository(pool)

	require.Equal(t, int32(math.MinInt32), queryOne[int32](t, pool, `SELECT hashtext($1::text || '/' || $2)`, hashAtIntMin, DefaultNamespace),
		"precondition: the tenant's namespace hashes to INT_MIN")

	newTenant(t, pool, hashAtIntMin)

	require.NoError(t, repo.Scheduler().PlaceTenants(ctx))
	assert.True(t, placed(t, pool, hashAtIntMin), "invariant: every namespace can be placed, whatever its hash")
}

// One partition whose roll fails must not stop the rolls and seals of the others.
func TestRollChunks_OnePartitionFails_OthersRollAndSeal(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pool := startPostgres(t)
	repo := newTestRepository(pool)
	sched := repo.Scheduler()

	process := uuid.New()
	owned, err := sched.ClaimPartitions(ctx, process, time.Hour)
	require.NoError(t, err)
	require.Len(t, owned, 64)

	// the fault: partition 0's roll cannot read its event sequence
	mustExec(t, pool, `ALTER SEQUENCE v2_event_id_s0 RENAME TO v2_event_id_s0_gone`)

	// partition 1 handed out an event id since its chunk opened, so the policy rolls it
	mustExec(t, pool, `SELECT nextval('v2_event_id_s1')`)
	closing, _ := activeChunk(t, pool, 1)

	rolled, err := sched.RollChunks(ctx, process, owned[:2], RollPolicy{MaxRows: 1, SealGrace: 0})
	require.Error(t, err, "partition 0's failure is reported")

	next, _ := activeChunk(t, pool, 1)
	assert.NotEqual(t, closing, next,
		"invariant: one partition's failed roll does not stop the roll of the others; partition 1 still has chunk %d open", closing)
	assert.Equal(t, 1, rolled)
	assert.Equal(t, "SEALED", queryOne[string](t, pool, `SELECT state::text FROM v2_stream_chunk WHERE id = $1`, closing),
		"invariant: one partition's failed roll does not stop the seal of the others' closing chunks")
}

// Two schedulers that create the same day's partition of the finalized view at the same time
// must both succeed.
func TestCreateFinalizedPartition_Concurrent_BothSucceed(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pool := startPostgres(t)

	const create = `SELECT create_v2_uuid7_range_partition('v2_finalized_runs', '2031-01-01'::date)`

	first, err := pool.Begin(ctx)
	require.NoError(t, err)

	defer first.Rollback(ctx) // nolint: errcheck

	mustExec(t, first, create)

	second := make(chan error, 1)

	go func() {
		_, err := pool.Exec(ctx, create)
		second <- err
	}()

	// the second creation runs while the first is uncommitted
	require.True(t, waitForLockWait(t, pool, "create_v2_uuid7_range_partition", second),
		"precondition: the second creation waits for the first")

	require.NoError(t, first.Commit(ctx))

	assert.NoError(t, <-second, "invariant: creating a day's partition succeeds whoever else creates it at the same time")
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
// claim never has to read a missing row as an expired owner. The sweep measures expiry on the
// database clock, keeps a lease that is live or only recently expired, and gives up without waiting
// while a batch holds one of the partitions it would release.
func TestDeleteExpiredProcesses_ReleasesTheirPartitions(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pool := startPostgres(t)
	sched := newTestRepository(pool).Scheduler()

	a, b, live := uuid.New(), uuid.New(), uuid.New()

	heldByA, err := claimRaw(ctx, pool, a)
	require.NoError(t, err)
	require.Len(t, heldByA, 64)

	// a dispatcher that heartbeats normally, with the 6s lease the pool uses
	require.NoError(t, sched.HeartbeatProcess(ctx, live, sqlcv2.V2ProcessKindDISPATCHER, 6*time.Second))

	// A stalls: its lease ran out a minute ago
	mustExec(t, pool, `UPDATE v2_process SET expires_at = now() - INTERVAL '1 minute' WHERE process_id = $1`, a)

	deleted, err := sched.DeleteExpiredProcesses(ctx, 2*time.Minute)
	require.NoError(t, err)
	assert.Zero(t, deleted, "invariant: a lease expired for less than the cutoff is kept; A's expired a minute ago and the cutoff is two")

	// a batch of A's is still in flight on partition 0
	generation := queryOne[int64](t, pool, `SELECT generation FROM v2_partition WHERE id = 0`)
	batch, err := pool.Begin(ctx)
	require.NoError(t, err)

	defer batch.Rollback(ctx) // nolint: errcheck

	mustExec(t, batch, `SELECT v2_assert_partition_owner(0::smallint, $1, $2)`, a, generation)

	_, err = sched.DeleteExpiredProcesses(ctx, 18*time.Second)
	require.ErrorIs(t, err, ErrSweepContended, "invariant: the sweep does not wait for a partition a batch holds")

	stillOwned := queryOne[int64](t, pool, `SELECT count(*) FROM v2_partition WHERE owner_process_id = $1`, a)
	assert.EqualValues(t, 64, stillOwned,
		"invariant: a sweep that gives up releases nothing; A owns %d of its 64 partitions", stillOwned)

	require.NoError(t, batch.Rollback(ctx))

	deleted, err = sched.DeleteExpiredProcesses(ctx, 18*time.Second)
	require.NoError(t, err)
	assert.Equal(t, 1, deleted, "invariant: the sweep deletes A, expired for a minute, and keeps the live dispatcher")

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

// Sealing a chunk waits for the inserts in flight into it and refuses every later one.
func TestSealChunks_TimeoutIsPerPartitionAndRetryRejectsLateInserts(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pool := startPostgres(t)

	// Give the function's 5s lock timeout time to fire before the statement timeout.
	config := pool.Config()
	config.ConnConfig.RuntimeParams["statement_timeout"] = "10s"
	roller, err := pgxpool.NewWithConfig(ctx, config)
	require.NoError(t, err)
	defer roller.Close()

	sched := newTestRepository(roller).Scheduler()

	const partition int16 = 0

	chunk, table := activeChunk(t, pool, partition)

	// a writer's transaction inserted into the open chunk and has not committed yet
	inflight, err := pool.Begin(ctx)
	require.NoError(t, err)

	defer inflight.Rollback(ctx) // nolint: errcheck

	require.NoError(t, insertEvent(ctx, inflight, table))

	// Close both chunks. The first cannot seal until the writer commits.
	other, _ := activeChunk(t, pool, 1)
	mustExec(t, pool, `SELECT v2_activate_next_chunk($1::smallint)`, partition)
	mustExec(t, pool, `SELECT v2_activate_next_chunk(1::smallint)`)

	process := uuid.New()
	grants, err := sched.ClaimPartitions(ctx, process, time.Hour)
	require.NoError(t, err)
	require.Len(t, grants, 64)

	_, err = sched.RollChunks(ctx, process, grants[:2], RollPolicy{})

	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "55P03", pgErr.Code, "the seal must time out on the in-flight insert")
	assert.Equal(t, "CLOSING", queryOne[string](t, pool, `SELECT state::text FROM v2_stream_chunk WHERE id = $1`, chunk))
	assert.Equal(t, "SEALED", queryOne[string](t, pool, `SELECT state::text FROM v2_stream_chunk WHERE id = $1`, other),
		"one partition's lock timeout must not prevent the next partition from sealing")

	age, err := sched.OldestClosingChunkAge(ctx)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, age, 5*time.Second,
		"the unsealed chunk has been CLOSING for at least the seal's 5s lock timeout; got %s", age)

	require.NoError(t, inflight.Commit(ctx))
	_, err = sched.RollChunks(ctx, process, grants[:2], RollPolicy{})
	require.NoError(t, err)

	assert.Equal(t, "SEALED", queryOne[string](t, pool, `SELECT state::text FROM v2_stream_chunk WHERE id = $1`, chunk))

	age, err = sched.OldestClosingChunkAge(ctx)
	require.NoError(t, err)
	assert.Zero(t, age, "no chunk is CLOSING once both are sealed")

	assert.Equal(t, int64(1), queryOne[int64](t, pool, fmt.Sprintf(`SELECT count(*) FROM %s`, pgx.Identifier{table}.Sanitize())),
		"the in-flight insert committed before the seal")

	// a writer whose cached chunk is stale inserts after the seal
	err = insertEvent(ctx, pool, table)

	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "V2C01", pgErr.Code,
		"invariant: no row commits into a SEALED chunk; the insert into chunk %d after its seal returned %v", chunk, err)
}

// BenchmarkFence times the ownership check a batch runs first, in a transaction of its own.
func BenchmarkFence(b *testing.B) {
	ctx := context.Background()
	pool := startPostgres(b)
	processID := uuid.New()

	grants, err := newTestRepository(pool).Scheduler().ClaimPartitions(ctx, processID, time.Hour)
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
