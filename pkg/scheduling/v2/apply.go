package v2

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"

	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// handler applies one event row to the state (see handlers in scheduler.go).
type handler func(*scheduler, repov2.EventRow)

// decode reads the row's header. A header nobody can read decodes as empty: the row's kind still
// moves the state.
func decode[H any](row repov2.EventRow) H {
	var h H

	if len(row.Header) > 0 {
		_ = json.Unmarshal(row.Header, &h)
	}

	return h
}

func on[H any](f func(*scheduler, repov2.EventRow, H)) handler {
	return func(s *scheduler, row repov2.EventRow) {
		f(s, row, decode[H](row))
	}
}

// onTask applies f to a held task past its pointer, after settling whatever was pending for it:
// the log has moved the task on.
func onTask[H any](f func(*scheduler, *task, H)) handler {
	return func(s *scheduler, row repov2.EventRow) {
		t, ok := s.tasks[row.TopicID]

		if !ok || row.ID <= t.lastEventID {
			return
		}

		t.lastEventID = row.ID
		s.settle(t)
		f(s, t, decode[H](row))
	}
}

// onWorker applies f to an UP worker past its pointer.
func onWorker[H any](f func(*scheduler, *worker, H)) handler {
	return func(s *scheduler, row repov2.EventRow) {
		w, ok := s.workers[row.TopicID]

		if !ok || row.ID <= w.lastEventID {
			return
		}

		w.lastEventID = row.ID
		f(s, w, decode[H](row))
	}
}

// settle drops the task's pending decision, giving back what it held.
func (s *scheduler) settle(t *task) {
	switch t.pending {
	case pendingAssign:
		s.unreserve(t)
	case pendingCancel:
		s.uncancel(t)
	case pendingNone, pendingRequeue, pendingLost, pendingFail:
	}

	s.markPending(t, pendingNone)
}

// Tasks.

func (s *scheduler) taskCreated(row repov2.EventRow, h repov2.TaskCreatedHeader) {
	if _, held := s.tasks[row.TopicID]; held {
		return
	}

	// a creation read after the task's final event is older than it; a replay's is newer
	if finalID, final := s.tombstones[row.TopicID]; final {
		if row.ID < finalID {
			return
		}

		delete(s.tombstones, row.TopicID)
	}

	// created final: nothing to assign
	if h.Queue == "" {
		return
	}

	t := &task{
		id:             row.TopicID,
		versionID:      h.TaskVersionID,
		actionID:       h.ActionID,
		durable:        h.IsDurable,
		slots:          slotsOf(h.Slots, h.IsDurable),
		priority:       h.Priority,
		createdChunkID: row.ChunkID,
		createdEventID: row.ID,
		waiter:         h.Waiter,
		lastEventID:    row.ID,
		concurrency:    h.Concurrency,
		rateLimits:     h.RateLimits,
		attempt:        h.Attempt,
		invocation:     h.InvocationCount,
		execTimeout:    execTimeout(h.IsDAG, h.ExecutionTimeout),
		affinity:       affinityOf(h.IsDAG, h.Sticky, h.DesiredWorker, h.DesiredWorkerLabels),
		maxReassigns:   h.MaxReassignments,
	}

	s.defineRateLimits(row.ID, h.RateLimits)
	s.add(t)
	s.enqueue(t)
}

// finalStatuses is the status each final event kind gives a task.
var finalStatuses = map[repov2.EventKind]string{
	repov2.EventKindTaskCompleted: string(repov2.TaskFinalStatusCompleted),
	repov2.EventKindTaskFailed:    string(repov2.TaskFinalStatusFailed),
	repov2.EventKindTaskCancelled: string(repov2.TaskFinalStatusCancelled),
	repov2.EventKindTaskSkipped:   "SKIPPED",
}

func (s *scheduler) taskFinal(row repov2.EventRow, h repov2.ReportHeader) {
	if t, ok := s.tasks[row.TopicID]; ok {
		if row.ID <= t.lastEventID {
			return
		}

		s.forget(t)
	}

	s.dropWaits(row.TopicID)
	s.tombstones[row.TopicID] = max(s.tombstones[row.TopicID], row.ID)

	// the finalizing process could not tell the waiter's worker itself; the task itself need not
	// be held (a child finalized between a checkpoint and the snapshot is not), the waiter must
	if sw := h.SatisfiedWaiter; sw != nil && sw.DeliveredBy == nil {
		if _, waiting := s.tasks[sw.TaskID]; waiting {
			s.deliver(sw.Waiter, row, finalStatuses[row.Kind], sw.Order)
		}
	}
}

// taskAssigned takes the slot from the event, never from the decision. The ack deadline runs from
// the assignment's own instant, so it does not depend on when the event is read.
func (s *scheduler) taskAssigned(t *task, h repov2.TaskAssignedHeader) {
	// an assignment that skipped attempt numbers counted each skipped one as a reassignment
	t.reassigns += max(h.Attempt-t.attempt, 0)

	s.dequeue(t)
	s.setState(t, taskAssigned)
	t.workerID, t.processID = h.WorkerID, h.ProcessID
	t.attempt, t.invocation = h.Attempt, h.InvocationCount
	t.acked, t.suspect = false, false
	t.ackBy = h.At.Add(s.ackTimeout)
	t.timeoutAt = time.Time{}

	if h.TimeoutAt != nil {
		t.timeoutAt = *h.TimeoutAt
	}

	s.hold(t, t.workerID)
	s.holdSlots(t)
	s.countAdmitted(h.RateLimits)
}

func (s *scheduler) taskStarted(t *task, _ repov2.ReportHeader) {
	t.acked = true
	t.ackBy = time.Time{}
}

func (s *scheduler) taskRequeued(t *task, h repov2.TaskRequeuedHeader) {
	if h.Reason != repov2.RequeueRetry && h.Reason != repov2.RequeueEvicted {
		t.reassigns++
	}

	s.unassign(t)
	t.attempt = h.AbandonedAttempt + 1
	t.timeoutAt, t.retryAt = time.Time{}, time.Time{}

	if h.RetryAt != nil {
		t.retryAt = *h.RetryAt
	}

	s.requeue(t)
}

func (s *scheduler) assignmentLost(t *task, h repov2.AssignmentLostHeader) {
	t.suspect = true
	t.ackBy = h.At.Add(s.ackTimeout)
}

// timeoutRefreshed moves the current assignment's deadline by the increment, as the views do.
func (s *scheduler) timeoutRefreshed(t *task, h repov2.TimeoutRefreshedHeader) {
	if t.state == taskAssigned && t.attempt == h.Attempt && !t.timeoutAt.IsZero() {
		t.timeoutAt = t.timeoutAt.Add(h.Increment)
	}
}

// Workers.

func (s *scheduler) workerUp(row repov2.EventRow, h repov2.WorkerHeader) {
	if w, ok := s.workers[row.TopicID]; ok && row.ID <= w.lastEventID {
		return
	}

	// a WORKER_UP older than the worker's WORKER_DOWN was read late
	if row.ID <= s.gone[row.TopicID] {
		return
	}

	delete(s.gone, row.TopicID)

	var processID uuid.UUID

	if h.ProcessID != nil {
		processID = *h.ProcessID
	}

	// the header names the worker's public id (v2_worker.id); the topic is the event's
	id := row.TopicID

	if h.WorkerID != nil {
		id = *h.WorkerID
	}

	w := s.up(row.TopicID, id, processID, h.DurableProcessID, h.Actions, h.Slots)
	w.setLabels(h.Labels)
	w.lastEventID = row.ID
	w.downing = false
	w.stale = false
	w.heard(row.InsertedAt)
}

// workerHeartbeat does not move the pointer, so a WORKER_UP read after it still applies. Its
// instant is the database's, so the gRPC hosts' clocks do not bend the timeout. Only a heartbeat
// newer than the worker's row pointer is evidence that a worker loaded UP on a dead process is
// alive after all (the heartbeat projection moves the pointer, so one at or below it was in the
// snapshot already).
func (s *scheduler) workerHeartbeat(row repov2.EventRow, _ repov2.WorkerHeader) {
	if w, ok := s.workers[row.TopicID]; ok {
		if row.ID > w.lastEventID {
			w.stale = false
		}

		w.heard(row.InsertedAt)
	}
}

func (s *scheduler) workerDown(w *worker, h repov2.WorkerHeader) {
	if h.ProcessID == nil {
		return
	}

	// what was sent through the dead stream and not acknowledged may be lost, even if the worker
	// has listened elsewhere since; what it acknowledged is reassigned once it is gone
	for _, t := range s.tasks {
		if t.state == taskAssigned && t.workerID == w.id && t.processID == *h.ProcessID && !t.acked {
			t.suspect = true
		}
	}

	// a newer listener on another process has replaced this one: the worker stays
	if w.processID == *h.ProcessID {
		s.remove(w)
	}
}

func (s *scheduler) workerSlotsPut(w *worker, h repov2.WorkerHeader) {
	w.setSlots(h.Slots)
}

func (s *scheduler) workerLabelsPut(w *worker, h repov2.WorkerHeader) {
	w.setLabels(h.Labels)
}

func (s *scheduler) workerActionsPut(w *worker, h repov2.WorkerHeader) {
	w.setActions(h.Actions)
}

// Rate limits and pauses.

// rateLimitPut defines the key's limit; a task's newer definition wins.
func (s *scheduler) rateLimitPut(row repov2.EventRow, h repov2.RateLimitHeader) {
	s.rateLimit(h.Key).define(row.ID, h.Limit, h.Window)
}

// rateLimitPaused keeps the latest pause, so the events apply in any order.
func (s *scheduler) rateLimitPaused(_ repov2.EventRow, h repov2.RateLimitHeader) {
	if h.PausedUntil != nil {
		rl := s.rateLimit(h.Key)
		rl.pausedUntil = latest(rl.pausedUntil, *h.PausedUntil)
	}
}

func (s *scheduler) taskVersionPaused(row repov2.EventRow, h repov2.TaskVersionPausedHeader) {
	for _, id := range h.VersionIDs {
		s.setPause(id, versionPause{eventID: row.ID, paused: h.Paused, at: h.At, ttl: h.QueueTTL})
	}
}

// Durable tasks.

// taskEvicted gives up the evicted invocation's slot: the task waits on no worker until its log
// moves on. Its execution deadline still runs.
func (s *scheduler) taskEvicted(t *task, h repov2.TaskEvictedHeader) {
	s.unassign(t)
	s.setState(t, taskEvicted)

	if h.Restore {
		s.restores[t.id] = struct{}{}
	}
}

func (s *scheduler) entryCreated(row repov2.EventRow, h repov2.DurableEntryHeader) {
	// a wait is held only while its task is there to have it satisfied
	if _, held := s.tasks[row.TopicID]; h.Kind != repov2.DurableEntryKindWait || !held {
		return
	}

	s.holdWait(newWait(waitKey{task: row.TopicID, node: h.NodeID}, row.ID, h.Conditions))
}

// entrySatisfied reads back a satisfied entry: an evicted task replays up to it, and its worker is
// told.
func (s *scheduler) entrySatisfied(row repov2.EventRow, h repov2.DurableEntryHeader) {
	if t, ok := s.tasks[row.TopicID]; ok && t.state == taskEvicted {
		s.restores[t.id] = struct{}{}
	}

	if h.Kind != repov2.DurableEntryKindWait {
		return
	}

	k := waitKey{task: row.TopicID, node: h.NodeID}

	s.dropWait(k)
	s.waitTombstones[k] = max(s.waitTombstones[k], row.ID)
	s.deliver(repov2.Waiter{TaskID: row.TopicID, NodeID: h.NodeID}, row, h.Status, h.Order)
}

// deliver queues a satisfied entry for its waiting task's worker; route sends it once the task
// has a durable stream.
func (s *scheduler) deliver(waiter repov2.Waiter, row repov2.EventRow, status string, order int64) {
	s.unrouted = append(s.unrouted, delivery{Waiter: waiter, byTask: row.TopicID, status: status, chunkID: row.ChunkID, eventID: row.ID, order: order})
}
