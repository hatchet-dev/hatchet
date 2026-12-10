package v2

import (
	"container/list"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/scheduling/v1/concurrency"
)

// scheduler is the in-memory state of one namespace. It is confined to the namespace's goroutine
// and has no locks. It changes in two ways only: apply, from the log (apply.go), and pass, which
// decides from the state alone and marks its decisions pending (decide.go). Its decisions depend on
// nothing but the events it has applied and the instant it is given.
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
	// tombstones are the tasks whose final event has been applied, by that event's id. A TASK_CREATED
	// delivered after it (a wake-up carried the final event, the re-read the creation) must not open
	// the entry again. The reader never returns an id at or below the applied position, and a
	// task's creation is below its final event, so a tombstone goes once the applied position has
	// passed it.
	tombstones map[uuid.UUID]int64
	// satisfied entries waiting for their task to have a routable durable stream
	unrouted []delivery

	// groups are the concurrency groups with a task in them; bySlot finds a task by its slot
	groups map[groupKey]*concurrency.Group
	bySlot map[int64]*task
	// rateLimits are by key
	rateLimits map[string]*rateLimit

	// ackTimeout is how long an assignment may go without any report from its worker;
	// heartbeatTimeout how long a worker may go without a heartbeat
	ackTimeout       time.Duration
	heartbeatTimeout time.Duration
	// pendingTimeout is how long a decision may go without its event being read back before the
	// scheduler takes it to have written nothing
	pendingTimeout time.Duration
}

func newScheduler(tenantID uuid.UUID, namespace string, tenantNamespaceID int64, ackTimeout, heartbeatTimeout time.Duration) *scheduler {
	return &scheduler{
		tenantID:          tenantID,
		namespace:         namespace,
		tenantNamespaceID: tenantNamespaceID,
		ackTimeout:        ackTimeout,
		heartbeatTimeout:  heartbeatTimeout,
		pendingTimeout:    ackTimeout,
		tasks:             make(map[uuid.UUID]*task),
		queues:            make(map[string]*list.List),
		workers:           make(map[uuid.UUID]*worker),
		gone:              make(map[uuid.UUID]int64),
		tombstones:        make(map[uuid.UUID]int64),
		groups:            make(map[groupKey]*concurrency.Group),
		bySlot:            make(map[int64]*task),
		rateLimits:        make(map[string]*rateLimit),
	}
}

// load builds the state from the snapshot's views; the pointers come with the rows.
func (s *scheduler) load(snap *repov2.NamespaceSnapshot) {
	for _, w := range snap.Workers {
		s.up(w.ID, w.ProcessID, w.DurableProcessID, w.Actions, w.Slots).lastEventID = w.LastEventID
	}

	for _, row := range snap.RateLimits {
		rl := s.rateLimit(row.Key)
		rl.define(row.LastEventID, row.LimitValue, time.Duration(row.WindowSize.Microseconds)*time.Microsecond)
		rl.windowStart, rl.value = row.WindowStart.Time, row.Value

		if row.PausedUntil.Valid {
			rl.pausedUntil = row.PausedUntil.Time
		}
	}

	held := make(map[uuid.UUID][]repov2.TaskConcurrency)

	for _, row := range snap.Concurrency {
		var shared *string

		if row.SharedStrategyName.Valid {
			shared = &row.SharedStrategyName.String
		}

		held[row.TaskID] = append(held[row.TaskID], repov2.TaskConcurrency{
			StrategyID: repov2.ConcurrencyStrategyID(row.TaskVersionID, row.Position, shared),
			Key:        row.Key,
			Strategy:   row.Strategy,
			MaxRuns:    row.MaxRuns,
		})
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
			concurrency:    held[row.ID],
		}

		for i, key := range row.RateLimitKeys {
			t.rateLimits = append(t.rateLimits, repov2.TaskRateLimit{Key: key, Units: row.RateLimitUnits[i]})
		}

		if row.IsDurable {
			t.slotType = repov2.SlotTypeDurable
		}

		s.tasks[t.id] = t
		s.track(t)

		if row.Status != sqlcv2.V2RunStatusASSIGNED && row.Status != sqlcv2.V2RunStatusRUNNING {
			t.bump = true
			s.enqueue(t)

			continue
		}

		t.state = taskAssigned
		t.acked = row.Status == sqlcv2.V2RunStatusRUNNING
		s.holdSlots(t)

		if row.WorkerID != nil {
			t.workerID = *row.WorkerID
			s.hold(t, t.workerID)

			if w, ok := s.workers[t.workerID]; ok {
				t.processID = w.processID
			}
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

// prune forgets the tombstones nothing can contradict any more: the reader has delivered every
// event at or below applied.
func (s *scheduler) prune(applied int64) {
	for id, finalID := range s.tombstones {
		if finalID <= applied {
			delete(s.tombstones, id)
		}
	}
}

// reachable: the worker has an action stream, has been heard from within the heartbeat timeout,
// and has no verdict pending. That a silent worker gets nothing follows from the log and now alone;
// the WORKER_DOWN verdict is for the views and the dispatcher.
func (s *scheduler) reachable(w *worker, now time.Time) bool {
	return w.processID != uuid.Nil && w.downing == nil && !w.silent(now, s.heartbeatTimeout)
}

func (s *scheduler) enqueue(t *task) {
	q, ok := s.queues[t.actionID]

	if !ok {
		q = list.New()
		s.queues[t.actionID] = q
	}

	t.state = taskQueued
	s.queueSlots(t)

	// higher priority first, then by TASK_CREATED, whichever order the events were read in; tasks
	// almost always share one priority and arrive in order, so this is an append
	at := q.Back()

	for at != nil && queuedBefore(t, at.Value.(*task)) {
		at = at.Prev()
	}

	if at == nil {
		t.elem = q.PushFront(t)
	} else {
		t.elem = q.InsertAfter(t, at)
	}
}

func queuedBefore(a, b *task) bool {
	if a.priority != b.priority {
		return a.priority > b.priority
	}

	return a.createdEventID < b.createdEventID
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

// hold gives the task a slot on the worker, giving up the one it held. A worker that is not UP has
// no slots to count; up counts the tasks still assigned to it when it comes back.
func (s *scheduler) hold(t *task, workerID uuid.UUID) {
	s.release(t)

	if w, ok := s.workers[workerID]; ok {
		w.used[t.slotType]++
		t.slotWorker = workerID
	}
}

// release frees the slot the task holds, if any.
func (s *scheduler) release(t *task) {
	if t.slotWorker == uuid.Nil {
		return
	}

	if w, ok := s.workers[t.slotWorker]; ok && w.used[t.slotType] > 0 {
		w.used[t.slotType]--
	}

	t.slotWorker = uuid.Nil
}

// up brings the worker UP, or updates it, with what its WORKER_UP carries.
func (s *scheduler) up(id, processID uuid.UUID, durableProcessID *uuid.UUID, actions []string, slots map[string]int32) *worker {
	w, ok := s.workers[id]

	if !ok {
		w = &worker{id: id, used: make(map[string]int32)}
		s.workers[id] = w

		// a worker that comes back still runs what it was given before it left
		for _, t := range s.tasks {
			if t.state == taskAssigned && t.workerID == id && t.slotWorker == uuid.Nil {
				w.used[t.slotType]++
				t.slotWorker = id
			}
		}
	}

	if processID != uuid.Nil {
		w.processID = processID
	}

	if durableProcessID != nil {
		w.durableProcessID = durableProcessID
	}

	w.setActions(actions)
	w.setSlots(slots)

	return w
}

// remove takes a downed worker out, with the slot counts it held.
func (s *scheduler) remove(w *worker) {
	delete(s.workers, w.id)
	s.gone[w.id] = max(s.gone[w.id], w.lastEventID)

	for _, t := range s.tasks {
		if t.slotWorker == w.id {
			t.slotWorker = uuid.Nil
		}
	}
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

	return w.durableProcess(), true
}
