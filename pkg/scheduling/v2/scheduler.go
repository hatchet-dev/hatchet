package v2

import (
	"container/list"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/scheduling/v1/concurrency"
)

// scheduler is the in-memory state of one namespace. It is confined to the namespace's goroutine
// and has no locks. It changes in two ways only: apply, from the log (apply.go), and pass, which
// decides from the state alone and marks its decisions pending (decide.go), until the write of the
// pass releases the ones it did not write. Its decisions depend on nothing but the events it has
// applied and the instant it is given.
type scheduler struct {
	tenantID  uuid.UUID
	namespace string
	// tenantNamespaceID is the namespace's surrogate (v2_tenant_namespace.id), on every message pushed
	tenantNamespaceID int64

	tasks  map[uuid.UUID]*task
	queues map[string]*list.List // action id -> queued tasks, by priority then age
	// plain counts the queued tasks of each action that are in no concurrency group: a queue with
	// none is served from what the groups admitted (candidates)
	plain map[string]int
	// assigned are the tasks in state taskAssigned or taskEvicted (the only ones the per-pass
	// timeout, orphan and overrun scans can act on); pendingTasks are the tasks with a decision
	// pending. Both make the pass O(decisions + assigned) instead of O(tasks in memory).
	assigned     map[uuid.UUID]*task
	pendingTasks map[uuid.UUID]*task
	// backoff are the retried tasks waiting for their retryAt, out of their queues
	backoff map[uuid.UUID]*task
	// workers are the UP workers by topic, the key their events arrive under; byID is the same
	// workers by their public id, the key tasks hold them by (task.workerID, task.slotWorker)
	workers map[uuid.UUID]*worker
	byID    map[uuid.UUID]*worker
	// gone is the pointer of a worker that was downed, by topic: the WORKER_DOWN event that removed it. A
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
	// pauses are the definition versions' pause states, by version
	pauses map[uuid.UUID]versionPause
	// restores are the evicted tasks whose log has moved on, to be queued again
	restores map[uuid.UUID]struct{}

	// waits are the durable waits on sleeps and user events held in memory, by task then node:
	// every wait with an event condition, and the waits on sleeps alone whose first sleep is due
	// before waitsUntil. waitHorizon is how far ahead of now waitsUntil is kept, zero to hold every
	// wait.
	waits       map[uuid.UUID]map[int64]*wait
	timers      timers
	waitsUntil  time.Time
	waitHorizon time.Duration
	// ready are the satisfied waits whose DURABLE_ENTRY_SATISFIED has not been read back
	ready map[waitKey]*wait
	// waitTombstones are the satisfied waits, by their DURABLE_ENTRY_SATISFIED: a registration
	// delivered after it must not hold the wait again (see tombstones)
	waitTombstones map[waitKey]int64
	// eventWaits are the held waits with a condition on each user event key
	eventWaits map[string]map[waitKey]struct{}

	// ackTimeout is how long an assignment may go without any report from its worker;
	// heartbeatTimeout how long a worker may go without a heartbeat
	ackTimeout       time.Duration
	heartbeatTimeout time.Duration
	// maxReassignments is how many times any task may be given up on short of a retry
	maxReassignments int32
}

func newScheduler(tenantID uuid.UUID, namespace string, tenantNamespaceID int64, opts PoolOpts) *scheduler {
	return &scheduler{
		tenantID:          tenantID,
		namespace:         namespace,
		tenantNamespaceID: tenantNamespaceID,
		ackTimeout:        opts.AckTimeout,
		heartbeatTimeout:  opts.HeartbeatTimeout,
		maxReassignments:  opts.MaxReassignments,
		tasks:             make(map[uuid.UUID]*task),
		queues:            make(map[string]*list.List),
		plain:             make(map[string]int),
		assigned:          make(map[uuid.UUID]*task),
		pendingTasks:      make(map[uuid.UUID]*task),
		backoff:           make(map[uuid.UUID]*task),
		workers:           make(map[uuid.UUID]*worker),
		byID:              make(map[uuid.UUID]*worker),
		gone:              make(map[uuid.UUID]int64),
		tombstones:        make(map[uuid.UUID]int64),
		groups:            make(map[groupKey]*concurrency.Group),
		bySlot:            make(map[int64]*task),
		rateLimits:        make(map[string]*rateLimit),
		waits:             make(map[uuid.UUID]map[int64]*wait),
		waitsUntil:        time.Unix(1<<62, 0),
		waitHorizon:       opts.WaitHorizon,
		ready:             make(map[waitKey]*wait),
		waitTombstones:    make(map[waitKey]int64),
		restores:          make(map[uuid.UUID]struct{}),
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

	s.loadPauses(snap.PausedVersions)

	concurrency := concurrencyByTask(snap.Concurrency)

	for _, row := range snap.Runs {
		s.loadRun(row, concurrency[row.ID])
	}

	s.waitsUntil = snap.WaitsUntil

	var waits []waitRow

	for _, row := range snap.Waits {
		if row.Kind == sqlcv2.V2WaitKindTASKCOMPLETION {
			s.loadWaiter(row)
			continue
		}

		waits = append(waits, waitRowOf(row))
	}

	s.loadWaits(waits)
}

func timePtr(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}

	return &t.Time
}

func (s *scheduler) loadRateLimit(row *sqlcv2.ListRateLimitsByNamespaceRow) {
	rl := s.rateLimit(row.Key)
	rl.define(row.LastEventID, row.LimitValue, time.Duration(row.WindowSize.Microseconds)*time.Microsecond)
	rl.windowStart, rl.value = row.WindowStart.Time, row.Value

	if row.PausedUntil.Valid {
		rl.pausedUntil = row.PausedUntil.Time
	}
}

func concurrencyByTask(rows []*sqlcv2.ListActiveRunConcurrencyRow) map[uuid.UUID][]repov2.TaskConcurrency {
	out := make(map[uuid.UUID][]repov2.TaskConcurrency)

	for _, row := range rows {
		var shared *string

		if row.SharedStrategyName.Valid {
			shared = &row.SharedStrategyName.String
		}

		out[row.TaskID] = append(out[row.TaskID], repov2.TaskConcurrency{
			StrategyID: repov2.ConcurrencyStrategyID(row.TaskVersionID, row.Position, shared),
			Key:        row.Key,
			Strategy:   row.Strategy,
			MaxRuns:    row.MaxRuns,
		})
	}

	return out
}

func (s *scheduler) loadRun(row *sqlcv2.ListActiveRunsByNamespaceRow, concurrency []repov2.TaskConcurrency) {
	t := &task{
		id:             row.ID,
		versionID:      row.TaskVersionID,
		actionID:       row.ActionID.String,
		durable:        row.IsDurable,
		slots:          slotsOf(decodeSlots(row.Slots), row.IsDurable),
		priority:       row.Priority,
		createdChunkID: row.CreatedChunkID,
		createdEventID: row.CreatedEventID,
		attempt:        row.Attempt,
		invocation:     row.InvocationCount.Int32,
		lastEventID:    row.LastEventID,
		concurrency:    concurrency,
		affinity:       affinityOf(row.IsDag, row.Sticky, row.DesiredWorkerID, row.DesiredWorkerLabels),
		reassigns:      row.InternalRetryCount,
	}

	if row.MaxReassignments.Valid {
		t.maxReassigns = &row.MaxReassignments.Int32
	}

	for i, key := range row.RateLimitKeys {
		t.rateLimits = append(t.rateLimits, repov2.TaskRateLimit{Key: key, Units: row.RateLimitUnits[i]})
	}

	t.execTimeout = execTimeout(row.IsDag, time.Duration(row.ExecutionTimeout.Microseconds)*time.Microsecond+time.Duration(row.ExecutionTimeout.Days)*24*time.Hour)

	if row.TimeoutAt.Valid {
		t.timeoutAt = row.TimeoutAt.Time
	}

	s.add(t)

	// an evicted task holds no worker, but its deadline still runs (timedOut scans assigned) and
	// its concurrency groups still count it, as after a live TASK_EVICTED
	if row.Status == sqlcv2.V2RunActiveStatusEVICTED {
		t.state = taskEvicted
		s.assigned[t.id] = t
		s.holdSlots(t)

		return
	}

	if row.Status != sqlcv2.V2RunActiveStatusASSIGNED && row.Status != sqlcv2.V2RunActiveStatusRUNNING {
		if row.RetryAfter.Valid {
			t.retryAt = row.RetryAfter.Time
		}

		s.requeue(t)

		return
	}

	t.state = taskAssigned
	s.assigned[t.id] = t
	t.acked = row.Status == sqlcv2.V2RunActiveStatusRUNNING
	s.holdSlots(t)

	if row.WorkerID != nil {
		t.workerID = *row.WorkerID
		s.hold(t, t.workerID)

		if w, ok := s.byID[t.workerID]; ok {
			t.processID = w.processID
		}
	}
}

func (s *scheduler) loadWaiter(row *sqlcv2.ListWaitConditionsByNamespaceRow) {
	if row.WaitForTaskID == nil || !row.DurableNodeID.Valid {
		return
	}

	if t, ok := s.tasks[*row.WaitForTaskID]; ok {
		t.waiter = &repov2.Waiter{TaskID: row.TaskID, NodeID: row.DurableNodeID.Int64, DAG: row.WaiterIsDag}
	}
}

// goLive arms what the live clock drives (design 3.2, 4.4 step 7): every UP worker's heartbeat
// clock starts now, and every unacknowledged assignment gets a full window from now, suspect, since
// its delivery may have been lost with whatever made this load necessary. A worker loaded UP on a
// dead process is stranded (its WORKER_DOWN was never written): its clock starts a timeout ago, so
// it gets nothing and the first pass downs it through the one verdict path, unless its process came
// back and a heartbeat was read meanwhile.
func (s *scheduler) goLive(now time.Time) {
	for _, w := range s.workers {
		w.lastHeartbeatAt = now

		if w.stale {
			w.lastHeartbeatAt = now.Add(-s.heartbeatTimeout)
		}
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

	for k, satisfiedID := range s.waitTombstones {
		if satisfiedID <= applied {
			delete(s.waitTombstones, k)
		}
	}
}

// reachable: the worker has an action stream, has been heard from within the heartbeat timeout,
// and has no verdict pending. That a silent worker gets nothing follows from the log and now alone;
// the WORKER_DOWN verdict is for the views and the dispatcher.
func (s *scheduler) reachable(w *worker, now time.Time) bool {
	return w.processID != uuid.Nil && w.downing == nil && !w.silent(now, s.heartbeatTimeout)
}

// add holds a new task; it is neither queued nor assigned yet.
func (s *scheduler) add(t *task) {
	s.tasks[t.id] = t
	s.track(t)
}

// forget drops a task that is final, with everything it holds.
func (s *scheduler) forget(t *task) {
	s.release(t)
	s.dequeue(t)
	delete(s.backoff, t.id)
	s.dropSlots(t)
	s.unconsume(t)
	delete(s.bySlot, t.createdEventID)
	delete(s.tasks, t.id)
	delete(s.assigned, t.id)
	delete(s.pendingTasks, t.id)
}

func (s *scheduler) enqueue(t *task) {
	t.state = taskQueued
	delete(s.assigned, t.id)
	s.queueSlots(t)
	t.elem = insertInOrder(s.queue(t.actionID), t)

	if len(t.concurrency) == 0 {
		s.plain[t.actionID]++
	}
}

// requeue queues the task, or holds it until its retryAt when it has one.
func (s *scheduler) requeue(t *task) {
	if t.retryAt.IsZero() {
		s.enqueue(t)
		return
	}

	t.state = taskQueued
	delete(s.assigned, t.id)
	s.backoff[t.id] = t
}

// retryDue queues the retried tasks whose retryAt has come, and is the earliest retryAt still
// ahead, zero for none.
func (s *scheduler) retryDue(now time.Time) time.Time {
	var next time.Time

	for _, t := range inOrder(s.backoff, func(*task) bool { return true }) {
		if now.Before(t.retryAt) {
			next = earliest(next, t.retryAt)
			continue
		}

		delete(s.backoff, t.id)
		t.retryAt = time.Time{}
		s.enqueue(t)
	}

	return next
}

func (s *scheduler) queue(actionID string) *list.List {
	q, ok := s.queues[actionID]

	if !ok {
		q = list.New()
		s.queues[actionID] = q
	}

	return q
}

// insertInOrder puts the task in the queue by priority, then by TASK_CREATED, whichever order the
// events were read in. Tasks almost always share one priority and arrive in order, so this is an
// append.
func insertInOrder(q *list.List, t *task) *list.Element {
	at := q.Back()

	for at != nil && queuedBefore(t, at.Value.(*task)) {
		at = at.Prev()
	}

	if at == nil {
		return q.PushFront(t)
	}

	return q.InsertAfter(t, at)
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

	if len(t.concurrency) == 0 {
		s.plain[t.actionID]--

		if s.plain[t.actionID] == 0 {
			delete(s.plain, t.actionID)
		}
	}
}

// hold gives the task its slots on the worker (the units of every type it requests), giving up the
// ones it held. A worker that is not UP has no slots to count; up counts the tasks still assigned
// to it when it comes back.
func (s *scheduler) hold(t *task, workerID uuid.UUID) {
	s.release(t)

	if w, ok := s.byID[workerID]; ok {
		w.take(t.slots)
		t.slotWorker = workerID
	}
}

// release frees the slots the task holds, if any.
func (s *scheduler) release(t *task) {
	if t.slotWorker == uuid.Nil {
		return
	}

	if w, ok := s.byID[t.slotWorker]; ok {
		w.give(t.slots)
	}

	t.slotWorker = uuid.Nil
}

// take counts the units of each slot type as used; give counts them as free again, never below
// zero (a worker's config may have shrunk under a task it still runs).
func (w *worker) take(slots map[string]int32) {
	for slotType, units := range slots {
		w.used[slotType] += units
	}
}

func (w *worker) give(slots map[string]int32) {
	for slotType, units := range slots {
		w.used[slotType] = max(w.used[slotType]-units, 0)
	}
}

// slotsOf is a task's slot demand: what its version requests, or DefaultSlots when it requests
// nothing (one unit of the type its durability implies).
func slotsOf(requested map[string]int32, durable bool) map[string]int32 {
	if len(requested) == 0 {
		return repov2.DefaultSlots(durable)
	}

	return requested
}

// decodeSlots reads the snapshot's jsonb slot map; an unreadable one is empty.
func decodeSlots(b []byte) map[string]int32 {
	var slots map[string]int32

	if len(b) > 0 {
		_ = json.Unmarshal(b, &slots)
	}

	return slots
}

// up brings the worker UP, or updates it, with what its WORKER_UP carries: topic is the event's
// topic, id the public handle the header names (the topic itself when the header has none).
func (s *scheduler) up(topic, id, processID uuid.UUID, durableProcessID *uuid.UUID, actions []string, slots map[string]int32) *worker {
	w, ok := s.workers[topic]

	if !ok {
		w = &worker{id: id, topic: topic, used: make(map[string]int32)}
		s.workers[topic] = w
		s.byID[id] = w
		s.reclaim(w)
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

// reclaim counts the slots of a worker that comes back: it still runs what it was given before it
// left.
func (s *scheduler) reclaim(w *worker) {
	for _, t := range s.tasks {
		if t.state == taskAssigned && t.workerID == w.id && t.slotWorker == uuid.Nil {
			w.take(t.slots)
			t.slotWorker = w.id
		}
	}
}

// remove takes a downed worker out, with the slot counts it held.
func (s *scheduler) remove(w *worker) {
	delete(s.workers, w.topic)
	delete(s.byID, w.id)
	s.gone[w.topic] = max(s.gone[w.topic], w.lastEventID)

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

	w, ok := s.byID[t.workerID]

	if !ok {
		return uuid.Nil, false
	}

	return w.durableProcess(), true
}

// markPending records a decision pending on the task and indexes it.
func (s *scheduler) markPending(t *task, kind pendingKind) {
	t.markPending(kind)
	s.pendingTasks[t.id] = t
}
