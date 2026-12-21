//go:build !e2e && !load && !rampup && !integration

package v1

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1repo "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

// recordingQueueRepo wraps fakeQueueRepository and records RequeueRateLimitedItems calls,
// answering each with the configured next refill time and error.
type recordingQueueRepo struct {
	fakeQueueRepository

	mu           sync.Mutex
	requeueCalls int
	next         *time.Time
	err          error
}

func (r *recordingQueueRepo) RequeueRateLimitedItems(context.Context, uuid.UUID, string) (*time.Time, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requeueCalls++
	return r.next, r.err
}

func (r *recordingQueueRepo) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.requeueCalls
}

// TestQueuerRequeuesRateLimitedItemsOnFreshProcess covers the deadlock where
// tasks fill a concurrency slot, get parked in v1_rate_limited_queue_items, then
// a new queuer (scheduler restart / new lease) starts with an empty live queue.
// It must still requeue the parked rows; otherwise they hold filled concurrency
// slots forever.
func TestQueuerRequeuesRateLimitedItemsOnFreshProcess(t *testing.T) {
	repo := &recordingQueueRepo{}
	l := zerolog.Nop()

	q := &Queuer{
		repo:      repo,
		tenantId:  uuid.New(),
		queueName: "default",
		l:         &l,
	}

	q.requeueRateLimitedItems(context.Background())

	require.Equal(t, 1, repo.callCount(),
		"a fresh queuer must requeue parked rate-limited items even when the live queue is empty")
}

// Ensure recordingQueueRepo still satisfies QueueRepository.
var _ v1repo.QueueRepository = (*recordingQueueRepo)(nil)

func newRequeueTestQueuer(repo v1repo.QueueRepository) *Queuer {
	l := zerolog.Nop()

	return &Queuer{
		repo:      repo,
		tenantId:  uuid.New(),
		queueName: "default",
		l:         &l,
	}
}

// The requeue statement runs only once its scheduled time has passed: repeated calls before
// the deadline skip the database, and a call after it runs the statement again.
func TestQueuer_RequeueRateLimitedItems_RunsOnlyWhenScheduled(t *testing.T) {
	repo := &recordingQueueRepo{}
	q := newRequeueTestQueuer(repo)
	ctx := context.Background()

	q.requeueRateLimitedItems(ctx)
	q.requeueRateLimitedItems(ctx)
	q.requeueRateLimitedItems(ctx)
	require.Equal(t, 1, repo.callCount(), "calls before the scheduled time must not hit the database")

	q.nextRateLimitRequeueAt.Store(time.Now().Add(-time.Millisecond).UnixNano())
	q.requeueRateLimitedItems(ctx)
	require.Equal(t, 2, repo.callCount(), "a call after the scheduled time runs the statement")
}

// The next run is the earliest parked refill time when it is within one poll interval, and one
// poll interval otherwise: when nothing is parked, when the refill is further away, when it is
// already due, and when the statement fails.
func TestQueuer_RequeueRateLimitedItems_SchedulesNextRun(t *testing.T) {
	soon := 200 * time.Millisecond

	cases := []struct {
		name string
		next func(now time.Time) *time.Time
		err  error
		want func(now time.Time) time.Time
	}{
		{"nothing parked", func(time.Time) *time.Time { return nil }, nil, func(now time.Time) time.Time { return now.Add(queuePollInterval) }},
		{"refill within the poll interval", func(now time.Time) *time.Time { t := now.Add(soon); return &t }, nil, func(now time.Time) time.Time { return now.Add(soon) }},
		{"refill beyond the poll interval", func(now time.Time) *time.Time { t := now.Add(5 * queuePollInterval); return &t }, nil, func(now time.Time) time.Time { return now.Add(queuePollInterval) }},
		{"refill already due", func(now time.Time) *time.Time { t := now.Add(-soon); return &t }, nil, func(now time.Time) time.Time { return now.Add(-soon) }},
		{"statement error", func(now time.Time) *time.Time { t := now.Add(soon); return &t }, errors.New("boom"), func(now time.Time) time.Time { return now.Add(queuePollInterval) }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			repo := &recordingQueueRepo{next: tc.next(now), err: tc.err}
			q := newRequeueTestQueuer(repo)

			q.requeueRateLimitedItems(context.Background())

			require.Equal(t, 1, repo.callCount())
			require.WithinDuration(t, tc.want(now), time.Unix(0, q.nextRateLimitRequeueAt.Load()), 50*time.Millisecond)
		})
	}
}

// blockingFlushQueueRepo serves a queue whose items leave it when assigned,
// blocks the first flush until released and records every flush.
type blockingFlushQueueRepo struct {
	fakeQueueRepository

	flushStarted chan struct{}
	flushRelease chan struct{}

	mu        sync.Mutex
	items     []*sqlcv1.V1QueueItem
	listCalls int
	flushes   []*v1repo.AssignResults
}

func (r *blockingFlushQueueRepo) ListQueueItems(context.Context, int) ([]*sqlcv1.V1QueueItem, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.listCalls++
	return append([]*sqlcv1.V1QueueItem(nil), r.items...), nil
}

func (r *blockingFlushQueueRepo) MarkQueueItemsProcessed(_ context.Context, res *v1repo.AssignResults) ([]*v1repo.AssignedItem, []*v1repo.AssignedItem, error) {
	r.mu.Lock()
	r.flushes = append(r.flushes, res)
	n := len(r.flushes)

	for _, assigned := range res.Assigned {
		r.items = slices.DeleteFunc(r.items, func(qi *sqlcv1.V1QueueItem) bool { return qi.ID == assigned.QueueItem.ID })
	}
	r.mu.Unlock()

	if n == 1 {
		close(r.flushStarted)
		<-r.flushRelease
	}

	return res.Assigned, nil, nil
}

func (r *blockingFlushQueueRepo) listCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.listCalls
}

func (r *blockingFlushQueueRepo) flushCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.flushes)
}

func (r *blockingFlushQueueRepo) flush(i int) *v1repo.AssignResults {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.flushes[i]
}

// A capacity wake that arrives while a batch's misses are still being flushed
// finds them unacked and assigns nothing; the batch must re-queue once the
// flush acks them instead of leaving them to the next poll. This drives the
// slots path end to end: a heuristic replenish rebuilds the starved action,
// advances the capacity epoch and wakes the queue through the tenant manager;
// the re-queue comes from loopQueue asking isWorkerCapacityUpdated after the
// flush (TestQueuerReplaysWakeLostWhileMissedItemInFlight covers the same
// question for a forced replenish that sends no wake at all).
func TestQueuer_CapacityRestoredDuringFlushRequeuesMisses(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	s := newTestScheduler(t, tenantId, starvedActionRepo(map[uuid.UUID]map[string]int32{
		workerId: {v1repo.SlotTypeDefault: 1, v1repo.SlotTypeDurable: 10},
	}))
	s.setWorkers([]*v1repo.ListActiveWorkersResult{testWorker(workerId)})

	// drained default pool, idle durable pool
	w := &worker{ListActiveWorkersResult: testWorker(workerId)}
	used := newSlot(w, v1repo.SlotTypeDefault)
	used.used = true
	slots := []*slot{used}
	for i := 0; i < 10; i++ {
		slots = append(slots, newSlot(w, v1repo.SlotTypeDurable))
	}
	a := seedActionPools(t, s, "A", slots...)
	onLoop(t, s, func() { a.lastReplenishedWorkerCount = 1 })

	qi := testQI(tenantId, "A", 1)
	qr := &blockingFlushQueueRepo{
		items:        []*sqlcv1.V1QueueItem{qi},
		flushStarted: make(chan struct{}),
		flushRelease: make(chan struct{}),
	}

	l := zerolog.Nop()
	q := &Queuer{
		repo:          qr,
		tenantId:      tenantId,
		queueName:     qi.Queue,
		l:             &l,
		s:             s,
		limit:         100,
		resultsCh:     make(chan *QueueResults, 16),
		notifyQueueCh: make(chan map[string]string, 1),
		unackedMu:     newRWMu(&l),
		unacked:       make(map[int64]struct{}),
		unassigned:    make(map[int64]*sqlcv1.V1QueueItem),
		unassignedMu:  newMu(&l),
	}
	tm := &tenantManager{queuers: []*Queuer{q}}
	s.onCapacityRestored = func(queues []string) { tm.notifyQueuers(context.Background(), queues) }

	// released below once the wake has been observed; on an early failure the
	// cleanup releases it so the held flush goroutine is not orphaned
	release := sync.OnceFunc(func() { close(qr.flushRelease) })
	t.Cleanup(release)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go q.loopQueue(ctx)

	// first tick: the item misses and its flush blocks with the item unacked
	q.queue(ctx)
	select {
	case <-qr.flushStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("the miss was never flushed")
	}
	require.Equal(t, 1, qr.listCount())

	// the rebuild restores the default slot and wakes the queue while the
	// flush is pending; that tick refills but filters out the unacked item
	require.NoError(t, s.replenish(ctx, false))
	require.Eventually(t, func() bool { return qr.listCount() == 2 }, 5*time.Second, time.Millisecond)
	require.Equal(t, 1, qr.flushCount(), "the early wake must not have assigned anything")

	// once the flush acks the miss, the batch re-queues and the retry assigns
	// the item well inside the 1 s poll interval
	released := time.Now()
	release()
	require.Eventually(t, func() bool { return qr.flushCount() >= 2 }, 500*time.Millisecond, time.Millisecond,
		"the missed item was not retried after the flush acked it")
	require.Less(t, time.Since(released), 900*time.Millisecond)

	retry := qr.flush(1)
	require.Len(t, retry.Assigned, 1)
	require.Equal(t, qi.ID, retry.Assigned[0].QueueItem.ID)
	require.Equal(t, workerId, retry.Assigned[0].WorkerId)
	require.Empty(t, retry.Unassigned)
}

// lostWakeQueueRepo serves one queue item on every refill until it is assigned, holds the
// first flush open until the test releases it, and exposes the two points a test has to
// order itself against: a refill that came back empty (the item was in q.unacked) and the
// item's assignment.
type lostWakeQueueRepo struct {
	fakeQueueRepository

	item *sqlcv1.V1QueueItem

	refills  atomic.Int64
	flushes  atomic.Int64
	assigned atomic.Int64

	flushStarted chan struct{}
	releaseFlush chan struct{}
	emptyRefill  chan struct{}
}

func (r *lostWakeQueueRepo) ListQueueItems(context.Context, int) ([]*sqlcv1.V1QueueItem, error) {
	r.refills.Add(1)

	if r.assigned.Load() > 0 {
		return nil, nil
	}

	return []*sqlcv1.V1QueueItem{r.item}, nil
}

// GetTaskRateLimits runs right after refillQueue with the items it returned, so an empty
// slice means the tick found nothing to assign.
func (r *lostWakeQueueRepo) GetTaskRateLimits(_ context.Context, _ *v1repo.OptimisticTx, qis []*sqlcv1.V1QueueItem) (map[int64]map[string]int32, map[string]v1repo.RateLimitDefinition, error) {
	if len(qis) == 0 {
		select {
		case r.emptyRefill <- struct{}{}:
		default:
		}
	}

	return nil, nil, nil
}

func (r *lostWakeQueueRepo) MarkQueueItemsProcessed(_ context.Context, ar *v1repo.AssignResults) ([]*v1repo.AssignedItem, []*v1repo.AssignedItem, error) {
	if r.flushes.Add(1) == 1 {
		close(r.flushStarted)
		<-r.releaseFlush
	}

	r.assigned.Add(int64(len(ar.Assigned)))

	return ar.Assigned, nil, nil
}

func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()

	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal(what)
	}
}

// TestQueuerReplaysWakeLostWhileMissedItemInFlight covers the 50 ms mode of the
// low-latency harness at 10 slots: an item misses capacity and, while its flush is
// still running (the item sits in q.unacked, invisible to refillQueue), a replenish
// rebuilds the pools with a free slot. Whether the wake-up for that capacity was
// consumed by a tick that could not see the item, or was never sent (the periodic
// replenish does not notify), nothing would wake the queuer once the item came back.
// The post-flush path wakes it when the capacity epoch moved during the flight
// (isWorkerCapacityUpdated), and only then.
func TestQueuerReplaysWakeLostWhileMissedItemInFlight(t *testing.T) {
	for _, tc := range []struct {
		name             string
		rebuild          bool
		wakeDuringFlight bool
	}{
		{name: "pools rebuilt and the wake-up consumed during the flight: replayed", rebuild: true, wakeDuringFlight: true},
		{name: "pools rebuilt with no wake-up during the flight: replayed", rebuild: true},
		{name: "no rebuild: no extra tick", wakeDuringFlight: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tenantId := uuid.New()
			workerId := uuid.New()

			// a replenish finds one free default slot on the worker
			s := newTestScheduler(t, tenantId, &mockAssignmentRepo{
				listActionsForWorkersFn: func(context.Context, uuid.UUID, []uuid.UUID) ([]*sqlcv1.ListActionsForWorkersRow, error) {
					return []*sqlcv1.ListActionsForWorkersRow{{WorkerId: workerId, ActionId: sqlchelpers.TextFromStr("A")}}, nil
				},
				listAvailableSlotsForWorkersFn: func(context.Context, uuid.UUID, sqlcv1.ListAvailableSlotsForWorkersParams) ([]*sqlcv1.ListAvailableSlotsForWorkersRow, error) {
					return []*sqlcv1.ListAvailableSlotsForWorkersRow{{ID: workerId, AvailableSlots: 1}}, nil
				},
			})
			s.setWorkers([]*v1repo.ListActiveWorkersResult{testWorker(workerId)})

			// until then the worker's only default slot is in use, so the item misses
			w := &worker{ListActiveWorkersResult: testWorker(workerId)}
			used := newSlot(w, v1repo.SlotTypeDefault)
			used.used = true
			seedActionPools(t, s, "A", used)

			repo := &lostWakeQueueRepo{
				item:         testQI(tenantId, "A", 1),
				flushStarted: make(chan struct{}),
				releaseFlush: make(chan struct{}),
				emptyRefill:  make(chan struct{}, 16),
			}

			l := zerolog.Nop()
			q := &Queuer{
				repo:          repo,
				tenantId:      tenantId,
				queueName:     "q",
				l:             &l,
				s:             s,
				limit:         100,
				resultsCh:     make(chan *QueueResults, 16),
				notifyQueueCh: make(chan map[string]string, 1),
				unackedMu:     newRWMu(&l),
				unacked:       make(map[int64]struct{}),
				unassigned:    make(map[int64]*sqlcv1.V1QueueItem),
				unassignedMu:  newMu(&l),
			}

			ctx, cancel := context.WithCancel(context.Background())
			loopDone := make(chan struct{})
			go func() {
				defer close(loopDone)
				q.loopQueue(ctx)
			}()

			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(repo.releaseFlush) }) }
			t.Cleanup(func() {
				release()
				cancel()
				<-loopDone
			})

			// tick 1: the item misses and its flush is held open
			q.queue(ctx)
			waitFor(t, repo.flushStarted, "the missed item's flush did not start")

			// capacity comes back while the item is in flight
			if tc.rebuild {
				require.NoError(t, s.replenish(ctx, true))
			}

			// the wake-up for the new capacity finds nothing: tick 2 refills while the
			// item is still unacked, so it is filtered out
			if tc.wakeDuringFlight {
				q.queue(ctx)
				waitFor(t, repo.emptyRefill, "tick 2 did not run an empty refill")
			}

			release()

			if tc.rebuild {
				// no other wake-up exists and the poll floor is 1 s, so an assignment
				// within 500 ms can only come from the replayed wake-up
				require.Eventually(t, func() bool { return repo.assigned.Load() == 1 }, 500*time.Millisecond, time.Millisecond,
					"the wake-up lost while the item was in flight must be replayed once it is back")
			} else {
				require.Eventually(t, func() bool {
					q.unassignedMu.Lock()
					defer q.unassignedMu.Unlock()
					_, ok := q.unassigned[repo.item.ID]
					return ok
				}, 5*time.Second, time.Millisecond, "the flush must return the item to q.unassigned")

				refills := repo.refills.Load()
				require.Never(t, func() bool { return repo.refills.Load() != refills }, 300*time.Millisecond, 10*time.Millisecond,
					"without a rebuild there is no capacity to retry against and nothing to replay")
				require.Zero(t, repo.assigned.Load())
			}
		})
	}
}

// TestQueuerQueueCoalescesIntoBufferedWake pins the rule the replay relies on: a wake-up is
// dropped only while another is buffered and not yet consumed, never while one is merely
// being delivered, and the caller never blocks.
func TestQueuerQueueCoalescesIntoBufferedWake(t *testing.T) {
	l := zerolog.Nop()
	q := &Queuer{l: &l, notifyQueueCh: make(chan map[string]string, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	q.queue(ctx)
	q.queue(ctx)
	require.Len(t, q.notifyQueueCh, 1, "a second wake-up coalesces into the buffered one")

	<-q.notifyQueueCh
	q.queue(ctx)
	require.Len(t, q.notifyQueueCh, 1, "once the buffered wake-up is consumed the next one is delivered, canceled context or not")
}

// TestQueuerQueueAfterCoalescesPendingWakes pins the same rule for a delayed wake: a second
// request while one is waiting does not start its own, and a request made after it has fired
// is delivered. The second deadline is later, and the first wake is drained before it.
// notifyQueueCh holds one wake, so two timers with the same deadline can both fire before the
// drain and look coalesced.
func TestQueuerQueueAfterCoalescesPendingWakes(t *testing.T) {
	l := zerolog.Nop()
	q := &Queuer{l: &l, notifyQueueCh: make(chan map[string]string, 1)}
	ctx := context.Background()

	const secondDelay = 300 * time.Millisecond

	q.queueAfter(ctx, 20*time.Millisecond)
	q.queueAfter(ctx, secondDelay)

	require.Eventually(t, func() bool {
		return len(q.notifyQueueCh) == 1
	}, secondDelay/2, time.Millisecond)

	<-q.notifyQueueCh

	require.Never(t, func() bool {
		return len(q.notifyQueueCh) > 0
	}, secondDelay, 5*time.Millisecond, "the second request must not produce its own wake")

	q.queueAfter(ctx, time.Millisecond)

	require.Eventually(t, func() bool {
		return len(q.notifyQueueCh) == 1
	}, time.Second, time.Millisecond, "a request made after the pending wake fired must be delivered")
}

// An item that commits late can be missed by every read in a burst of wake-ups. Finding it takes two
// more polls, one to recompute the queue's minimum id and one to read the item, so the burst's
// empty reads must not back off the poll timer.
func TestQueuer_EmptyReadsFromWakesDoNotBackOffPolling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tenantId := uuid.New()
		repo := &lostWakeQueueRepo{}
		repo.assigned.Store(1) // every read is empty

		l := zerolog.Nop()
		q := &Queuer{
			repo:          repo,
			tenantId:      tenantId,
			queueName:     "q",
			l:             &l,
			s:             newTestScheduler(t, tenantId, &mockAssignmentRepo{}),
			limit:         100,
			resultsCh:     make(chan *QueueResults, 16),
			notifyQueueCh: make(chan map[string]string, 1),
			unackedMu:     newRWMu(&l),
			unacked:       make(map[int64]struct{}),
			unassigned:    make(map[int64]*sqlcv1.V1QueueItem),
			unassignedMu:  newMu(&l),
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		go q.loopQueue(ctx)

		const wakes = 10

		for range wakes {
			q.queue(ctx)
			synctest.Wait()
		}

		require.EqualValues(t, wakes, repo.refills.Load())

		time.Sleep(2 * (queuePollInterval + queuePollInterval/2))
		synctest.Wait()

		require.GreaterOrEqual(t, repo.refills.Load(), int64(wakes+2))
	})
}

// failingFlushQueueRepo always has two items to hand out and fails every flush.
type failingFlushQueueRepo struct {
	fakeQueueRepository

	items   []*sqlcv1.V1QueueItem
	flushes atomic.Int64
	flushed chan struct{}
}

func (r *failingFlushQueueRepo) ListQueueItems(context.Context, int) ([]*sqlcv1.V1QueueItem, error) {
	return r.items, nil
}

func (r *failingFlushQueueRepo) MarkQueueItemsProcessed(context.Context, *v1repo.AssignResults) ([]*v1repo.AssignedItem, []*v1repo.AssignedItem, error) {
	if r.flushes.Add(1) == 1 {
		close(r.flushed)
	}

	return nil, nil, errors.New("write failed")
}

// A batch that assigns one item and misses another under a failing write nacks
// the assignment, which returns its slot to the pool. That must not count as
// capacity changing while the missed item was in flight: only a replenish that
// installs rebuilt pools advances the epoch, so the missed item waits for the
// poll timer. Were a nack to advance it, the tick would replay itself, assign
// and fail again, and hammer the database once per failed flush.
func TestQueuer_FailedFlushDoesNotReplayItself(t *testing.T) {
	tenantId := uuid.New()
	workerId := uuid.New()

	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})

	// one free slot for two items: every tick assigns one and misses one
	w := &worker{ListActiveWorkersResult: testWorker(workerId)}
	seedActionPools(t, s, "A", newSlot(w, v1repo.SlotTypeDefault))

	repo := &failingFlushQueueRepo{
		items:   []*sqlcv1.V1QueueItem{testQI(tenantId, "A", 1), testQI(tenantId, "A", 2)},
		flushed: make(chan struct{}),
	}

	l := zerolog.Nop()
	q := &Queuer{
		repo:          repo,
		tenantId:      tenantId,
		queueName:     "q",
		l:             &l,
		s:             s,
		limit:         100,
		resultsCh:     make(chan *QueueResults, 16),
		notifyQueueCh: make(chan map[string]string, 1),
		unackedMu:     newRWMu(&l),
		unacked:       make(map[int64]struct{}),
		unassigned:    make(map[int64]*sqlcv1.V1QueueItem),
		unassignedMu:  newMu(&l),
	}

	ctx, cancel := context.WithCancel(context.Background())
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		q.loopQueue(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-loopDone
	})

	epoch := s.capacityEpochNow()

	q.queue(ctx)
	waitFor(t, repo.flushed, "the first flush did not run")

	// the poll floor is 1 s, so a second flush within 300 ms can only be a replay
	require.Never(t, func() bool { return repo.flushes.Load() > 1 }, 300*time.Millisecond, 5*time.Millisecond,
		"a tick whose own nack returned the slot must not replay itself")
	require.False(t, s.isWorkerCapacityUpdated(epoch), "the nack is not an epoch change")

	// the nacked slot is back for the next tick; the missed item is retryable in
	// place and the failed one is re-read from the database on the next refill
	onLoop(t, s, func() {
		require.Len(t, s.poolsByWorker[workerId][v1repo.SlotTypeDefault].free, 1)
	})
	q.unassignedMu.Lock()
	require.Len(t, q.unassigned, 1)
	require.Contains(t, q.unassigned, repo.items[1].ID)
	q.unassignedMu.Unlock()
}

// queueTableRepo serves the queue table from a slice the test edits between passes: appending an
// item models a task being enqueued, removing one models its row being deleted outside the
// queuer, for example when the task is cancelled.
type queueTableRepo struct {
	fakeQueueRepository

	table []*sqlcv1.V1QueueItem
}

func (r *queueTableRepo) ListQueueItems(_ context.Context, limit int) ([]*sqlcv1.V1QueueItem, error) {
	return slices.Clone(r.table[:min(limit, len(r.table))]), nil
}

func (r *queueTableRepo) enqueue(item *sqlcv1.V1QueueItem) {
	r.table = append(r.table, item)
}

func (r *queueTableRepo) remove(item *sqlcv1.V1QueueItem) {
	r.table = slices.DeleteFunc(r.table, func(qi *sqlcv1.V1QueueItem) bool { return qi.ID == item.ID })
}

// A task can leave the queue table while the queuer holds its item as unassigned (no worker had a
// free slot), for example when the task is cancelled. The queuer learns about it only from its next
// read of the table, and must then forget the item.
//
// If it doesn't, these stale entries accumulate. Once they reach the queue limit, refillQueue reads
// the table at most once every 990ms and, between reads, retries only the entries it already holds,
// so a newly enqueued item waits up to a second before the queuer sees it.
func TestQueuer_ForgetsUnassignedItemsThatLeftTheQueue(t *testing.T) {
	l := zerolog.Nop()
	repo := &queueTableRepo{}
	q := &Queuer{
		repo:         repo,
		l:            &l,
		limit:        3,
		unackedMu:    newRWMu(&l),
		unacked:      make(map[int64]struct{}),
		unassignedMu: newMu(&l),
		unassigned:   make(map[int64]*sqlcv1.V1QueueItem),
	}

	// pass runs the queue loop's read-then-ack cycle with no free worker slot: every item the read
	// returns comes back unassigned. It returns the IDs the read returned.
	pass := func() []int64 {
		t.Helper()

		qis, err := q.refillQueue(context.Background())
		require.NoError(t, err)

		q.ack(&assignResults{unassigned: qis})

		ids := make([]int64, 0, len(qis))
		for _, qi := range qis {
			ids = append(ids, qi.ID)
		}

		return ids
	}

	unassignedIDs := func() []int64 {
		q.unassignedMu.Lock()
		defer q.unassignedMu.Unlock()

		ids := make([]int64, 0, len(q.unassigned))
		for id := range q.unassigned {
			ids = append(ids, id)
		}

		return ids
	}

	// One task waits for a worker the whole time. It stays in the table, so the queuer keeps it.
	stillWaiting := &sqlcv1.V1QueueItem{ID: 1}
	repo.enqueue(stillWaiting)
	pass()

	// Two more tasks each wait for a worker and are then cancelled. Each passes through one read
	// as unassigned before its row leaves the table.
	for _, cancelled := range []*sqlcv1.V1QueueItem{{ID: 2}, {ID: 3}} {
		repo.enqueue(cancelled)
		pass()

		repo.remove(cancelled)
		pass()
	}

	assert.ElementsMatch(t, []int64{stillWaiting.ID}, unassignedIDs(),
		"only the task still in the queue table should be held as unassigned; the cancelled ones are stale")

	// A newly enqueued task must be picked up by the next pass.
	newTask := &sqlcv1.V1QueueItem{ID: 4}
	repo.enqueue(newTask)

	assert.Contains(t, pass(), newTask.ID,
		"the pass after an enqueue should pick up the new task, not only retry the items already held")
}

type succeedingOptimisticRepo struct {
	v1repo.OptimisticSchedulingRepository
}

func (succeedingOptimisticRepo) MarkQueueItemsProcessed(context.Context, *v1repo.OptimisticTx, uuid.UUID, *v1repo.AssignResults) ([]*v1repo.AssignedItem, []*v1repo.AssignedItem, error) {
	return nil, nil, nil
}

func TestQueuer_OptimisticFlushOfBatchTasksRespectsRateLimitsAndDefersSettlingToTx(t *testing.T) {
	ctx, l, tenantId := context.Background(), zerolog.Nop(), uuid.New()
	s := newTestScheduler(t, tenantId, &mockAssignmentRepo{})
	s.rl = &rateLimiter{
		l: &l, unacked: map[int64]rateLimitSet{}, unflushed: rateLimitSet{},
		dbRateLimits: rateLimitSet{"k": {key: "k", val: 1}},
	}

	var qis []*sqlcv1.V1QueueItem
	taskIdsToRateLimits, stepIdsToBatchConfig := map[int64]map[string]int32{}, map[string]bool{}
	for id := int64(1); id <= 5; id++ {
		qi := testQI(tenantId, "A", id)
		qis = append(qis, qi)
		taskIdsToRateLimits[id] = map[string]int32{"k": 1}
		stepIdsToBatchConfig[qi.StepID.String()] = true
	}

	q := &Queuer{l: &l, s: s, optimistic: succeedingOptimisticRepo{}}
	batched, rateLimited := 0, 0
	for r := range s.tryAssign(ctx, qis, nil, nil, taskIdsToRateLimits, nil, stepIdsToBatchConfig) {
		batched += len(r.batched)
		rateLimited += len(r.rateLimited) + len(r.rateLimitedToMove)
		_, _, err := q.flushToDatabaseOptimistic(ctx, r, &v1repo.OptimisticTx{}, nil)
		require.NoError(t, err)
	}

	require.Equal(t, 1, batched, "only one unit of the rate limit is available")
	require.Equal(t, 4, rateLimited)
	require.Len(t, s.rl.unacked, 1, "the batched task's units stay reserved until the transaction commits or rolls back")
}
