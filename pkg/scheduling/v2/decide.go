package v2

import (
	"bytes"
	"iter"
	"maps"
	"slices"
	"strconv"
	"strings"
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
// is found; a worker loaded UP on a process already dead (stale) is silent from the start and
// named as such.
func (s *scheduler) verdicts(now time.Time) []repov2.WorkerDown {
	var out []repov2.WorkerDown

	silent := func(w *worker) bool {
		return w.processID != uuid.Nil && w.downing == nil && w.silent(now, s.heartbeatTimeout)
	}

	for _, w := range inOrder(s.workers, silent) {
		w.downing = &pending{kind: pendingDown}
		reason := repov2.WorkerDownHeartbeatTimeout

		if w.stale {
			reason = repov2.WorkerDownProcessDead
		}

		out = append(out, repov2.WorkerDown{WorkerID: w.id, ProcessID: w.processID, Reason: reason, LastHeartbeatAt: w.lastHeartbeatAt})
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
		_, up := s.byID[t.workerID]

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
	w, up := s.byID[t.workerID]

	return !up || t.suspect || w.silent(now, s.heartbeatTimeout)
}

// assign gives queued tasks free slots. It also returns when a rate limit that turned a task away
// could have room again.
func (s *scheduler) assign(now time.Time, a admission) ([]repov2.Assignment, time.Time) {
	var out []repov2.Assignment
	var wakeAt time.Time

	workers := inOrder(s.workers, func(w *worker) bool { return s.reachable(w, now) })

	// no reachable worker has a free unit of any slot type: nothing can be assigned, and walking
	// the queued tasks would be O(backlog) for nothing. free is the units free over every type;
	// a task takes its own units off it
	var free int64

	for _, w := range workers {
		for slotType, n := range w.max {
			free += int64(max(n-w.used[slotType], 0))
		}
	}

	p := newPicker(workers)

	for t := range s.candidates(a) {
		if free <= 0 {
			break
		}

		if !a.allows(t) || s.held(t) {
			continue
		}

		// a task whose slots no worker has free stays queued; the ones behind it may fit elsewhere
		w, ok := p.pick(t)

		if !ok {
			continue
		}

		if until, limited := s.rateLimited(t, now); limited {
			wakeAt = earliest(wakeAt, until)
			continue
		}

		free -= units(t.slots)
		out = append(out, s.reserve(t, w, now))
	}

	return out, wakeAt
}

// picker finds the worker for each task of one pass, over the reachable workers in id order. A
// task of one slot type that is not sticky (nearly every task) is picked from a heap of the workers
// that run its action and that its labels allow, by its rank of them, then free units of the type,
// then id order: O(log workers) a decision instead of a scan of every worker, with the labels
// weighed once per worker per pass per label set. The heap is lazy: reservations only take units
// during a pass, so an entry's recorded room is an upper bound, and the top is refreshed until it
// is exact before it is read, which keeps the pick what the scan gives. Every other task (sticky,
// or of several slot types) is picked by the scan (pick).
type picker struct {
	workers []*worker
	heaps   map[demand]*workerHeap
	// once a task found no worker with its demand free, every later task with the same demand
	// finds none either in this pass
	exhausted map[demand]bool
	// exhaustedMulti is the same for demands of several slot types, by demandKey
	exhaustedMulti map[string]bool
}

// demand is a task's slot demand when it is of one slot type: its action, the type and the units,
// and the labels it wants of its worker (labelsKey), which decide the rank of each worker.
type demand struct {
	actionID  string
	slotType  string
	units     int32
	labelsKey string
}

func newPicker(workers []*worker) *picker {
	return &picker{workers: workers, heaps: make(map[demand]*workerHeap), exhausted: make(map[demand]bool)}
}

// unsticky: the task's affinity ranks workers by their labels alone, the same for every worker of
// a pass, so the rank can be computed once per worker.
func unsticky(t *task) bool {
	none := t.affinity.sticky == "" || t.affinity.sticky == sqlcv2.V2StickyStrategyNONE

	return none && t.affinity.desiredWorker == nil
}

// pick is the worker the task goes to, false for none.
func (p *picker) pick(t *task) (*worker, bool) {
	if !unsticky(t) {
		w := pick(p.workers, t)

		return w, w != nil
	}

	if len(t.slots) != 1 {
		key := demandKey(t.actionID, t.slots)

		if p.exhaustedMulti[key] {
			return nil, false
		}

		w := pick(p.workers, t)

		if w == nil {
			if p.exhaustedMulti == nil {
				p.exhaustedMulti = make(map[string]bool)
			}

			p.exhaustedMulti[key] = true
		}

		return w, w != nil
	}

	d := demandOf(t)

	if p.exhausted[d] {
		return nil, false
	}

	h, ok := p.heaps[d]

	if !ok {
		h = newWorkerHeap(p.workers, d, t.affinity)
		p.heaps[d] = h
	}

	w := h.top(d.units)

	if w == nil {
		p.exhausted[d] = true
	}

	return w, w != nil
}

func demandOf(t *task) demand {
	d := demand{actionID: t.actionID, labelsKey: t.affinity.labelsKey()}

	for slotType, units := range t.slots {
		d.slotType, d.units = slotType, units
	}

	return d
}

// labelsKey names the desired labels, for the picker's heaps: tasks with the same labels rank
// every worker the same. Empty for none.
func (a affinity) labelsKey() string {
	if len(a.labels) == 0 {
		return ""
	}

	var b strings.Builder

	for _, l := range a.labels {
		b.WriteString(l.Key)
		b.WriteByte(0)
		b.WriteString(l.Comparator)
		b.WriteByte(0)

		if l.StrValue != nil {
			b.WriteString(*l.StrValue)
		}

		b.WriteByte(0)

		if l.IntValue != nil {
			b.WriteString(strconv.FormatInt(int64(*l.IntValue), 10))
		}

		b.WriteByte(0)

		if l.Required {
			b.WriteByte(1)
		}

		b.WriteByte(0)
		b.WriteString(strconv.FormatInt(int64(l.Weight), 10))
		b.WriteByte(0)
	}

	return b.String()
}

// workerHeap is a max-heap of the workers that run an action and that a label set allows, by the
// rank the labels give them, then free units of one slot type, then position in id order.
type workerHeap struct {
	slotType string
	entries  []heapEntry
}

type heapEntry struct {
	w *worker
	// rank is the task's rank of the worker (affinity.rank); pos the worker's position in id
	// order; room the free units when last looked at
	rank int
	pos  int
	room int32
}

func newWorkerHeap(workers []*worker, d demand, a affinity) *workerHeap {
	h := &workerHeap{slotType: d.slotType}

	for i, w := range workers {
		if _, runs := w.actions[d.actionID]; !runs {
			continue
		}

		rank, ok := a.rank(w)

		if !ok {
			continue
		}

		h.entries = append(h.entries, heapEntry{w: w, rank: rank, pos: i, room: w.free(d.slotType)})
	}

	for i := len(h.entries)/2 - 1; i >= 0; i-- {
		h.down(i)
	}

	return h
}

func (h *workerHeap) less(i, j int) bool {
	a, b := h.entries[i], h.entries[j]

	if a.rank != b.rank {
		return a.rank > b.rank
	}

	if a.room != b.room {
		return a.room > b.room
	}

	return a.pos < b.pos
}

func (h *workerHeap) down(i int) {
	n := len(h.entries)

	for {
		l, r, best := 2*i+1, 2*i+2, i

		if l < n && h.less(l, best) {
			best = l
		}

		if r < n && h.less(r, best) {
			best = r
		}

		if best == i {
			return
		}

		h.entries[i], h.entries[best] = h.entries[best], h.entries[i]
		i = best
	}
}

// top is the highest ranked worker with the units free, then the one with the most free among
// them, nil when none has them free: the top's room is refreshed until it is exact, and a top
// without the units is dropped (it has them for no later task of this demand either, since units
// are only taken during a pass), so the answer is what a scan of every worker gives.
func (h *workerHeap) top(units int32) *worker {
	for len(h.entries) > 0 {
		e := &h.entries[0]
		room := e.w.free(h.slotType)

		if room != e.room {
			e.room = room
			h.down(0)

			continue
		}

		if room >= units {
			return e.w
		}

		last := len(h.entries) - 1
		h.entries[0] = h.entries[last]
		h.entries = h.entries[:last]
		h.down(0)
	}

	return nil
}

// demandKey names a task's slot demand for assign's exhausted set: its action, then its slot
// types with their units in type order.
func demandKey(actionID string, slots map[string]int32) string {
	var b strings.Builder
	b.WriteString(actionID)

	for _, slotType := range slices.Sorted(maps.Keys(slots)) {
		b.WriteByte(0)
		b.WriteString(slotType)
		b.WriteByte('=')
		b.WriteString(strconv.FormatInt(int64(slots[slotType]), 10))
	}

	return b.String()
}

// units is the units a task's slot demand sums to over its types.
func units(slots map[string]int32) int64 {
	var n int64

	for _, u := range slots {
		n += int64(u)
	}

	return n
}

// candidates yields the queued tasks a pass may assign, action by action in id order, each queue by
// priority then age. A queue whose every task is in a concurrency group yields the tasks the groups
// admitted, in that same order: none of the others can be assigned this pass, and walking them
// would be O(queued) for nothing. Any other queue is walked. A yielded task may leave its queue.
func (s *scheduler) candidates(a admission) iter.Seq[*task] {
	return func(yield func(*task) bool) {
		for _, actionID := range slices.Sorted(maps.Keys(s.queues)) {
			q, ok := s.queues[actionID]

			if !ok {
				continue
			}

			if s.plain[actionID] == 0 {
				admitted := a.byAction[actionID]
				slices.SortFunc(admitted, compareQueued)

				for _, t := range admitted {
					// left its queue since it was admitted (a strategy cancelled it)
					if t.elem == nil {
						continue
					}

					if !yield(t) {
						return
					}
				}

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

// compareQueued orders tasks as their queue does (queuedBefore).
func compareQueued(a, b *task) int {
	switch {
	case queuedBefore(a, b):
		return -1
	case queuedBefore(b, a):
		return 1
	}

	return 0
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
// the units it requests free of every slot type, then the one with the most free units over those
// types, the first in id order among equals. A worker the task ranks lower runs it only when no
// higher one has room, as in v1.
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
