package v2

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// handler applies one event row to the state.
type handler func(*scheduler, repov2.EventRow)

// handlers is the state machine: what each kind of event does to the state. A kind missing here
// (WORKER_REGISTERED, WORKER_DELETED) is nothing to the scheduler yet.
var handlers = map[repov2.EventKind]handler{
	repov2.EventKindTaskCreated:   on((*scheduler).taskCreated),
	repov2.EventKindTaskCompleted: on((*scheduler).taskFinal),
	repov2.EventKindTaskFailed:    on((*scheduler).taskFinal),
	repov2.EventKindTaskCancelled: on((*scheduler).taskFinal),
	repov2.EventKindTaskSkipped:   on((*scheduler).taskFinal),

	repov2.EventKindTaskAssigned:       onTask((*scheduler).taskAssigned),
	repov2.EventKindTaskStarted:        onTask((*scheduler).taskStarted),
	repov2.EventKindTaskRequeued:       onTask((*scheduler).taskRequeued),
	repov2.EventKindTaskAssignmentLost: onTask((*scheduler).assignmentLost),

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

	repov2.EventKindUserEventReceived: on((*scheduler).userEvent),

	repov2.EventKindRateLimitPut:    on((*scheduler).rateLimitPut),
	repov2.EventKindRateLimitPaused: on((*scheduler).rateLimitPaused),

	repov2.EventKindTaskVersionPaused: on((*scheduler).taskVersionPaused),
}

// finalStatuses is the status each final event kind gives a task.
var finalStatuses = map[repov2.EventKind]string{
	repov2.EventKindTaskCompleted: string(repov2.TaskFinalStatusCompleted),
	repov2.EventKindTaskFailed:    string(repov2.TaskFinalStatusFailed),
	repov2.EventKindTaskCancelled: string(repov2.TaskFinalStatusCancelled),
	repov2.EventKindTaskSkipped:   "SKIPPED",
}

// apply is the one entry point of the log into the state: one event row of the namespace, from a
// wake-up or from the tail, in any order and any number of times. It reads nothing but the row: the
// scheduler's own decisions come back through here like every other event, and their deadlines
// are armed from the `at` the event carries.
func (s *scheduler) apply(row repov2.EventRow) {
	if h, ok := handlers[row.Kind]; ok {
		h(s, row)
	}
}

// decode reads the row's header as its kind's type. A header nobody can read decodes as empty: the
// row's kind still moves the state.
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

// onTask is the pointer rule for the lifecycle events of a task held in memory: one at or below the
// task's pointer is a no-op. Past it, whatever the scheduler had pending for the task is settled
// by what the log says.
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

// onWorker is the pointer rule for the events of an UP worker. A worker that is not UP: a no-op.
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

// settle drops what the scheduler had pending for the task, which an event of the task has
// overtaken.
func (s *scheduler) settle(t *task) {
	if t.pending == nil {
		return
	}

	switch t.pending.kind {
	case pendingAssign:
		s.unreserve(t)
	case pendingCancel:
		s.uncancel(t)
	case pendingRequeue, pendingLost, pendingDown, pendingFail:
		// these decisions hold nothing until their event is applied
	case pendingSatisfy:
		// a wait's, never a task's
	}

	t.pending = nil
	delete(s.pendingTasks, t.id)
}

func (s *scheduler) taskCreated(row repov2.EventRow, h repov2.TaskCreatedHeader) {
	if _, held := s.tasks[row.TopicID]; held {
		return
	}

	// a creation read late is older than the final event; a replay's comes after it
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

func (s *scheduler) taskFinal(row repov2.EventRow, h repov2.ReportHeader) {
	if t, ok := s.tasks[row.TopicID]; ok {
		if row.ID <= t.lastEventID {
			return
		}

		s.forget(t)
	}

	s.dropWaits(row.TopicID)
	s.tombstones[row.TopicID] = max(s.tombstones[row.TopicID], row.ID)
	s.deliverLater(row, h.SatisfiedWaiter)
}

// deliverLater tells the waiter's worker of a task's final event when the finalizing process could
// not do it itself: whether or not the task was known (a child finalized between the predecessor's
// checkpoint and the snapshot is not), as long as the waiter still is.
func (s *scheduler) deliverLater(row repov2.EventRow, sw *repov2.SatisfiedWaiter) {
	if sw == nil || sw.DeliveredBy != nil {
		return
	}

	if _, waiting := s.tasks[sw.TaskID]; waiting {
		s.unrouted = append(s.unrouted, delivery{Waiter: sw.Waiter, byTask: row.TopicID, status: finalStatuses[row.Kind], chunkID: row.ChunkID, eventID: row.ID, order: sw.Order})
	}
}

// taskAssigned takes the slot from the event, never from the decision (design 3.3). The deadline
// runs from the assignment's own instant, so it is the same whenever the event is read; goLive
// re-arms it for an event read during catch-up.
func (s *scheduler) taskAssigned(t *task, h repov2.TaskAssignedHeader) {
	// an assignment that skipped attempt numbers counted each skipped one as an internal retry
	t.reassigns += max(h.Attempt-t.attempt, 0)

	s.dequeue(t)
	t.state = taskAssigned
	s.assigned[t.id] = t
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

	s.release(t)
	s.dequeue(t)
	t.attempt = h.AbandonedAttempt + 1
	t.workerID, t.processID = uuid.Nil, uuid.Nil
	t.acked, t.suspect = false, false
	t.ackBy, t.timeoutAt = time.Time{}, time.Time{}
	t.retryAt = time.Time{}

	if h.RetryAt != nil {
		t.retryAt = *h.RetryAt
	}

	s.requeue(t)
}

// timeoutRefreshed moves the current assignment's deadline as the row's projection does: by the
// increment, from the deadline it had.
func (s *scheduler) timeoutRefreshed(t *task, h repov2.TimeoutRefreshedHeader) {
	if t.state == taskAssigned && t.attempt == h.Attempt && !t.timeoutAt.IsZero() {
		t.timeoutAt = t.timeoutAt.Add(h.Increment)
	}
}

// affinityOf is the affinity a task's own assignment is ranked by. A DAG run's sticky strategy,
// desired worker and labels steer its steps (the run itself goes to the namespace's DAG operator,
// which no label of a user's worker names), so the run has none.
func affinityOf(isDAG bool, sticky sqlcv2.V2StickyStrategy, desiredWorker *uuid.UUID, labels json.RawMessage) affinity {
	if isDAG {
		return newAffinity(sqlcv2.V2StickyStrategyNONE, nil, nil)
	}

	return newAffinity(sticky, desiredWorker, labels)
}

// execTimeout is the deadline a task's assignments run under. A durable task's counts its waits,
// evicted or not, as in v1. A DAG run's operator holds it for as long as its steps run, which the
// DAG's execution timeout, the default one steps inherit, does not limit, so it has none.
func execTimeout(isDAG bool, d time.Duration) time.Duration {
	if isDAG {
		return 0
	}

	return d
}

func (s *scheduler) assignmentLost(t *task, h repov2.AssignmentLostHeader) {
	t.suspect = true
	t.ackBy = h.At.Add(s.ackTimeout)
}

func (s *scheduler) workerUp(row repov2.EventRow, h repov2.WorkerHeader) {
	if w, ok := s.workers[row.TopicID]; ok && row.ID <= w.lastEventID {
		return
	}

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
	w.downing = nil
	w.stale = false
	w.heard(row.InsertedAt)
}

// workerHeartbeat does not move the pointer: a WORKER_UP the wake-ups delivered after it (or not
// at all) still applies when the tail returns it. A worker that is not UP: a no-op (design 2.2.1).
// The instant is the row's inserted_at, the database's clock, so the gRPC hosts' clocks do not
// bend the timeout.
// workerHeartbeat records the heartbeat. Only a heartbeat newer than the worker's row pointer
// is evidence that a worker loaded UP on a dead process is alive after all (the heartbeat
// projection moves the pointer, so one at or below it was in the snapshot already).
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

	s.suspectSentThrough(w.id, *h.ProcessID)

	// a newer listener on another process already replaced this one
	if w.processID == *h.ProcessID {
		s.remove(w)
	}
}

// suspectSentThrough doubts the delivery of what the worker was sent through the process and has
// not acknowledged: it may have been lost with the stream, even if a newer listener on another
// process has replaced it since. What it has acknowledged is reassigned by the pass once the
// worker is gone (orphaned).
func (s *scheduler) suspectSentThrough(workerID, processID uuid.UUID) {
	for _, t := range s.tasks {
		if t.state == taskAssigned && t.workerID == workerID && t.processID == processID && !t.acked {
			t.suspect = true
		}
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

// rateLimitPut defines the key's limit; a task's definition newer than it wins.
func (s *scheduler) rateLimitPut(row repov2.EventRow, h repov2.RateLimitHeader) {
	s.rateLimit(h.Key).define(row.ID, h.Limit, h.Window)
}

// rateLimitPaused: the latest pause wins, and an earlier one never shortens it, in any order.
func (s *scheduler) rateLimitPaused(_ repov2.EventRow, h repov2.RateLimitHeader) {
	if rl := s.rateLimit(h.Key); h.PausedUntil != nil && h.PausedUntil.After(rl.pausedUntil) {
		rl.pausedUntil = *h.PausedUntil
	}
}
