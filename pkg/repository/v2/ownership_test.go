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

	return NewRepository(pool, pool, 30*24*time.Hour, nil, &l)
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

func insertEvent(ctx context.Context, db sqlcv2.DBTX, table string) error {
	_, err := db.Exec(ctx,
		fmt.Sprintf("INSERT INTO %s (tenant_namespace_id, topic_id, kind, payload) VALUES (1, $1, 1, '')", pgx.Identifier{table}.Sanitize()),
		uuid.Must(uuid.NewV7()))

	return err
}

// waitForLockWait returns true once another backend matching fragment is waiting on a lock, or false if done fires first.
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

func placeTenant(t testing.TB, db sqlcv2.DBTX, tenantID uuid.UUID) {
	t.Helper()

	_, err := sqlcv2.New().AssignNamespace(context.Background(), db, sqlcv2.AssignNamespaceParams{TenantID: tenantID, Namespace: DefaultNamespace})
	require.NoError(t, err)
}

func placed(t testing.TB, db sqlcv2.DBTX, tenantID uuid.UUID) bool {
	t.Helper()
	return queryOne[bool](t, db, `SELECT EXISTS (SELECT 1 FROM v2_tenant_namespace WHERE tenant_id = $1 AND namespace = $2)`, tenantID, DefaultNamespace)
}

// hashAtIntMin hashes to math.MinInt32 with DefaultNamespace, which overflows int4 abs().
var hashAtIntMin = uuid.MustParse("6aa60f51-9ce4-43d4-8d6c-1b620280f934")

func TestAssignNamespace_HashAtIntMinIsPlaced(t *testing.T) {
	t.Parallel()

	pool := startPostgres(t)

	require.Equal(t, int32(math.MinInt32), queryOne[int32](t, pool, `SELECT hashtext($1::text || '/' || $2)`, hashAtIntMin, DefaultNamespace),
		"precondition: the tenant's namespace hashes to INT_MIN")

	placeTenant(t, pool, hashAtIntMin)
	assert.True(t, placed(t, pool, hashAtIntMin), "invariant: every namespace can be placed, whatever its hash")
}

func TestCloseAndSealChunks_OnePartitionFails_OthersCloseAndSeal(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pool := startPostgres(t)
	repo := newTestRepository(t, pool)
	sched := repo.Scheduler()

	process := uuid.New()
	owned, err := sched.ClaimPartitions(ctx, process, time.Hour)
	require.NoError(t, err)
	require.Len(t, owned, 64)

	// Closing partition 0's chunk reads this sequence, so it now fails.
	mustExec(t, pool, `ALTER SEQUENCE v2_event_id_s0 RENAME TO v2_event_id_s0_gone`)

	mustExec(t, pool, `SELECT nextval('v2_event_id_s1')`)
	closing, _ := activeChunk(t, pool, 1)

	closed, err := sched.CloseAndSealChunks(ctx, process, owned[:2], ChunkPolicy{MaxRows: 1, SealGrace: 0})
	require.Error(t, err, "partition 0's failure is reported")

	next, _ := activeChunk(t, pool, 1)
	assert.NotEqual(t, closing, next,
		"invariant: one partition's failed close does not stop the close of the others; partition 1 still has chunk %d open", closing)
	assert.Equal(t, 1, closed)
	assert.Equal(t, "SEALED", queryOne[string](t, pool, `SELECT state::text FROM v2_stream_chunk WHERE id = $1`, closing),
		"invariant: one partition's failed close does not stop the seal of the others' closing chunks")
}

func TestCreateFinalizedRunPartition_Concurrent_BothSucceed(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pool := startPostgres(t)

	const create = `SELECT create_v2_range_partition('v2_finalized_runs', '2031-01-01'::date)`

	first, err := pool.Begin(ctx)
	require.NoError(t, err)

	defer first.Rollback(ctx) // nolint: errcheck

	mustExec(t, first, create)

	second := make(chan error, 1)

	go func() {
		_, err := pool.Exec(ctx, create)
		second <- err
	}()

	require.True(t, waitForLockWait(t, pool, "create_v2_range_partition", second),
		"precondition: the second creation waits for the first")

	require.NoError(t, first.Commit(ctx))

	assert.NoError(t, <-second, "invariant: creating a day's partition succeeds whoever else creates it at the same time")
}

func claimRaw(ctx context.Context, conn sqlcv2.DBTX, process uuid.UUID) ([]int16, error) {
	rows, err := conn.Query(ctx, `SELECT partition_id FROM v2_claim_partitions($1, INTERVAL '1 hour')`, process)

	if err != nil {
		return nil, err
	}

	return pgx.CollectRows(rows, pgx.RowTo[int16])
}

// When two first claims race, the second's snapshot cannot see the first's v2_process row;
// it must treat an invisible owner as live rather than expired.
func TestClaimPartitions_ConcurrentFirstClaims_DoNotTakeFromALiveOwner(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pool := startPostgres(t)

	// Pause B's claim after its snapshot is taken and before it locks v2_partition rows.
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

	a := uuid.New()

	first, err := pool.Begin(ctx)
	require.NoError(t, err)

	defer first.Rollback(ctx) // nolint: errcheck

	heldByA, err := claimRaw(ctx, first, a)
	require.NoError(t, err)
	require.Len(t, heldByA, 64)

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

	require.NoError(t, first.Commit(ctx))
	mustExec(t, gate, `SELECT pg_advisory_unlock(42)`)

	got := <-claimed
	require.NoError(t, got.err)

	assert.Empty(t, got.held,
		"invariant: a claim never takes a partition from a live owner; B came away with %d of the 64 partitions A had claimed and committed", len(got.held))
}

func TestDeleteExpiredProcesses_ReleasesTheirPartitions(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pool := startPostgres(t)
	processes := newTestRepository(t, pool).Processes()

	a, b, live := uuid.New(), uuid.New(), uuid.New()

	heldByA, err := claimRaw(ctx, pool, a)
	require.NoError(t, err)
	require.Len(t, heldByA, 64)

	require.NoError(t, processes.Heartbeat(ctx, live, sqlcv2.V2ProcessKindDISPATCHER, 6*time.Second))

	mustExec(t, pool, `UPDATE v2_process SET expires_at = now() - INTERVAL '1 minute' WHERE process_id = $1`, a)

	deleted, err := processes.DeleteExpired(ctx, 2*time.Minute)
	require.NoError(t, err)
	assert.Zero(t, deleted, "invariant: a lease expired for less than the cutoff is kept; A's expired a minute ago and the cutoff is two")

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

func TestSealChunks_TimeoutIsPerPartitionAndRetryRejectsLateInserts(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pool := startPostgres(t)

	// Give the function's 5s lock timeout time to fire before the statement timeout.
	config := pool.Config()
	config.ConnConfig.RuntimeParams["statement_timeout"] = "10s"
	sealer, err := pgxpool.NewWithConfig(ctx, config)
	require.NoError(t, err)
	defer sealer.Close()

	sched := newTestRepository(t, sealer).Scheduler()

	const partition int16 = 0

	chunk, table := activeChunk(t, pool, partition)

	inflight, err := pool.Begin(ctx)
	require.NoError(t, err)

	defer inflight.Rollback(ctx) // nolint: errcheck

	require.NoError(t, insertEvent(ctx, inflight, table))

	other, _ := activeChunk(t, pool, 1)
	mustExec(t, pool, `SELECT v2_activate_next_chunk($1::smallint)`, partition)
	mustExec(t, pool, `SELECT v2_activate_next_chunk(1::smallint)`)

	process := uuid.New()
	grants, err := sched.ClaimPartitions(ctx, process, time.Hour)
	require.NoError(t, err)
	require.Len(t, grants, 64)

	_, err = sched.CloseAndSealChunks(ctx, process, grants[:2], ChunkPolicy{})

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
	_, err = sched.CloseAndSealChunks(ctx, process, grants[:2], ChunkPolicy{})
	require.NoError(t, err)

	assert.Equal(t, "SEALED", queryOne[string](t, pool, `SELECT state::text FROM v2_stream_chunk WHERE id = $1`, chunk))

	age, err = sched.OldestClosingChunkAge(ctx)
	require.NoError(t, err)
	assert.Zero(t, age, "no chunk is CLOSING once both are sealed")

	assert.Equal(t, int64(1), queryOne[int64](t, pool, fmt.Sprintf(`SELECT count(*) FROM %s`, pgx.Identifier{table}.Sanitize())),
		"the in-flight insert committed before the seal")

	err = insertEvent(ctx, pool, table)

	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "V2C01", pgErr.Code,
		"invariant: no row commits into a SEALED chunk; the insert into chunk %d after its seal returned %v", chunk, err)
}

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
