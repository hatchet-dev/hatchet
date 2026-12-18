package v2

import (
	"container/list"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/scheduling/v1/concurrency"
)

// The scheduler of one namespace, start to finish:
//
//  1. load builds the state from a snapshot of the views.
//  2. apply moves the state with each event of the namespace's log, in any order and any number of
//     times: every handler is idempotent against the pointer of the task or worker it changes.
//  3. pass decides from the state and an instant alone, and marks what it decided pending.
//  4. The namespace loop (namespace_manager.go) writes the decisions, applies the events the write
//     returns, and calls releaseUnwritten, so the next pass decides afresh on whatever was not
//     written.
//
// The scheduler's own decisions come back through apply like every other event, so the state is
// always what the log says.

func newScheduler(tenantID uuid.UUID, namespace string, tenantNamespaceID int64, opts PoolOpts) *scheduler {
	return &scheduler{
		tenantID:          tenantID,
		namespace:         namespace,
		tenantNamespaceID: tenantNamespaceID,
		ackTimeout:        opts.AckTimeout,
		heartbeatTimeout:  opts.HeartbeatTimeout,
		maxReassignments:  opts.MaxReassignments,
		tasks:             make(map[uuid.UUID]*task),
		assigned:          make(map[uuid.UUID]*task),
		pendingTasks:      make(map[uuid.UUID]*task),
		queues:            make(map[string]*list.List),
		plain:             make(map[string]int),
		slotTypes:         make(map[string]map[string]int),
		backoff:           make(map[uuid.UUID]*task),
		restores:          make(map[uuid.UUID]struct{}),
		tombstones:        make(map[uuid.UUID]int64),
		workers:           make(map[uuid.UUID]*worker),
		byID:              make(map[uuid.UUID]*worker),
		gone:              make(map[uuid.UUID]int64),
		groups:            make(map[groupKey]*concurrency.Group),
		bySlot:            make(map[int64]*task),
		rateLimits:        make(map[string]*rateLimit),
		pauses:            make(map[uuid.UUID]versionPause),
		waits:             make(map[uuid.UUID]map[int64]*wait),
		waitsUntil:        time.Unix(1<<62, 0),
		waitHorizon:       opts.WaitHorizon,
		ready:             make(map[waitKey]*wait),
		unrecorded:        make(map[waitKey]*wait),
		waitTombstones:    make(map[waitKey]int64),
		eventWaits:        make(map[string]map[waitKey]struct{}),
	}
}

// load builds the state from the snapshot's views; the pointers come with the rows.
func (s *scheduler) load(snap *repov2.NamespaceSnapshot) {
	for _, w := range snap.Workers {
		up := s.up(w.TopicID, w.ID, w.ProcessID, w.DurableProcessID, w.Actions, w.Slots)
		up.setLabels(w.Labels)
		up.lastEventID = w.LastEventID
		up.stale = !w.ProcessLive
	}

	for _, row := range snap.RateLimits {
		s.loadRateLimit(row)
	}

	for _, v := range snap.PausedVersions {
		s.setPause(v.ID, versionPause{paused: true, at: v.PausedAt, ttl: v.QueueTTL})
	}

	concurrency := concurrencyByTask(snap.Concurrency)

	for _, row := range snap.Runs {
		s.loadRun(row, concurrency[row.ID])
	}

	s.waitsUntil = snap.WaitsUntil

	var waits []waitRow

	for _, row := range snap.Waits {
		if row.Kind == sqlcv2.V2WaitKindTASKCOMPLETION {
			s.loadWaiter(row)
		} else {
			waits = append(waits, waitRowOf(row))
		}
	}

	s.loadWaits(waits)
}

// goLive starts the clocks that only run once the namespace has caught up with its log. A worker
// loaded UP on a dead process is stranded (its WORKER_DOWN was never written): its clock starts a
// timeout ago, so it gets nothing and the first pass downs it through the one verdict path, unless
// its process came back and a heartbeat was read meanwhile.
func (s *scheduler) goLive(now time.Time) {
	for _, w := range s.workers {
		w.lastHeartbeatAt = now

		if w.stale {
			w.lastHeartbeatAt = now.Add(-s.heartbeatTimeout)
		}
	}

	// whatever made the load necessary may have lost these deliveries
	for _, t := range s.tasks {
		if t.state == taskAssigned && !t.acked {
			t.ackBy = now.Add(s.ackTimeout)
			t.suspect = true
		}
	}
}

// prune forgets the tombstones no event can contradict any more: the reader has delivered every
// event at or below applied.
func (s *scheduler) prune(applied int64) {
	dropAtOrBelow(s.tombstones, applied)
	dropAtOrBelow(s.waitTombstones, applied)
}

// handlers is what each kind of event does to the state (apply.go). A kind missing here is
// nothing to the scheduler.
var handlers = map[repov2.EventKind]handler{
	repov2.EventKindTaskCreated:   on((*scheduler).taskCreated),
	repov2.EventKindTaskCompleted: on((*scheduler).taskFinal),
	repov2.EventKindTaskFailed:    on((*scheduler).taskFinal),
	repov2.EventKindTaskCancelled: on((*scheduler).taskFinal),
	repov2.EventKindTaskSkipped:   on((*scheduler).taskFinal),

	repov2.EventKindTaskAssigned:         onTask((*scheduler).taskAssigned),
	repov2.EventKindTaskStarted:          onTask((*scheduler).taskStarted),
	repov2.EventKindTaskRequeued:         onTask((*scheduler).taskRequeued),
	repov2.EventKindTaskAssignmentLost:   onTask((*scheduler).assignmentLost),
	repov2.EventKindTaskTimeoutRefreshed: onTask((*scheduler).timeoutRefreshed),
	repov2.EventKindTaskEvicted:          onTask((*scheduler).taskEvicted),

	repov2.EventKindWorkerUp:         on((*scheduler).workerUp),
	repov2.EventKindWorkerHeartbeat:  on((*scheduler).workerHeartbeat),
	repov2.EventKindWorkerDown:       onWorker((*scheduler).workerDown),
	repov2.EventKindWorkerSlotsPut:   onWorker((*scheduler).workerSlotsPut),
	repov2.EventKindWorkerActionsPut: onWorker((*scheduler).workerActionsPut),
	repov2.EventKindWorkerLabelsPut:  onWorker((*scheduler).workerLabelsPut),

	repov2.EventKindDurableEntryCreated:   on((*scheduler).entryCreated),
	repov2.EventKindDurableEntrySatisfied: on((*scheduler).entrySatisfied),
	repov2.EventKindWaitConditionMatched:  on((*scheduler).conditionMatched),
	repov2.EventKindUserEventReceived:     on((*scheduler).userEvent),

	repov2.EventKindRateLimitPut:      on((*scheduler).rateLimitPut),
	repov2.EventKindRateLimitPaused:   on((*scheduler).rateLimitPaused),
	repov2.EventKindTaskVersionPaused: on((*scheduler).taskVersionPaused),
}

// apply is the only way the log changes the state.
func (s *scheduler) apply(row repov2.EventRow) {
	if h, ok := handlers[row.Kind]; ok {
		h(s, row)
	}
}

// pass makes one pass's decisions (decide.go). The same state and instant give the same
// decisions in the same order.
func (s *scheduler) pass(now time.Time) decisions {
	var d decisions

	// a worker being downed gets no assignment, so the verdicts come first
	s.downSilentWorkers(now, &d)

	s.giveUpOverdue(now, &d)
	s.giveUpOrphaned(&d)
	s.failTimedOut(now, &d)
	s.restoreEvicted(&d)
	s.satisfyWaits(now, &d)
	s.queueRetries(now, &d)
	s.cancelExpiredPauses(now, &d)

	a := s.admit(now)
	s.cancelTurnedAway(a, &d)
	s.assign(now, a, &d)
	s.giveBack(a)

	d.wakeBy(s.nextSleep())
	d.deliveries = s.route()

	return d
}

// releaseUnwritten ends the pass's pending decisions once its written events are applied: those
// were settled by their events, so the rest were not written and are decided again next pass.
func (s *scheduler) releaseUnwritten() {
	for _, t := range inOrder(s.pendingTasks, func(*task) bool { return true }) {
		if t.pending == pendingAssign {
			s.enqueue(t)
		}

		s.settle(t)
	}

	for _, w := range s.workers {
		w.downing = false
	}

	for _, w := range s.ready {
		w.satisfying = false
	}

	for _, w := range s.unrecorded {
		for _, c := range w.conditions {
			c.recording = false
		}
	}
}
