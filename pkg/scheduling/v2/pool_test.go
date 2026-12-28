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

func startPostgres(t testing.TB) *pgxpool.Pool {
	t.Helper()

	pool, stop, err := v2test.Start(context.Background(), false)
	require.NoError(t, err)
	t.Cleanup(stop)

	return pool
}

func newTestPool(t testing.TB, db *pgxpool.Pool, interval time.Duration) *SchedulingPool {
	t.Helper()

	l := zerolog.Nop()
	opts := DefaultPoolOpts()
	opts.OwnershipInterval = interval
	opts.ChunkCheckInterval = time.Hour

	return NewSchedulingPool(repov2.NewRepository(db, db, 30*24*time.Hour, nil, &l), &memoryPubSub{}, &l, opts)
}

// memoryPubSub delivers each message to every subscriber of its topic.
type memoryPubSub struct {
	mu       sync.Mutex
	handlers map[string][]msgqueue.MsgHandler
}

func (m *memoryPubSub) Pub(_ context.Context, topic msgqueue.Topic, msg *msgqueue.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, handle := range m.handlers[topic.Name()] {
		if err := handle(msg); err != nil {
			return err
		}
	}

	return nil
}

func (m *memoryPubSub) Sub(topic msgqueue.Topic, handler msgqueue.MsgHandler) (func() error, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.handlers == nil {
		m.handlers = make(map[string][]msgqueue.MsgHandler)
	}

	m.handlers[topic.Name()] = append(m.handlers[topic.Name()], handler)

	return func() error { return nil }, nil
}

func (m *memoryPubSub) IsReady() bool { return true }

func mustExec(t testing.TB, db *pgxpool.Pool, sql string, args ...any) {
	t.Helper()

	_, err := db.Exec(context.Background(), sql, args...)
	require.NoError(t, err)
}

func expireLease(t testing.TB, db *pgxpool.Pool, processID uuid.UUID) {
	t.Helper()
	mustExec(t, db, `UPDATE v2_process SET expires_at = now() - INTERVAL '1 second' WHERE process_id = $1`, processID)
}

// waitForLockWait returns true once another backend matching fragment is waiting on a lock, or false if done closes first.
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

func ownedByLive(t testing.TB, db *pgxpool.Pool) int {
	t.Helper()

	var n int
	require.NoError(t, db.QueryRow(context.Background(), `
		SELECT count(*) FROM v2_partition p JOIN v2_process s ON s.process_id = p.owner_process_id
		WHERE s.expires_at > now()`).Scan(&n))

	return n
}

// The model checks the same case in LeaseLiveness.claim-fails.cfg.
func TestPool_PeerThatCannotClaim_DoesNotLeavePartitionsUnowned(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := startPostgres(t)

	a := newTestPool(t, db, time.Hour)
	b := newTestPool(t, db, time.Hour)

	for range 3 {
		a.reconcile(ctx)
		b.reconcile(ctx)
	}

	require.Len(t, a.Owned(), 32)
	require.Len(t, b.Owned(), 32)

	// Give C a role that can heartbeat and read, but cannot update v2_partition so its claims always fail.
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

// A renews its expired lease while B's claim is taking A's partitions over.
func TestPool_RenewalDuringTakeover_StaleGrantsAreRefused(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := startPostgres(t)

	a := newTestPool(t, db, time.Hour)
	a.reconcile(ctx)
	require.Len(t, a.Owned(), 64)

	expireLease(t, db, a.ProcessID())

	takeover, err := db.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { takeover.Rollback(context.Background()) }) // nolint: errcheck

	var taken int
	require.NoError(t, takeover.QueryRow(ctx, `SELECT count(*) FROM v2_claim_partitions($1, INTERVAL '1 hour')`, uuid.New()).Scan(&taken))
	require.Equal(t, 64, taken, "precondition: B's claim takes every partition A held")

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

func TestPool_LostAndRegained_ReportsTheChange(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := startPostgres(t)

	a := newTestPool(t, db, time.Hour)

	var (
		mu      sync.Mutex
		reports int
	)

	a.opts.OnOwnershipChange = func(_ []repov2.Grant) {
		mu.Lock()
		reports++
		mu.Unlock()
	}

	a.reconcile(ctx)
	require.Len(t, a.Owned(), 64)

	lost := a.Owned()[0]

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

	a.reconcile(ctx)
	require.Len(t, a.Owned(), 64)

	mu.Lock()
	after := reports
	mu.Unlock()

	assert.Greater(t, after, before,
		"invariant: a process that claims a partition another process owned since its last tick reports a change of ownership; A's tick after B's release reported nothing")

	regained := a.Owned()[0]
	require.Equal(t, lost.PartitionID, regained.PartitionID)

	err := a.repo.Scheduler().Fence(ctx, db, lost, a.ProcessID())
	assert.ErrorIs(t, err, repov2.ErrNotOwner,
		"invariant: the fence refuses a grant from before the partition changed hands; A's grant %+v passed after A claimed the partition back as %+v", lost, regained)
	assert.NoError(t, a.repo.Scheduler().Fence(ctx, db, regained, a.ProcessID()))
}

func TestPool_ReleaseWaitsOnALock_TickEndsWithinTheLease(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := startPostgres(t)

	a := newTestPool(t, db, time.Second)
	a.reconcile(ctx)
	require.Len(t, a.Owned(), 64)

	// Register a live peer so A's next tick releases partitions 32..63, including the fenced one.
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

func TestPool_OwnsNoPartition_FinalizedRunPartitionsAreStillCreated(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := startPostgres(t)

	a := newTestPool(t, db, time.Hour)
	require.Empty(t, a.Owned(), "the pool has not claimed anything")

	table := fmt.Sprintf("v2_finalized_runs_%s", time.Now().UTC().AddDate(0, 0, 2).Format("20060102"))
	mustExec(t, db, fmt.Sprintf(`DROP TABLE %s`, table))

	a.maintainFinalizedRunPartitions(ctx)

	var exists bool
	require.NoError(t, db.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists))

	assert.True(t, exists, "invariant: a scheduler creates the v2_finalized_runs day partitions whether or not it owns a scheduler partition; %s is missing", table)
}

// The pools tick once an hour, so only an announcement can make them claim within the test.
func TestPool_ReleasedPartitions_AreClaimedWithoutWaitingForATick(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := startPostgres(t)
	shared := &memoryPubSub{}

	start := func() (*SchedulingPool, func() error) {
		pool := newTestPool(t, db, time.Hour)
		pool.pubsub = shared

		stop, err := pool.Start(ctx)
		require.NoError(t, err)

		stop = sync.OnceValue(stop)
		t.Cleanup(func() { _ = stop() })

		require.Eventually(t, func() bool {
			var registered bool
			err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM v2_process WHERE process_id = $1)`, pool.ProcessID()).Scan(&registered)

			return err == nil && registered
		}, 10*time.Second, 10*time.Millisecond)

		return pool, stop
	}

	owns := func(pool *SchedulingPool, n int) func() bool {
		return func() bool { return len(pool.Owned()) == n }
	}

	a, stopA := start()
	require.Eventually(t, owns(a, 64), 10*time.Second, 10*time.Millisecond)

	b, _ := start()

	require.Empty(t, b.Owned(), "precondition: A holds every partition")

	// wake only A, the first subscriber: it claims again, finds B and releases half
	require.NoError(t, shared.handlers[msgqueue.V2PartitionsReleasedTopic().Name()][0](nil))

	require.Eventually(t, owns(b, 32), 10*time.Second, 10*time.Millisecond, "invariant: a peer claims excess partitions as soon as they are released")

	require.NoError(t, stopA())

	require.Eventually(t, owns(b, 64), 10*time.Second, 10*time.Millisecond, "invariant: a peer claims all partitions of a scheduler that shuts down")
}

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
