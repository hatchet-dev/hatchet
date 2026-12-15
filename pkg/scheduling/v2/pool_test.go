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
	opts.RollInterval = time.Hour

	return NewSchedulingPool(repov2.NewRepository(db, &l), &l, opts)
}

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
// partitions they give up for it would sit unowned (LeaseLiveness, today-b).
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

// A process whose lease renewal hangs drops its partitions before its lease expires, so it never
// believes it owns a partition another process has claimed (PartitionOwnership, OneBeliever).
func TestPool_RenewalHangs_DropsPartitionsBeforeAnotherClaims(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := startPostgres(t)

	// a tenant on v2: the pool's loops do nothing without one
	mustExec(t, db, `INSERT INTO v2_tenant (id, name, slug) VALUES ($1, 'tenant', 'tenant')`, uuid.New())

	a := newTestPool(t, db, 200*time.Millisecond)

	stop, err := a.Start(ctx)
	require.NoError(t, err)

	require.Eventually(t, func() bool { return len(a.Owned()) == 64 }, 10*time.Second, 10*time.Millisecond, "A claims every partition")

	// the fault: A's renewal hangs on a lock on its own process row
	lock, err := db.Begin(ctx)
	require.NoError(t, err)

	_, err = lock.Exec(ctx, `SELECT 1 FROM v2_process WHERE process_id = $1 FOR UPDATE`, a.ProcessID())
	require.NoError(t, err)

	t.Cleanup(func() {
		lock.Rollback(ctx) // nolint: errcheck
		stop()             // nolint: errcheck
	})

	// B ticks until it takes partitions over, which it can once A's lease has expired
	b := newTestPool(t, db, time.Hour)

	require.Eventually(t, func() bool {
		b.reconcile(ctx)
		return len(b.Owned()) > 0
	}, 10*time.Second, 20*time.Millisecond, "B claims A's partitions")

	assert.Empty(t, a.Owned(),
		"invariant: at most one process believes it owns a partition; B owns %d partitions and A, whose renewal hangs, still believes it owns %d",
		len(b.Owned()), len(a.Owned()))
}

// A process that loses its partitions and claims them back between two of its ticks reports the
// change: another process owned them in between, so whatever runs for them must start over
// (OwnershipGeneration, today-regain).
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
	require.NoError(t, b.repo.Scheduler().DeleteProcess(ctx, b.ProcessID()))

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

// The roll tick creates the finalized view's daily partitions whatever happens to the roll.
func TestPool_RollFails_FinalizedPartitionsAreStillCreated(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	db := startPostgres(t)

	a := newTestPool(t, db, time.Hour)
	a.reconcile(ctx)
	require.Len(t, a.Owned(), 64)

	// the fault: partition 0's roll cannot read its event sequence
	mustExec(t, db, `ALTER SEQUENCE v2_event_id_s0 RENAME TO v2_event_id_s0_gone`)

	// the partition for the day after tomorrow is missing
	table := fmt.Sprintf("v2_finalized_runs_%s", time.Now().UTC().AddDate(0, 0, 2).Format("20060102"))
	mustExec(t, db, fmt.Sprintf(`DROP TABLE %s`, table))

	a.roll(ctx)

	var exists bool
	require.NoError(t, db.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists))

	assert.True(t, exists, "invariant: the roll tick creates the finalized view's daily partitions whatever happens to the roll; %s is missing after partition 0's roll failed", table)
}

// BenchmarkClaimTick times one ownership tick of a process that holds its share already, the
// steady state: renew the lease, claim nothing new, place no tenant, keep what it owns.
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
