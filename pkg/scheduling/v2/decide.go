package v2

import (
	"bytes"
	"iter"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// decisions is one pass: what it writes, and the satisfied entries it routes, by the process that
// holds the waiting task's durable stream.
type decisions struct {
	repov2.Decisions
	deliveries map[uuid.UUID][]*repov2.DispatchMessage
	// wakeAt is the earliest instant a rate limit that turned a task away could admit it, a held
	// sleep ends, or a retried task may run, zero for none: a pass then could decide what this one
	// could not
	wakeAt time.Time
}

// pass makes one pass's decisions from the state and now alone: the same state and instant give
// the same decisions, in the same order. It changes the state only by marking what it decided as
// pending; the decisions take effect when their events are read back.
func (s *scheduler) pass(now time.Time) decisions {
	var d decisions

	// verdicts first: a worker being downed gets no assignment
	d.Verdicts = s.verdicts(now)

	var given givenUp

	d.Lost = s.timeouts(now, &given)
	s.orphaned(now, &given)
	given.fails = append(given.fails, s.timedOut(now)...)
	d.Requeues, d.Fails = given.requeues, given.fails
	d.Requeues = append(d.Requeues, s.restored()...)
	d.Waits = s.wake(now)
	nextRetry := s.retryDue(now)

	expired, nextExpiry := s.pausedExpired(now)

	a := s.admit(now)
	d.Cancels = expired
	d.Cancels = append(d.Cancels, s.cancelAll(a.cancelled, now)...)
	d.Assignments, d.wakeAt = s.assign(now, a)
	d.wakeAt = earliest(earliest(earliest(d.wakeAt, s.nextSleep()), nextRetry), nextExpiry)
	s.giveBack(a)

	d.deliveries = s.route()

	return d
}

// releaseUnwritten ends the pending decisions of the pass that just wrote, once its events are
// applied: those written were settled by their events, and the rest were not written, so the next
// pass decides on their resources afresh. A pass that failed releases them all.
func (s *scheduler) releaseUnwritten() {
	for _, t := range inOrder(s.pendingTasks, func(t *task) bool { return t.pending.unwritten() }) {
		if t.pending.is(pendingAssign) {
			s.enqueue(t)
		}

		s.settle(t)
	}

	for _, w := range s.workers {
		if w.downing.unwritten() {
			w.downing = nil
		}
	}

	for _, w := range s.ready {
		if w.pending.unwritten() {
			w.pending = nil
		}
	}
}

// verdicts downs the UP workers whose last heartbeat is older than the timeout (design 2.2.1). A
// gRPC process that dies takes its workers' heartbeats with it, so this is also how a dead process
// is found.
func (s *scheduler) verdicts(now time.Time) []repov2.WorkerDown {
	var out []repov2.WorkerDown

	silent := func(w *worker) bool {
		return w.processID != uuid.Nil && w.downing == nil && w.silent(now, s.heartbeatTimeout)
	}

	for _, w := range inOrder(s.workers, silent) {
		w.downing = &pending{kind: pendingDown}
		out = append(out, repov2.WorkerDown{WorkerID: w.id, ProcessID: w.processID, Reason: repov2.WorkerDownHeartbeatTimeout, LastHeartbeatAt: w.lastHeartbeatAt})
	}

	return out
}

// timeouts decides on the assignments whose acknowledgement window has passed with no report from
// the worker. A decision on an assignment the worker has in fact reported on, in an event not read
// yet, is a no-op at the writer.
func (s *scheduler) timeouts(now time.Time, given *givenUp) (lost []repov2.Assignment) {
	for _, t := range inOrder(s.assigned, func(t *task) bool { return t.overdue(now) }) {
		if s.shouldRequeue(t, now) {
			s.giveUp(t, repov2.RequeueUnacknowledged, now, given)
			continue
		}

		s.markPending(t, pendingLost)
		lost = append(lost, t.current())
	}

	return lost
}

// orphaned gives up on the assignments a worker acknowledged and then died with: nobody is left to
// report on them. Unacknowledged ones are given up on by timeouts.
func (s *scheduler) orphaned(now time.Time, given *givenUp) {
	dead := func(t *task) bool {
		_, up := s.workers[t.workerID]

		return t.state == taskAssigned && t.acked && t.pending == nil && !up
	}

	for _, t := range inOrder(s.assigned, dead) {
		s.giveUp(t, repov2.RequeueWorkerDown, now, given)
	}
}

// givenUp are the assignments a pass gave up on: requeued, or failed once out of reassignments.
type givenUp struct {
	requeues []repov2.Requeue
	fails    []repov2.Fail
}

// giveUp requeues the task off its worker, or fails it, not to be retried, when it has used up its
// reassignments (v1's internal retries).
func (s *scheduler) giveUp(t *task, reason repov2.RequeueReason, now time.Time, given *givenUp) {
	limit := s.maxReassignments

	if t.maxReassigns != nil {
		limit = min(limit, *t.maxReassigns)
	}

	if t.reassigns >= limit {
		s.markPending(t, pendingFail)
		given.fails = append(given.fails, repov2.Fail{Assignment: t.current(), Message: repository.ReachedMaxReassignmentsErrorMessage, Reason: "max_reassignments"})

		return
	}

	s.markPending(t, pendingRequeue)
	given.requeues = append(given.requeues, repov2.Requeue{TaskID: t.id, Attempt: t.attempt, Reason: reason})
}

// timedOut fails the assignments that ran past their execution deadline.
func (s *scheduler) timedOut(now time.Time) []repov2.Fail {
	var out []repov2.Fail

	overrun := func(t *task) bool {
		return (t.state == taskAssigned || t.state == taskEvicted) && t.pending == nil && !t.timeoutAt.IsZero() && !now.Before(t.timeoutAt)
	}

	for _, t := range inOrder(s.assigned, overrun) {
		s.markPending(t, pendingFail)
		out = append(out, repov2.Fail{Assignment: t.current(), Message: "Task exceeded timeout of " + t.execTimeout.String(), Reason: "timeout", Retryable: true})
	}

	return out
}

// shouldRequeue classifies an overdue assignment (design 5.3). It is requeued when its worker is
// down or silent, or when its delivery was in doubt already. Otherwise the delivery is only in
// doubt now: TASK_ASSIGNMENT_LOST is written and the assignment pushed once more.
func (s *scheduler) shouldRequeue(t *task, now time.Time) bool {
	w, up := s.workers[t.workerID]

	return !up || t.suspect || w.silent(now, s.heartbeatTimeout)
}

// assign gives queued tasks free slots. It also returns when a rate limit that turned a task away
// could have room again.
func (s *scheduler) assign(now time.Time, a admission) ([]repov2.Assignment, time.Time) {
	var out []repov2.Assignment
	var wakeAt time.Time

	workers := inOrder(s.workers, func(w *worker) bool { return s.reachable(w, now) })

	// no reachable worker has a free slot of any type: nothing can be assigned, and
	// walking the queued tasks would be O(backlog) for nothing
	free := 0

	for _, w := range workers {
		for slotType, n := range w.max {
			free += int(max(n-w.used[slotType], 0))
		}
	}

	// once an unconstrained task (no affinity) of an action found no worker with a
	// free slot of its type, every later unconstrained task of that action and type finds none
	// either in this pass
	exhausted := make(map[[2]string]bool)

	for t := range s.queued() {
		if free <= 0 {
			break
		}

		if !a.allows(t) || s.held(t) {
			continue
		}

		unconstrained := t.affinity.sticky == "" || t.affinity.sticky == sqlcv2.V2StickyStrategyNONE
		unconstrained = unconstrained && len(t.affinity.labels) == 0 && t.affinity.desiredWorker == nil
		key := [2]string{t.actionID, t.slotType}

		if unconstrained && exhausted[key] {
			continue
		}

		// a task with no free slot of its type stays queued; the ones behind it may use another
		w := pick(workers, t)

		if w == nil {
			if unconstrained {
				exhausted[key] = true
			}

			continue
		}

		free--

		if until, limited := s.rateLimited(t, now); limited {
			wakeAt = earliest(wakeAt, until)
			continue
		}

		out = append(out, s.reserve(t, w, now))
	}

	return out, wakeAt
}

// queued yields the queued tasks action by action in id order, each queue by priority then age. A
// yielded task may leave its queue.
func (s *scheduler) queued() iter.Seq[*task] {
	return func(yield func(*task) bool) {
		for _, actionID := range slices.Sorted(maps.Keys(s.queues)) {
			q, ok := s.queues[actionID]

			if !ok {
				continue
			}

			for e := q.Front(); e != nil; {
				next := e.Next()

				if !yield(e.Value.(*task)) {
					return
				}

				e = next
			}
		}
	}
}

// reserve decides to assign the task to the worker. Until its TASK_ASSIGNED is read back the task
// is out of its queue and holds the worker's slot, its groups' slots and its rate limit units.
func (s *scheduler) reserve(t *task, w *worker, now time.Time) repov2.Assignment {
	s.dequeue(t)
	s.hold(t, w.id)
	s.holdSlots(t)
	units := s.consume(t, now)
	s.markPending(t, pendingAssign)

	a := t.next(w)
	a.ConcurrencyHeld, a.RateLimits = t.heldSlots(), units

	return a
}

// unreserve gives back what reserve took, other than the queue and the groups, which whatever
// settles the task decides on.
func (s *scheduler) unreserve(t *task) {
	s.release(t)
	s.unconsume(t)
}

// pick is the worker the task ranks highest (affinity.rank) among those that take its action with
// a free slot of its type, then the one with the most free slots, the first in id order among
// equals. A worker the task ranks lower runs it only when no higher one has room, as in v1.
func pick(workers []*worker, t *task) *worker {
	var best *worker
	bestRank := 0

	for _, w := range workers {
		if !w.takes(t.actionID, t.slotType) {
			continue
		}

		rank, ok := t.affinity.rank(w)

		if !ok {
			continue
		}

		if best == nil || rank > bestRank || (rank == bestRank && w.free(t.slotType) > best.free(t.slotType)) {
			best, bestRank = w, rank
		}
	}

	return best
}

// route hands satisfied entries to the processes holding their tasks' durable streams. Their
// events are committed already; an entry whose task has no routable stream yet stays.
func (s *scheduler) route() map[uuid.UUID][]*repov2.DispatchMessage {
	deliveries := make(map[uuid.UUID][]*repov2.DispatchMessage)

	s.unrouted = slices.DeleteFunc(s.unrouted, func(d delivery) bool {
		// the waiting task is itself final: nobody is left to tell
		if _, ok := s.tasks[d.TaskID]; !ok {
			return true
		}

		processID, ok := s.durableProcessFor(d.TaskID)

		if !ok {
			return false
		}

		deliveries[processID] = append(deliveries[processID], s.satisfiedMessage(d))

		return true
	})

	return deliveries
}

func (s *scheduler) satisfiedMessage(d delivery) *repov2.DispatchMessage {
	waiter := d.Waiter

	return &repov2.DispatchMessage{
		// the waiter says whether the entry is a DAG step's, whose result its operator reads unwrapped
		Waiter:            &waiter,
		Kind:              repov2.DispatchMessageEntrySatisfied,
		TenantID:          s.tenantID,
		Namespace:         s.namespace,
		TenantNamespaceID: s.tenantNamespaceID,
		TaskID:            d.TaskID,
		NodeID:            d.NodeID,
		SatisfiedByTask:   d.byTask,
		SatisfiedStatus:   d.status,
		SatisfiedChunkID:  d.chunkID,
		SatisfiedEventID:  d.eventID,
		SatisfiedOrder:    d.order,
		SatisfiedDAG:      d.DAG,
	}
}

// inOrder returns the values of m that keep holds, in id order, so that no decision depends on the
// order of map iteration.
func inOrder[V any](m map[uuid.UUID]V, keep func(V) bool) []V {
	var ids []uuid.UUID

	for id, v := range m {
		if keep(v) {
			ids = append(ids, id)
		}
	}

	slices.SortFunc(ids, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })

	out := make([]V, len(ids))

	for i, id := range ids {
		out[i] = m[id]
	}

	return out
}

// earliest is the earlier of two instants, zero meaning none.
func earliest(a, b time.Time) time.Time {
	if a.IsZero() || (!b.IsZero() && b.Before(a)) {
		return b
	}

	return a
}
