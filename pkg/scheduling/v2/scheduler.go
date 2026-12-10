package v2

import (
	"container/list"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

type taskState int

const (
	taskQueued taskState = iota
	taskAssigned
)

type task struct {
	id       uuid.UUID
	actionID string
	slotType string
	priority int32
	state    taskState
	workerID uuid.UUID
	// the gRPC process the current assignment was sent through: the one that held the worker's
	// stream when the decision was made, whichever process the worker listens on now
	processID uuid.UUID
	// the task's TASK_CREATED event, which holds its input
	createdChunkID int64
	createdEventID int64
	// the durable log entry waiting on the task, handed to whoever finalizes it
	waiter *repov2.Waiter
	// which assignment of the task the current one is (retries of any kind so far)
	attempt int32
	// bump: the task was found QUEUED in a snapshot. An assignment of it may have committed
	// asynchronously and been lost after its worker received it, so the next assignment skips one
	// attempt number: whatever that worker still reports is refused.
	bump bool
	// a durable task's current invocation
	invocation int32
	// acked: a worker has reported on the current assignment
	acked bool
	// while assigned and not acked: when the assignment is given up on unless a worker has
	// reported by then. Zero until the loop is live.
	ackBy time.Time
	// suspect: the delivery of the current assignment may have been lost (the worker's stream
	// dropped, the assignment was found unacknowledged on takeover, or TASK_ASSIGNMENT_LOST was
	// written for it)
	suspect bool
	// position in its action queue while queued
	elem *list.Element
	// the pointer: the last event of the task's topic applied to this entry
	lastEventID int64
}

type worker struct {
	id uuid.UUID
	// processID is the process holding the action stream, Nil while only the durable stream is up
	processID        uuid.UUID
	durableProcessID *uuid.UUID
	actions          map[string]struct{}
	max              map[string]int32
	used             map[string]int32
	lastEventID      int64
	// lastHeartbeatAt is the latest `at` of the worker's UP and HEARTBEAT events while it is UP,
	// seeded with the instant the loop went live (design 2.2.1)
	lastHeartbeatAt time.Time
}

func (w *worker) free(slotType string) int32 {
	return w.max[slotType] - w.used[slotType]
}

// delivery is a satisfied durable log entry (its event is written) whose worker has not been told,
// because the process that satisfied it does not hold the waiting task's durable stream.
type delivery struct {
	repov2.Waiter
	byTask  uuid.UUID
	status  string
	chunkID int64
	eventID int64
}

// eventHeader is the union of the header fields the state machine reads (event-sourced scheduler
// design 2.1, 2.2); each kind fills its own.
type eventHeader struct {
	// TASK_CREATED
	ActionID string         `json:"action_id"`
	Priority int32          `json:"priority"`
	SlotType string         `json:"slot_type"`
	Waiter   *repov2.Waiter `json:"waiter"`

	// TASK_ASSIGNED, TASK_ASSIGNMENT_LOST, TASK_REQUEUED
	WorkerID         uuid.UUID `json:"worker_id"`
	Attempt          int32     `json:"attempt"`
	AbandonedAttempt int32     `json:"abandoned_attempt"`
	InvocationCount  int32     `json:"invocation_count"`

	// the final events
	SatisfiedWaiter *satisfiedWaiter `json:"satisfied_waiter"`

	// WORKER_*; process_id is also TASK_ASSIGNED's
	At               time.Time        `json:"at"`
	ProcessID        *uuid.UUID       `json:"process_id"`
	DurableProcessID *uuid.UUID       `json:"durable_process_id"`
	Actions          []string         `json:"actions"`
	Slots            map[string]int32 `json:"slots"`
}

type satisfiedWaiter struct {
	repov2.Waiter
	DeliveredBy *uuid.UUID `json:"delivered_by"`
}

// finalStatuses is the status each final event kind gives a task.
var finalStatuses = map[repov2.EventKind]string{
	repov2.EventKindTaskCompleted: string(repov2.TaskFinalStatusCompleted),
	repov2.EventKindTaskFailed:    string(repov2.TaskFinalStatusFailed),
	repov2.EventKindTaskCancelled: string(repov2.TaskFinalStatusCancelled),
	repov2.EventKindTaskSkipped:   "SKIPPED",
}

// scheduler is the in-memory state of one namespace. It is confined to the namespace's goroutine
// and has no locks. From the prototype's pkg/scheduling/v2/scheduler.go, with apply switching on
// the event kind instead of a message kind.
type scheduler struct {
	tenantID  uuid.UUID
	namespace string
	// tenantNamespaceID is the namespace's surrogate (v2_tenant_namespace.id), on every message pushed
	tenantNamespaceID int64

	tasks   map[uuid.UUID]*task
	queues  map[string]*list.List // action id -> queued tasks, by priority then age
	workers map[uuid.UUID]*worker
	// gone is the pointer of a worker that was downed: the WORKER_DOWN event that removed it. A
	// WORKER_UP at or below it, delivered later (a wake-up the re-read fills in), is stale and does
	// not bring the worker back; a newer WORKER_UP clears the entry.
	gone map[uuid.UUID]int64
	// satisfied entries waiting for their task to have a routable durable stream
	unrouted []delivery

	// ackTimeout is how long an assignment may go without any report from its worker;
	// heartbeatTimeout how long a worker may go without a heartbeat
	ackTimeout       time.Duration
	heartbeatTimeout time.Duration
}

func newScheduler(tenantID uuid.UUID, namespace string, tenantNamespaceID int64, ackTimeout, heartbeatTimeout time.Duration) *scheduler {
	return &scheduler{
		tenantID:          tenantID,
		namespace:         namespace,
		tenantNamespaceID: tenantNamespaceID,
		ackTimeout:        ackTimeout,
		heartbeatTimeout:  heartbeatTimeout,
		tasks:             make(map[uuid.UUID]*task),
		queues:            make(map[string]*list.List),
		workers:           make(map[uuid.UUID]*worker),
		gone:              make(map[uuid.UUID]int64),
	}
}

// load builds the state from the snapshot's views; the pointers come with the rows.
func (s *scheduler) load(snap *repov2.NamespaceSnapshot) {
	for _, w := range snap.Workers {
		s.workerUp(w.ID, w.ProcessID, w.DurableProcessID, w.Actions, w.Slots)
		s.workers[w.ID].lastEventID = w.LastEventID
	}

	for _, row := range snap.Runs {
		t := &task{
			id:             row.ID,
			actionID:       row.ActionID.String,
			slotType:       repov2.SlotTypeDefault,
			priority:       row.Priority,
			createdChunkID: row.CreatedChunkID,
			createdEventID: row.CreatedEventID,
			attempt:        row.Attempt,
			invocation:     row.InvocationCount.Int32,
			lastEventID:    row.LastEventID,
		}

		if row.IsDurable {
			t.slotType = repov2.SlotTypeDurable
		}

		s.tasks[t.id] = t

		if row.Status == sqlcv2.V2RunStatusASSIGNED || row.Status == sqlcv2.V2RunStatusRUNNING {
			t.state = taskAssigned
			t.acked = row.Status == sqlcv2.V2RunStatusRUNNING

			if row.WorkerID != nil {
				t.workerID = *row.WorkerID

				if w, ok := s.workers[t.workerID]; ok {
					w.used[t.slotType]++
					t.processID = w.processID
				}
			}
		} else {
			t.bump = true
			s.enqueue(t)
		}
	}

	for _, row := range snap.Waits {
		if row.WaitForTaskID == nil || !row.DurableNodeID.Valid {
			continue
		}

		if t, ok := s.tasks[*row.WaitForTaskID]; ok {
			t.waiter = &repov2.Waiter{TaskID: row.TaskID, NodeID: row.DurableNodeID.Int64}
		}
	}
}

// goLive arms what the live clock drives (design 3.2, 4.4 step 7): every UP worker's heartbeat
// clock starts now, and every unacknowledged assignment gets a full window from now, suspect, since
// its delivery may have been lost with whatever made this load necessary.
func (s *scheduler) goLive(now time.Time) {
	for _, w := range s.workers {
		w.lastHeartbeatAt = now
	}

	for _, t := range s.tasks {
		if t.state == taskAssigned && !t.acked {
			t.ackBy = now.Add(s.ackTimeout)
			t.suspect = true
		}
	}
}

func (s *scheduler) enqueue(t *task) {
	q, ok := s.queues[t.actionID]

	if !ok {
		q = list.New()
		s.queues[t.actionID] = q
	}

	t.state = taskQueued

	// higher priority first, oldest first within a priority; tasks almost always share one
	// priority, so this is an append
	at := q.Back()

	for at != nil && at.Value.(*task).priority < t.priority {
		at = at.Prev()
	}

	if at == nil {
		t.elem = q.PushFront(t)
	} else {
		t.elem = q.InsertAfter(t, at)
	}
}

func (s *scheduler) dequeue(t *task) {
	if t.elem == nil {
		return
	}

	q := s.queues[t.actionID]
	q.Remove(t.elem)
	t.elem = nil

	if q.Len() == 0 {
		delete(s.queues, t.actionID)
	}
}

// apply is the one entry point of the state machine: one event row of the namespace, from a
// wake-up or from the tail, under the pointer rule (an event at or below the resource's pointer is
// a no-op). skipCreated names the tasks whose TASK_CREATED must not open an entry: finalized before
// the snapshot the state was loaded from. now arms the deadlines of the scheduler's own replayed
// decisions.
func (s *scheduler) apply(row repov2.EventRow, now time.Time, skipCreated map[uuid.UUID]struct{}) {
	var h eventHeader

	if len(row.Header) > 0 {
		// a header nobody can read applies as empty: the row's kind still moves the state
		_ = json.Unmarshal(row.Header, &h)
	}

	switch row.Kind {
	case repov2.EventKindTaskCreated:
		if _, ok := s.tasks[row.TopicID]; ok {
			return
		}

		if _, skip := skipCreated[row.TopicID]; skip {
			return
		}

		t := &task{
			id:             row.TopicID,
			actionID:       h.ActionID,
			slotType:       h.SlotType,
			priority:       h.Priority,
			createdChunkID: row.ChunkID,
			createdEventID: row.ID,
			waiter:         h.Waiter,
			lastEventID:    row.ID,
		}

		if t.slotType == "" {
			t.slotType = repov2.SlotTypeDefault
		}

		s.tasks[t.id] = t
		s.enqueue(t)
	case repov2.EventKindTaskCompleted, repov2.EventKindTaskFailed, repov2.EventKindTaskCancelled, repov2.EventKindTaskSkipped:
		t, ok := s.tasks[row.TopicID]

		if ok && row.ID <= t.lastEventID {
			return
		}

		if ok {
			// the final event frees the slot and the entry
			s.release(t)
			s.dequeue(t)
			delete(s.tasks, t.id)
		}

		// What is left is telling the waiter's worker, when the finalizing process could not do
		// it itself: routed whether or not the task was known (a child finalized between the
		// predecessor's checkpoint and the snapshot is not), as long as the waiter still is.
		if h.SatisfiedWaiter != nil && h.SatisfiedWaiter.DeliveredBy == nil {
			if _, waiting := s.tasks[h.SatisfiedWaiter.TaskID]; waiting {
				s.unrouted = append(s.unrouted, delivery{
					Waiter:  h.SatisfiedWaiter.Waiter,
					byTask:  row.TopicID,
					status:  finalStatuses[row.Kind],
					chunkID: row.ChunkID,
					eventID: row.ID,
				})
			}
		}
	case repov2.EventKindTaskAssigned, repov2.EventKindTaskStarted, repov2.EventKindTaskRequeued, repov2.EventKindTaskAssignmentLost:
		t, ok := s.tasks[row.TopicID]

		if !ok || row.ID <= t.lastEventID {
			return
		}

		t.lastEventID = row.ID
		s.applyTask(t, row, &h, now)
	case repov2.EventKindWorkerUp:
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

		w := s.workerUp(row.TopicID, processID, h.DurableProcessID, h.Actions, h.Slots)
		w.lastEventID = row.ID

		if h.At.After(w.lastHeartbeatAt) {
			w.lastHeartbeatAt = h.At
		}
	case repov2.EventKindWorkerHeartbeat:
		// max(at) is idempotent and order-free, so a heartbeat does not move the pointer: a
		// WORKER_UP the wake-ups delivered after it (or not at all) still applies when the tail
		// returns it. A worker that is not UP: a no-op (design 2.2.1).
		if w, ok := s.workers[row.TopicID]; ok && h.At.After(w.lastHeartbeatAt) {
			w.lastHeartbeatAt = h.At
		}
	case repov2.EventKindWorkerDown, repov2.EventKindWorkerSlotsPut, repov2.EventKindWorkerActionsPut:
		// a worker that is not UP: a no-op
		w, ok := s.workers[row.TopicID]

		if !ok || row.ID <= w.lastEventID {
			return
		}

		w.lastEventID = row.ID

		switch row.Kind {
		case repov2.EventKindWorkerDown:
			if h.ProcessID != nil {
				s.workerDown(row.TopicID, *h.ProcessID, row.ID)
			}
		case repov2.EventKindWorkerSlotsPut:
			w.max = make(map[string]int32, len(h.Slots))

			for slotType, units := range h.Slots {
				w.max[slotType] = units
			}
		case repov2.EventKindWorkerActionsPut:
			w.actions = make(map[string]struct{}, len(h.Actions))

			for _, a := range h.Actions {
				w.actions[a] = struct{}{}
			}
		}
	}

	// everything else (WORKER_REGISTERED, WORKER_LABELS_PUT, DURABLE_*, USER_EVENT_RECEIVED) is
	// nothing to the phase 1 state machine
}

// applyTask applies a lifecycle event of a known task past its pointer.
func (s *scheduler) applyTask(t *task, row repov2.EventRow, h *eventHeader, now time.Time) {
	switch row.Kind {
	case repov2.EventKindTaskAssigned:
		// the scheduler's own decision, replayed: the slot is accounted from the event, never
		// from the decision (design 3.3); in live mode the pointer skipped the row the pass wrote.
		// The deadline is armed from now (a replay while live, after a commit whose answer was
		// lost); goLive re-arms it for a replay during catch-up.
		s.dequeue(t)
		t.state = taskAssigned
		t.acked = false
		t.ackBy = now.Add(s.ackTimeout)
		t.suspect = false
		t.bump = false
		t.workerID = h.WorkerID
		t.attempt = h.Attempt
		t.invocation = h.InvocationCount

		if h.ProcessID != nil {
			t.processID = *h.ProcessID
		}

		if w, ok := s.workers[t.workerID]; ok {
			w.used[t.slotType]++
		}
	case repov2.EventKindTaskStarted:
		t.acked = true
		t.ackBy = time.Time{}
	case repov2.EventKindTaskRequeued:
		s.release(t)
		s.dequeue(t)
		t.attempt = h.AbandonedAttempt + 1
		t.workerID = uuid.Nil
		t.processID = uuid.Nil
		t.acked = false
		t.ackBy = time.Time{}
		t.suspect = false
		s.enqueue(t)
	case repov2.EventKindTaskAssignmentLost:
		t.suspect = true
		t.ackBy = now.Add(s.ackTimeout)
	}
}

// release frees the slot an assigned task holds.
func (s *scheduler) release(t *task) {
	if t.state != taskAssigned {
		return
	}

	if w, ok := s.workers[t.workerID]; ok && w.used[t.slotType] > 0 {
		w.used[t.slotType]--
	}
}

func (s *scheduler) workerUp(id, processID uuid.UUID, durableProcessID *uuid.UUID, actions []string, slots map[string]int32) *worker {
	w, ok := s.workers[id]

	if !ok {
		w = &worker{id: id, used: make(map[string]int32)}
		s.workers[id] = w

		// a worker that comes back still runs what it was given before it left
		for _, t := range s.tasks {
			if t.state == taskAssigned && t.workerID == id {
				w.used[t.slotType]++
			}
		}
	}

	if processID != uuid.Nil {
		w.processID = processID
	}

	if durableProcessID != nil {
		w.durableProcessID = durableProcessID
	}

	w.actions = make(map[string]struct{}, len(actions))

	for _, a := range actions {
		w.actions[a] = struct{}{}
	}

	w.max = make(map[string]int32, len(slots))

	for slotType, units := range slots {
		w.max[slotType] = units
	}

	return w
}

func (s *scheduler) workerDown(id, processID uuid.UUID, eventID int64) {
	// What the worker was sent through this process and has not acknowledged may have been lost
	// with its stream, even if a newer listener on another process has replaced it since. What
	// it has acknowledged stays assigned: taking back a running task is the job of an execution
	// timeout, which phase 1 does not have.
	for _, t := range s.tasks {
		if t.state == taskAssigned && t.workerID == id && t.processID == processID && !t.acked {
			t.suspect = true
		}
	}

	w, ok := s.workers[id]

	// a newer listener on another process already replaced this one
	if !ok || w.processID != processID {
		return
	}

	delete(s.workers, id)
	s.gone[id] = max(s.gone[id], eventID)
}

// decide assigns queued tasks to free slots and routes satisfied entries. Assignments are returned
// with the process that holds the worker's stream; deliveries keyed by the process that holds the
// waiting task's durable stream. Memory holds the assignments from here on; undo takes them back
// if the database refuses them. downing are the workers the same pass downs: nothing goes to them.
func (s *scheduler) decide(now time.Time, downing map[uuid.UUID]struct{}) ([]repov2.Assignment, map[uuid.UUID][]*repov2.DispatchMessage) {
	var assignments []repov2.Assignment

	for actionID, q := range s.queues {
		for e := q.Front(); e != nil; {
			t := e.Value.(*task)
			next := e.Next()

			w := s.pickWorker(actionID, t.slotType, downing)

			if w == nil {
				// no capacity for this slot type; another task in the queue may use a different one
				e = next
				continue
			}

			q.Remove(e)
			t.elem = nil
			t.state = taskAssigned
			t.acked = false
			t.workerID = w.id
			t.processID = w.processID
			t.ackBy = now.Add(s.ackTimeout)
			w.used[t.slotType]++

			if t.slotType == repov2.SlotTypeDurable {
				t.invocation++
			}

			a := s.assignment(t)

			if t.bump {
				a.Bump = 1
				t.attempt++
				t.bump = false
			}

			assignments = append(assignments, a)

			e = next
		}

		if q.Len() == 0 {
			delete(s.queues, actionID)
		}
	}

	deliveries := make(map[uuid.UUID][]*repov2.DispatchMessage)

	if len(s.unrouted) > 0 {
		kept := s.unrouted[:0]

		for _, d := range s.unrouted {
			// the waiting task is itself final: nobody is left to tell
			if _, ok := s.tasks[d.TaskID]; !ok {
				continue
			}

			processID, ok := s.durableProcessFor(d.TaskID)

			if !ok {
				kept = append(kept, d)
				continue
			}

			deliveries[processID] = append(deliveries[processID], &repov2.DispatchMessage{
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
			})
		}

		s.unrouted = kept
	}

	return assignments, deliveries
}

// assignment is the decision as the pass writes it.
func (s *scheduler) assignment(t *task) repov2.Assignment {
	return repov2.Assignment{
		TaskID:          t.id,
		WorkerID:        t.workerID,
		ProcessID:       t.processID,
		Attempt:         t.attempt,
		IsDurable:       t.slotType == repov2.SlotTypeDurable,
		InvocationCount: t.invocation,
		CreatedChunkID:  t.createdChunkID,
		CreatedEventID:  t.createdEventID,
		Waiter:          t.waiter,
	}
}

// undo takes back assignments the database refused: the tasks are queued again on the same
// attempt and their slots are free.
func (s *scheduler) undo(assignments []repov2.Assignment) {
	for _, a := range assignments {
		t, ok := s.tasks[a.TaskID]

		if !ok || t.state != taskAssigned || t.workerID != a.WorkerID {
			continue
		}

		s.release(t)
		t.workerID = uuid.Nil
		t.processID = uuid.Nil
		t.ackBy = time.Time{}

		if a.IsDurable {
			t.invocation--
		}

		if a.Bump > 0 {
			t.attempt--
			t.bump = true
		}

		s.enqueue(t)
	}
}

// drop forgets a task the database says is final: nothing in the log will tell this scheduler so.
func (s *scheduler) drop(id uuid.UUID) {
	if t, ok := s.tasks[id]; ok {
		s.release(t)
		s.dequeue(t)
		delete(s.tasks, id)
	}
}

// overdue returns the assignments whose acknowledgement window has passed. They are candidates
// only: the scheduler does not hear a worker's reports, so whether one was acknowledged is read
// from the task's row.
func (s *scheduler) overdue(now time.Time) []uuid.UUID {
	var ids []uuid.UUID

	for id, t := range s.tasks {
		if t.state == taskAssigned && !t.acked && !t.ackBy.IsZero() && !now.Before(t.ackBy) {
			ids = append(ids, id)
		}
	}

	return ids
}

// acknowledged records that the task's row has moved past ASSIGNED: a worker reported on it.
func (s *scheduler) acknowledged(id uuid.UUID) {
	if t, ok := s.tasks[id]; ok {
		t.acked = true
		t.ackBy = time.Time{}
	}
}

// expired reports whether a gRPC process is known to be gone: seen alive once and no longer so.
// A process the pool has never listed (one that registered since the last tick) is not expired;
// the heartbeat verdict covers a worker whose process died before it was ever listed.
func expired(processes map[uuid.UUID]bool, processID uuid.UUID) bool {
	alive, seen := processes[processID]
	return seen && !alive
}

// timeout classifies an overdue assignment that the row still shows ASSIGNED on the attempt
// (design 5.3): the process it was sent through is gone, so the task is requeued at once; the
// delivery is merely in doubt (the worker's stream dropped, or a first window passed in silence),
// so TASK_ASSIGNMENT_LOST is written and the assignment pushed once more; or that second window
// passed too, and the task is requeued.
func (s *scheduler) timeout(id uuid.UUID, now time.Time, processes map[uuid.UUID]bool) (lost *repov2.Assignment, requeue *repov2.Requeue) {
	t, ok := s.tasks[id]

	if !ok || t.state != taskAssigned {
		return nil, nil
	}

	if expired(processes, t.processID) {
		return nil, &repov2.Requeue{TaskID: t.id, Attempt: t.attempt, Reason: "process_down"}
	}

	if _, up := s.workers[t.workerID]; !up || t.suspect {
		return nil, &repov2.Requeue{TaskID: t.id, Attempt: t.attempt, Reason: "unacknowledged"}
	}

	a := s.assignment(t)

	return &a, nil
}

// lost records that TASK_ASSIGNMENT_LOST was written for the task's assignment: one more window.
func (s *scheduler) lost(id uuid.UUID, now time.Time) {
	if t, ok := s.tasks[id]; ok {
		t.suspect = true
		t.ackBy = now.Add(s.ackTimeout)
	}
}

// requeue gives up on a task's assignment once TASK_REQUEUED is written: its slot is free again
// and it is queued for the next attempt.
func (s *scheduler) requeue(id uuid.UUID) {
	t, ok := s.tasks[id]

	if !ok || t.state != taskAssigned {
		return
	}

	s.release(t)
	t.attempt++
	t.workerID = uuid.Nil
	t.processID = uuid.Nil
	t.acked = false
	t.ackBy = time.Time{}
	t.suspect = false
	s.enqueue(t)
}

// verdicts lists the UP workers the scheduler downs at this tick (design 2.2.1): those whose
// heartbeat is older than the timeout, and those whose dispatcher process has expired.
func (s *scheduler) verdicts(now time.Time, processes map[uuid.UUID]bool) []repov2.WorkerDown {
	var out []repov2.WorkerDown

	for _, w := range s.workers {
		if w.processID == uuid.Nil {
			continue
		}

		if expired(processes, w.processID) {
			out = append(out, repov2.WorkerDown{WorkerID: w.id, ProcessID: w.processID, Reason: repov2.WorkerDownProcessExpired})
			continue
		}

		if !w.lastHeartbeatAt.IsZero() && !now.Before(w.lastHeartbeatAt.Add(s.heartbeatTimeout)) {
			out = append(out, repov2.WorkerDown{WorkerID: w.id, ProcessID: w.processID, Reason: repov2.WorkerDownHeartbeatTimeout, LastHeartbeatAt: w.lastHeartbeatAt})
		}
	}

	return out
}

// pointers moves the pointers of the resources the pass wrote events for, so the tail's copy of
// those events is a no-op.
func (s *scheduler) pointers(events []repov2.EventRow) {
	for _, e := range events {
		if t, ok := s.tasks[e.TopicID]; ok && e.ID > t.lastEventID {
			t.lastEventID = e.ID
		}

		if w, ok := s.workers[e.TopicID]; ok && e.ID > w.lastEventID {
			w.lastEventID = e.ID
		}
	}
}

// pickWorker returns the worker with the most free slots of the type among those that run the action.
func (s *scheduler) pickWorker(actionID, slotType string, downing map[uuid.UUID]struct{}) *worker {
	var best *worker

	for _, w := range s.workers {
		if w.processID == uuid.Nil {
			continue
		}

		if _, down := downing[w.id]; down {
			continue
		}

		if _, ok := w.actions[actionID]; !ok {
			continue
		}

		if w.free(slotType) <= 0 {
			continue
		}

		if best == nil || w.free(slotType) > best.free(slotType) {
			best = w
		}
	}

	return best
}

// durableProcessFor is the process holding the durable task stream of the worker a task runs on.
func (s *scheduler) durableProcessFor(taskID uuid.UUID) (uuid.UUID, bool) {
	t, ok := s.tasks[taskID]

	if !ok || t.state != taskAssigned {
		return uuid.Nil, false
	}

	w, ok := s.workers[t.workerID]

	if !ok {
		return uuid.Nil, false
	}

	if w.durableProcessID != nil {
		return *w.durableProcessID, true
	}

	return w.processID, true
}
