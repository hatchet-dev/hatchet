//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/repository/v2/v2test"
)

// The tests in this file run two or three scheduling pools, each a scheduler process, on one
// Postgres with the v2 schema, and move partition ownership between them. Time is controlled in
// two ways: a lease expires when the test moves the process row's expires_at into the past, and
// tests that need the pool's own clock run it with intervals of a fraction of a second.

func startPostgres(t testing.TB) *pgxpool.Pool {
	t.Helper()

	pool, stop, err := v2test.Start(context.Background(), false)
	require.NoError(t, err)
	t.Cleanup(stop)

	return pool
}

// newTestPool is one scheduler process on db. Its ownership interval is an hour unless the test
// runs the pool's loops, so a lease expires only when the test says so.
func newTestPool(t testing.TB, db *pgxpool.Pool, interval time.Duration) *SchedulingPool {
	t.Helper()

	l := zerolog.Nop()
	opts := DefaultPoolOpts()
	opts.OwnershipInterval = interval
	opts.ChunkCheckInterval = time.Hour

	repo, stop, err := repov2.NewRepository(context.Background(), db, nil, &l)
	require.NoError(t, err)
	t.Cleanup(stop)

	return NewSchedulingPool(repo, nopPubSub{}, &l, opts)
}

// nopPubSub is the pub/sub of a test pool: the partition managers subscribe to their wake-ups on
// start, and the ownership tests look at nothing that travels over it.
type nopPubSub struct{}

func (nopPubSub) Pub(context.Context, msgqueue.Topic, *msgqueue.Message) error { return nil }

func (nopPubSub) Sub(msgqueue.Topic, msgqueue.MsgHandler) (func() error, error) {
	return func() error { return nil }, nil
}

func (nopPubSub) IsReady() bool { return true }

func mustExec(t testing.TB, db *pgxpool.Pool, sql string, args ...any) {
	t.Helper()

	_, err := db.Exec(context.Background(), sql, args...)
	require.NoError(t, err)
}

// expireLease is the fault of a process that stopped renewing: its row expired.
func expireLease(t testing.TB, db *pgxpool.Pool, processID uuid.UUID) {
	t.Helper()
	mustExec(t, db, `UPDATE v2_process SET expires_at = now() - INTERVAL '1 second' WHERE process_id = $1`, processID)
}

// waitForLockWait waits until a backend whose query contains fragment waits on a lock, or done is
// closed first. It reports whether it saw the wait.
func waitForLockWait(t testing.TB, db *pgxpool.Pool, fragment string, done <-chan struct{}) bool {
	t.Helper()

	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		select {
		case <-done:
			return false
		default:
		}

		var n int
		require.NoError(t, db.QueryRow(context.Background(), `
			SELECT count(*) FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND query LIKE '%' || $1 || '%' AND pid <> pg_backend_pid()`, fragment).Scan(&n))

		if n > 0 {
			return true
		}
	}

	t.Fatalf("neither finished nor waited on a lock within 10 s: %s", fragment)

	return false
}

// ownedByLive is how many partitions have an owner whose lease has not expired.
func ownedByLive(t testing.TB, db *pgxpool.Pool) int {
	t.Helper()

	var n int
	require.NoError(t, db.QueryRow(context.Background(), `
		SELECT count(*) FROM v2_partition p JOIN v2_process s ON s.process_id = p.owner_process_id
		WHERE s.expires_at > now()`).Scan(&n))

	return n
}

// A process whose claim fails on every tick must not shrink its peers' fair share: the
// partitions they give up for it would sit unowned (LeaseLiveness.claim-fails).
func TestPool_PeerThatCannotClaim_DoesNotLeavePartitionsUnowned(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := startPostgres(t)

	a := newTestPool(t, db, time.Hour)
	b := newTestPool(t, db, time.Hour)

	// A and B split the 64 partitions
	for range 3 {
		a.reconcile(ctx)
		b.reconcile(ctx)
	}

	require.Len(t, a.Owned(), 32)
	require.Len(t, b.Owned(), 32)

	// C runs as a role that may not update v2_partition: everything else it does works, its claim
	// fails on every tick
	mustExec(t, db, `CREATE ROLE test_no_claim LOGIN PASSWORD 'test_no_claim'`)
	mustExec(t, db, `GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO test_no_claim`)
	mustExec(t, db, `GRANT USAGE, SELECT, UPDATE ON ALL SEQUENCES IN SCHEMA public TO test_no_claim`)
	mustExec(t, db, `REVOKE UPDATE ON v2_partition FROM test_no_claim`)

	config := db.Config()
	config.ConnConfig.User = "test_no_claim"
	config.ConnConfig.Password = "test_no_claim"

	cdb, err := pgxpool.NewWithConfig(ctx, config)
	require.NoError(t, err)
	t.Cleanup(cdb.Close)

	c := newTestPool(t, cdb, time.Hour)

	for range 3 {
		c.reconcile(ctx)
		a.reconcile(ctx)
		b.reconcile(ctx)
	}

	require.Empty(t, c.Owned(), "precondition: C's claim fails")

	assert.Equal(t, 64, ownedByLive(t, db),
		"invariant: every partition has a live owner while A and B tick; A owns %d and B %d, because C, whose claim fails, counts toward the fair share",
		len(a.Owned()), len(b.Owned()))
}

// A process whose lease has expired, and whose tick renews it while another process's claim takes
// its partitions over, can come away with grants for them. The partition rows decide: once the
// takeover commits, the fence refuses those grants, and the process's next tick drops them.
func TestPool_RenewalDuringTakeover_StaleGrantsAreRefused(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := startPostgres(t)

	a := newTestPool(t, db, time.Hour)
	a.reconcile(ctx)
	require.Len(t, a.Owned(), 64)

	expireLease(t, db, a.ProcessID())

	// B's claim has taken A's partitions over and has not committed yet
	takeover, err := db.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { takeover.Rollback(context.Background()) }) // nolint: errcheck

	var taken int
	require.NoError(t, takeover.QueryRow(ctx, `SELECT count(*) FROM v2_claim_partitions($1, INTERVAL '1 hour')`, uuid.New()).Scan(&taken))
	require.Equal(t, 64, taken, "precondition: B's claim takes every partition A held")

	// A's tick renews A's lease meanwhile, and either finishes or waits for the takeover
	ticked := make(chan struct{})

	go func() {
		a.reconcile(ctx)
		close(ticked)
	}()

	waitForLockWait(t, db, "v2_claim_partitions", ticked)

	require.NoError(t, takeover.Commit(ctx))
	<-ticked

	require.Len(t, a.Owned(), 64, "precondition: A's tick read before the takeover committed and lists the partitions A held")

	for _, grant := range a.Owned() {
		err := a.repo.Scheduler().Fence(ctx, db, grant, a.ProcessID())
		require.ErrorIs(t, err, repov2.ErrNotOwner,
			"invariant: the fence refuses a grant for a partition another process took over; A's grant %+v passed after B's takeover committed", grant)
	}

	a.reconcile(ctx)

	assert.Empty(t, a.Owned(),
		"invariant: a process's next tick lists only what it owns; A still lists %d of the partitions B took over", len(a.Owned()))
}

// A process that loses its partitions and claims them back between two of its ticks reports the
// change: another process owned them in between, so whatever runs for them must start over.
func TestPool_LostAndRegained_ReportsTheChange(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := startPostgres(t)

	a := newTestPool(t, db, time.Hour)

	var (
		mu      sync.Mutex
		reports int
	)

	a.OnOwnershipChange(func(_ []repov2.Grant) {
		mu.Lock()
		reports++
		mu.Unlock()
	})

	a.reconcile(ctx)
	require.Len(t, a.Owned(), 64)

	lost := a.Owned()[0]

	// A stalls for longer than its lease; B takes everything over and hands it back as it shuts down
	expireLease(t, db, a.ProcessID())

	b := newTestPool(t, db, time.Hour)
	b.reconcile(ctx)
	require.Len(t, b.Owned(), 64)

	b.setOwned(nil)
	require.NoError(t, b.repo.Scheduler().ReleasePartitions(ctx, b.ProcessID()))
	require.NoError(t, b.repo.Processes().Delete(ctx, b.ProcessID()))

	mu.Lock()
	before := reports
	mu.Unlock()

	// A's next tick claims the same partitions again
	a.reconcile(ctx)
	require.Len(t, a.Owned(), 64)

	mu.Lock()
	after := reports
	mu.Unlock()

	assert.Greater(t, after, before,
		"invariant: a process that claims a partition another process owned since its last tick reports a change of ownership; A's tick after B's release reported nothing")

	// what A decided under its first grant is refused, what it decides under the new one passes
	regained := a.Owned()[0]
	require.Equal(t, lost.PartitionID, regained.PartitionID)

	err := a.repo.Scheduler().Fence(ctx, db, lost, a.ProcessID())
	assert.ErrorIs(t, err, repov2.ErrNotOwner,
		"invariant: the fence refuses a grant from before the partition changed hands; A's grant %+v passed after A claimed the partition back as %+v", lost, regained)
	assert.NoError(t, a.repo.Scheduler().Fence(ctx, db, regained, a.ProcessID()))
}

// The claim at the start of a tick is the process's lease renewal, so a tick must end well within the
// lease even when the release of its excess partitions waits for a batch that holds one of them.
func TestPool_ReleaseWaitsOnALock_TickEndsWithinTheLease(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := startPostgres(t)

	a := newTestPool(t, db, time.Second)
	a.reconcile(ctx)
	require.Len(t, a.Owned(), 64)

	// a peer joins, so A's next tick releases half of its partitions, the last one among them
	mustExec(t, db, `SELECT v2_heartbeat_process($1, 'SCHEDULER', INTERVAL '1 hour')`, uuid.New())

	batch, err := db.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { batch.Rollback(context.Background()) }) // nolint: errcheck
	require.NoError(t, a.repo.Scheduler().Fence(ctx, batch, a.Owned()[63], a.ProcessID()))

	ticked := make(chan struct{})

	go func() {
		a.reconcile(ctx)
		close(ticked)
	}()

	require.True(t, waitForLockWait(t, db, "v2_release_partitions", ticked), "precondition: the release waits for the batch")

	select {
	case <-ticked:
	case <-time.After(a.ttl()):
		t.Errorf("invariant: a tick ends within the lease (%s); it still waits for a batch's lock, and the lease has expired", a.ttl())
		require.NoError(t, batch.Rollback(ctx))
		<-ticked
	}
}

// The day partitions of v2_finalized_runs are for the whole database, so a scheduler creates a
// missing one even when it owns no scheduler partition.
func TestPool_OwnsNoPartition_FinalizedRunPartitionsAreStillCreated(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := startPostgres(t)

	a := newTestPool(t, db, time.Hour)
	require.Empty(t, a.Owned(), "the pool has not claimed anything")

	// the partition for the day after tomorrow is missing
	table := fmt.Sprintf("v2_finalized_runs_%s", time.Now().UTC().AddDate(0, 0, 2).Format("20060102"))
	mustExec(t, db, fmt.Sprintf(`DROP TABLE %s`, table))

	a.ensureFinalizedRunPartitions(ctx)

	var exists bool
	require.NoError(t, db.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists))

	assert.True(t, exists, "invariant: a scheduler creates the v2_finalized_runs day partitions whether or not it owns a scheduler partition; %s is missing", table)
}

// BenchmarkClaimTick times one ownership tick of a process that holds its share already, the steady
// state: renew the lease, claim nothing new, keep what it owns.
func BenchmarkClaimTick(b *testing.B) {
	ctx := context.Background()
	db := startPostgres(b)

	a := newTestPool(b, db, time.Hour)
	a.reconcile(ctx)
	require.Len(b, a.Owned(), 64)

	for b.Loop() {
		a.reconcile(ctx)
	}
}
