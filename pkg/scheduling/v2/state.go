package v2

import (
	"bytes"
	"container/list"
	"encoding/json"
	"iter"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// Tasks.

// add holds a new task; it is neither queued nor assigned yet.
func (s *scheduler) add(t *task) {
	s.tasks[t.id] = t
	s.track(t)
}

// forget drops a final task with everything it holds.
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

func (s *scheduler) setState(t *task, state taskState) {
	t.state = state

	if state == taskQueued {
		delete(s.assigned, t.id)
	} else {
		s.assigned[t.id] = t
	}
}

func (s *scheduler) markPending(t *task, p pendingKind) {
	t.pending = p

	if p == pendingNone {
		delete(s.pendingTasks, t.id)
	} else {
		s.pendingTasks[t.id] = t
	}
}

// unassign takes the task off its worker. The execution deadline is left to the caller: an
// evicted task keeps it.
func (s *scheduler) unassign(t *task) {
	s.release(t)
	s.dequeue(t)
	t.workerID, t.processID = uuid.Nil, uuid.Nil
	t.acked, t.suspect = false, false
	t.ackBy = time.Time{}
}

// current is the task's assignment as the log last recorded it.
func (t *task) current() repov2.Assignment {
	return repov2.Assignment{
		TaskID:           t.id,
		WorkerID:         t.workerID,
		ProcessID:        t.processID,
		Attempt:          t.attempt,
		IsDurable:        t.durable,
		InvocationCount:  t.invocation,
		CreatedChunkID:   t.createdChunkID,
		CreatedEventID:   t.createdEventID,
		Waiter:           t.waiter,
		ExecutionTimeout: t.execTimeout,
	}
}

// next is a new assignment of the task to the worker; a durable task starts its next invocation.
func (t *task) next(w *worker) repov2.Assignment {
	a := t.current()
	a.WorkerID, a.ProcessID = w.id, w.processID

	if a.IsDurable {
		a.InvocationCount++
	}

	return a
}

// overdue: assigned, unacknowledged past its window, and not decided on.
func (t *task) overdue(now time.Time) bool {
	return t.state == taskAssigned && !t.acked && t.pending == pendingNone && !t.ackBy.IsZero() && !now.Before(t.ackBy)
}

// reassignLimit is how many times the task may be given up on short of a retry.
func (s *scheduler) reassignLimit(t *task) int32 {
	if t.maxReassigns != nil {
		return min(s.maxReassignments, *t.maxReassigns)
	}

	return s.maxReassignments
}

// execTimeout is the deadline a task's assignments run under. A durable task's counts its waits,
// evicted or not, as in v1. A DAG run's operator holds its task for as long as the steps run,
// which the DAG's own timeout, the default one steps inherit, does not limit, so it has none.
func execTimeout(isDAG bool, d time.Duration) time.Duration {
	if isDAG {
		return 0
	}

	return d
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

// Queues.

func (s *scheduler) enqueue(t *task) {
	s.setState(t, taskQueued)
	s.queueSlots(t)
	t.elem = insertInOrder(s.queue(t.actionID), t)

	if len(t.concurrency) == 0 {
		s.plain[t.actionID]++
	}

	if s.slotTypes[t.actionID] == nil {
		s.slotTypes[t.actionID] = make(map[string]int)
	}

	for slotType := range t.slots {
		s.slotTypes[t.actionID][slotType]++
	}
}

// requeue queues the task, or holds it in backoff until its retryAt.
func (s *scheduler) requeue(t *task) {
	if t.retryAt.IsZero() {
		s.enqueue(t)
		return
	}

	s.setState(t, taskQueued)
	s.backoff[t.id] = t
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
		if s.plain[t.actionID]--; s.plain[t.actionID] == 0 {
			delete(s.plain, t.actionID)
		}
	}

	types := s.slotTypes[t.actionID]

	for slotType := range t.slots {
		if types[slotType]--; types[slotType] == 0 {
			delete(types, slotType)
		}
	}

	if len(types) == 0 {
		delete(s.slotTypes, t.actionID)
	}
}

func (s *scheduler) queue(actionID string) *list.List {
	q, ok := s.queues[actionID]

	if !ok {
		q = list.New()
		s.queues[actionID] = q
	}

	return q
}

// candidates yields the action's queued tasks a pass may assign, by priority then age. A yielded
// task may leave its queue.
func (s *scheduler) candidates(a admission, actionID string) iter.Seq[*task] {
	return func(yield func(*task) bool) {
		q, ok := s.queues[actionID]

		if !ok {
			return
		}

		// every task of the queue is in a group, so only the admitted ones can be assigned:
		// walking the rest would cost the whole queue for nothing
		if s.plain[actionID] == 0 {
			admitted := a.byAction[actionID]
			slices.SortFunc(admitted, compareQueued)

			for _, t := range admitted {
				// a strategy cancelled it since
				if t.elem == nil {
					continue
				}

				if !yield(t) {
					return
				}
			}

			return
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

// insertInOrder puts the task in the queue by priority, then by TASK_CREATED, whatever order the
// events were read in. Tasks nearly always arrive in order with one priority, so this appends.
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

func compareQueued(a, b *task) int {
	switch {
	case queuedBefore(a, b):
		return -1
	case queuedBefore(b, a):
		return 1
	}

	return 0
}

func queuedBefore(a, b *task) bool {
	if a.priority != b.priority {
		return a.priority > b.priority
	}

	return a.createdEventID < b.createdEventID
}

// Workers and their slots.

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

// reclaim counts the slots of a worker that comes back: it still runs what it had.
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

// hold gives the task its slots on the worker (the units of every type it requests) instead of
// the ones it held. A worker that is not UP has no slots to count; reclaim counts them when it
// comes back.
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

// reachable: the worker can be given work now. A silent worker gets nothing before its verdict
// is written: that follows from the log and now alone.
func (s *scheduler) reachable(w *worker, now time.Time) bool {
	return w.processID != uuid.Nil && !w.downing && !w.silent(now, s.heartbeatTimeout)
}

// durableProcessFor is the process holding the durable stream of the worker the task runs on.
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

func (w *worker) free(slotType string) int32 {
	return w.max[slotType] - w.used[slotType]
}

// takes: the worker runs the action and has the units free of every slot type the task requests.
func (w *worker) takes(actionID string, slots map[string]int32) bool {
	_, runs := w.actions[actionID]

	return runs && w.fits(slots)
}

// fits: the worker has the units free of every slot type requested. A type the worker has no
// config for has no free units.
func (w *worker) fits(slots map[string]int32) bool {
	for slotType, units := range slots {
		if w.free(slotType) < units {
			return false
		}
	}

	return true
}

// room is how many units the worker has free over the slot types the task requests: the tiebreak
// among the workers that take it.
func (w *worker) room(slots map[string]int32) int64 {
	var free int64

	for slotType := range slots {
		free += int64(w.free(slotType))
	}

	return free
}

func (w *worker) silent(now time.Time, timeout time.Duration) bool {
	return !w.lastHeartbeatAt.IsZero() && !now.Before(w.lastHeartbeatAt.Add(timeout))
}

// heard records a heartbeat; max is order-free, so heartbeats need no pointer.
func (w *worker) heard(at time.Time) {
	w.lastHeartbeatAt = latest(w.lastHeartbeatAt, at)
}

func (w *worker) setActions(actions []string) {
	w.actions = make(map[string]struct{}, len(actions))

	for _, a := range actions {
		w.actions[a] = struct{}{}
	}
}

func (w *worker) setSlots(slots map[string]int32) {
	w.max = maps.Clone(slots)
}

func (w *worker) durableProcess() uuid.UUID {
	if w.durableProcessID != nil {
		return *w.durableProcessID
	}

	return w.processID
}

// Loading a snapshot.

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
		execTimeout:    execTimeout(row.IsDag, intervalDuration(row.ExecutionTimeout)),
		timeoutAt:      row.TimeoutAt.Time,
	}

	if row.MaxReassignments.Valid {
		t.maxReassigns = &row.MaxReassignments.Int32
	}

	for i, key := range row.RateLimitKeys {
		t.rateLimits = append(t.rateLimits, repov2.TaskRateLimit{Key: key, Units: row.RateLimitUnits[i]})
	}

	s.add(t)

	switch row.Status {
	case sqlcv2.V2RunActiveStatusEVICTED:
		// an evicted task holds no worker, but its deadline still runs (failTimedOut scans
		// assigned) and its concurrency groups still count it, as after a live TASK_EVICTED
		s.setState(t, taskEvicted)
		s.holdSlots(t)
	case sqlcv2.V2RunActiveStatusASSIGNED, sqlcv2.V2RunActiveStatusRUNNING:
		s.setState(t, taskAssigned)
		t.acked = row.Status == sqlcv2.V2RunActiveStatusRUNNING
		s.holdSlots(t)

		if row.WorkerID != nil {
			t.workerID = *row.WorkerID
			s.hold(t, t.workerID)

			if w, ok := s.byID[t.workerID]; ok {
				t.processID = w.processID
			}
		}
	default:
		// QUEUED and every blocked, waiting or paused status: the pass decides on it again
		t.retryAt = row.RetryAfter.Time
		s.requeue(t)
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

func (s *scheduler) loadRateLimit(row *sqlcv2.ListRateLimitsByNamespaceRow) {
	rl := s.rateLimit(row.Key)
	rl.define(row.LastEventID, row.LimitValue, intervalDuration(row.WindowSize))
	rl.windowStart, rl.value = row.WindowStart.Time, row.Value
	rl.pausedUntil = row.PausedUntil.Time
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

// Helpers.

// inOrder returns the values of m that keep holds, in id order, so that no decision depends on
// map iteration order.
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

// dropAtOrBelow deletes the entries whose event id is at or below applied.
func dropAtOrBelow[K comparable](m map[K]int64, applied int64) {
	maps.DeleteFunc(m, func(_ K, id int64) bool { return id <= applied })
}

// earliest is the earlier of two instants, zero meaning none.
func earliest(a, b time.Time) time.Time {
	if a.IsZero() || (!b.IsZero() && b.Before(a)) {
		return b
	}

	return a
}

func latest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}

	return a
}

func timePtr(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}

	return &t.Time
}

func intervalDuration(i pgtype.Interval) time.Duration {
	return time.Duration(i.Microseconds)*time.Microsecond + time.Duration(i.Days)*24*time.Hour
}
