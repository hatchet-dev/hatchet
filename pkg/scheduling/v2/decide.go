package v2

import (
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// The steps of a pass, in the order scheduler.pass runs them. Each marks what it decides pending,
// so no later step, and no later pass, decides on the same task again before it is read back.

// wakeBy notes an instant a later pass could decide what this one could not.
func (d *decisions) wakeBy(at time.Time) {
	d.wakeAt = earliest(d.wakeAt, at)
}

// downSilentWorkers downs the UP workers with no heartbeat within the timeout. A dead gRPC process
// takes its workers' heartbeats with it, so this is also how one is found; a worker loaded UP on a
// process already dead (stale) is silent from the start and named as such.
func (s *scheduler) downSilentWorkers(now time.Time, d *decisions) {
	silent := func(w *worker) bool {
		return w.processID != uuid.Nil && !w.downing && w.silent(now, s.heartbeatTimeout)
	}

	for _, w := range inOrder(s.workers, silent) {
		w.downing = true
		reason := repov2.WorkerDownHeartbeatTimeout

		if w.stale {
			reason = repov2.WorkerDownProcessDead
		}

		d.Verdicts = append(d.Verdicts, repov2.WorkerDown{WorkerID: w.id, ProcessID: w.processID, Reason: reason, LastHeartbeatAt: w.lastHeartbeatAt})
	}
}

// giveUpOverdue decides on the assignments past their acknowledgement window. One whose worker is
// gone or silent, or whose delivery was in doubt already, is given up on; otherwise its delivery
// is in doubt from now on, and TASK_ASSIGNMENT_LOST pushes it once more. One the worker did
// report on, in an event not read yet, is a no-op at the writer.
func (s *scheduler) giveUpOverdue(now time.Time, d *decisions) {
	for _, t := range inOrder(s.assigned, func(t *task) bool { return t.overdue(now) }) {
		w, up := s.byID[t.workerID]

		if !up || t.suspect || w.silent(now, s.heartbeatTimeout) {
			s.giveUp(t, repov2.RequeueUnacknowledged, d)
			continue
		}

		s.markPending(t, pendingLost)
		d.Lost = append(d.Lost, t.current())
	}
}

// giveUpOrphaned gives up on the acknowledged assignments of workers that are gone: nobody is left
// to report on them.
func (s *scheduler) giveUpOrphaned(d *decisions) {
	orphaned := func(t *task) bool {
		_, up := s.byID[t.workerID]

		return t.state == taskAssigned && t.acked && t.pending == pendingNone && !up
	}

	for _, t := range inOrder(s.assigned, orphaned) {
		s.giveUp(t, repov2.RequeueWorkerDown, d)
	}
}

// giveUp requeues the task off its worker, or fails it for good once it has used up its
// reassignments (v1's internal retries).
func (s *scheduler) giveUp(t *task, reason repov2.RequeueReason, d *decisions) {
	if t.reassigns >= s.reassignLimit(t) {
		s.markPending(t, pendingFail)
		d.Fails = append(d.Fails, repov2.Fail{Assignment: t.current(), Message: repository.ReachedMaxReassignmentsErrorMessage, Reason: "max_reassignments"})

		return
	}

	s.markPending(t, pendingRequeue)
	d.Requeues = append(d.Requeues, repov2.Requeue{TaskID: t.id, Attempt: t.attempt, Reason: reason})
}

// failTimedOut fails the assignments past their execution deadline, evicted ones included.
func (s *scheduler) failTimedOut(now time.Time, d *decisions) {
	overrun := func(t *task) bool {
		return (t.state == taskAssigned || t.state == taskEvicted) && t.pending == pendingNone && !t.timeoutAt.IsZero() && !now.Before(t.timeoutAt)
	}

	for _, t := range inOrder(s.assigned, overrun) {
		s.markPending(t, pendingFail)
		d.Fails = append(d.Fails, repov2.Fail{Assignment: t.current(), Message: "Task exceeded timeout of " + t.execTimeout.String(), Reason: "timeout", Retryable: true})
	}
}

// restoreEvicted requeues the evicted tasks whose log has moved on: their next invocation replays
// it.
func (s *scheduler) restoreEvicted(d *decisions) {
	for id := range s.restores {
		t, ok := s.tasks[id]

		if !ok || t.state != taskEvicted {
			delete(s.restores, id)
			continue
		}

		// kept until its TASK_REQUEUED is read, so a restore that was not written is decided again
		if t.pending != pendingNone {
			continue
		}

		s.markPending(t, pendingRequeue)
		d.Requeues = append(d.Requeues, repov2.Requeue{TaskID: id, Attempt: t.attempt, Reason: repov2.RequeueEvicted})
	}
}

// queueRetries queues the retried tasks whose backoff is over.
func (s *scheduler) queueRetries(now time.Time, d *decisions) {
	for _, t := range inOrder(s.backoff, func(*task) bool { return true }) {
		if now.Before(t.retryAt) {
			d.wakeBy(t.retryAt)
			continue
		}

		delete(s.backoff, t.id)
		t.retryAt = time.Time{}
		s.enqueue(t)
	}
}

// assign gives the queued tasks the concurrency strategies admitted the slots each requests.
func (s *scheduler) assign(now time.Time, a admission, d *decisions) {
	workers := inOrder(s.workers, func(w *worker) bool { return s.reachable(w, now) })
	p := newPicker(workers)
	// free is the units free over every slot type; a task takes its own units off it
	free := freeSlots(workers)

	for _, actionID := range slices.Sorted(maps.Keys(s.queues)) {
		for t := range s.candidates(a, actionID) {
			// every slot is taken: the rest of the backlog waits for the next pass
			if free <= 0 {
				return
			}

			if !a.allows(t) || s.paused(t) {
				continue
			}

			w := p.pick(t)

			// a task whose slots no worker has free stays queued; the ones behind it may fit
			// elsewhere, unless no worker of the action has a free slot of a type the queue needs
			if w == nil {
				if !p.open(actionID, s.slotTypes[actionID]) {
					break
				}

				continue
			}

			if until, limited := s.rateLimited(t, now); limited {
				d.wakeBy(until)
				continue
			}

			free -= units(t.slots)
			p.taken++
			d.Assignments = append(d.Assignments, s.reserve(t, w, now))
		}
	}
}

// freeSlots is the units free over every slot type of the workers.
func freeSlots(workers []*worker) int64 {
	var n int64

	for _, w := range workers {
		for slotType := range w.max {
			n += int64(max(w.free(slotType), 0))
		}
	}

	return n
}

// units is the units a task's slot demand sums to over its types.
func units(slots map[string]int32) int64 {
	var n int64

	for _, u := range slots {
		n += int64(u)
	}

	return n
}

// pick is the worker the task ranks highest among those that take it (the units it requests free
// of every slot type), then the one with the most free units over those types, then the first by
// id. A worker ranked lower runs the task only when no higher one has room, as in v1.
func pick(workers []*worker, t *task) *worker {
	var best *worker
	bestRank := 0

	for _, w := range workers {
		if !w.takes(t.actionID, t.slots) {
			continue
		}

		rank, ok := t.affinity.rank(w)

		if !ok {
			continue
		}

		if best == nil || rank > bestRank || (rank == bestRank && w.room(t.slots) > best.room(t.slots)) {
			best, bestRank = w, rank
		}
	}

	return best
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

// unreserve gives back the worker's slot and the units; whatever settles the task decides on its
// queue and groups.
func (s *scheduler) unreserve(t *task) {
	s.release(t)
	s.unconsume(t)
}

// route hands the satisfied entries to the processes holding their tasks' durable streams. Their
// events are committed already, so they go out whether or not the pass writes anything.
func (s *scheduler) route() map[uuid.UUID][]*repov2.DispatchMessage {
	deliveries := make(map[uuid.UUID][]*repov2.DispatchMessage)

	s.unrouted = slices.DeleteFunc(s.unrouted, func(d delivery) bool {
		// the waiting task is final itself: nobody is left to tell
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
