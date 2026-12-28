package concurrency

import (
	"cmp"
	"time"

	"github.com/hatchet-dev/hatchet/pkg/scheduling/dheap"
)

// timeoutEntry is the timeout queue's element: just the key (taskId) and the schedule timeout it is
// ordered by. The full slot lives in the live map, so the timeout heap stays small.
type timeoutEntry struct {
	taskId      int64
	timeoutAtMs int64
}

// inMemorySlotIndex indexes concurrency slots: live holds each task's slot, and the heaps order
// them. A slot leaves live at once and its heap entries lazily: an entry counts only while live
// holds that same slot for its task, so a deleted or replaced slot's entries are dropped when they
// reach the top, or when the heap is rebuilt because they outnumber the live ones. The heaps never
// tell the map where an entry moved, so a sift touches only the heap's own memory.
// begin opens an undo scope: rollback reverses every write made since, and commit discards the log.
// A nil *inMemorySlotIndex is an empty index for everything but insert and the undo log.
// important: inMemorySlotIndex is NOT concurrency safe; callers must ensure appropriate synchronization.
type inMemorySlotIndex struct {
	priorityQueue dheap.Heap[slot]

	// timedOutQueue orders the slots by schedule timeout; only when trackTimeouts
	timedOutQueue dheap.Heap[timeoutEntry]
	trackTimeouts bool

	live map[int64]slot

	// journal is the undo log of membership changes made since begin, while recording
	journal   []undoEntry[slot]
	recording bool
}

// undoEntry records a single membership change so it can be reversed. added=true means a value was
// inserted (undo: remove it); added=false means a value was removed (undo: re-insert it).
type undoEntry[T any] struct {
	value T
	added bool
}

// priorityCompare is the default slot ordering, shared by GROUP_ROUND_ROBIN and CANCEL_NEWEST:
// higher priority first, then earlier taskInsertedAt, then lower taskId ("smaller" = should run).
// Among equal-priority slots it keeps the OLDEST, which is what GROUP_ROUND_ROBIN (fill oldest
// first) and CANCEL_NEWEST (keep oldest, cancel the newest) both want. It is a total order (taskId
// is unique per slot), so it is tie-free.
func priorityCompare(a, b slot) int {
	if a.priority != b.priority {
		return cmp.Compare(b.priority, a.priority)
	}
	if a.taskInsertedAtNs != b.taskInsertedAtNs {
		return cmp.Compare(a.taskInsertedAtNs, b.taskInsertedAtNs)
	}
	return cmp.Compare(a.taskId, b.taskId)
}

// cancelQueuedExceptCompare is the ordering shared by CANCEL_QUEUED_EXCEPT_NEWEST and CANCEL_QUEUED_EXCEPT_OLDEST. It does not consider priority,
// but only the inserted time, and if that matches, then the ordering of the task ids.
func cancelQueuedExceptCompare(a, b slot) int {
	if a.taskInsertedAtNs != b.taskInsertedAtNs {
		return cmp.Compare(a.taskInsertedAtNs, b.taskInsertedAtNs)
	}
	return cmp.Compare(a.taskId, b.taskId)
}

// cancelInProgressCompare is priorityCompare with the recency tiebreak reversed: higher priority
// first, then LATER taskInsertedAt, then HIGHER taskId. Among equal-priority slots it keeps the
// NEWEST, matching the legacy runCancelInProgress SQL (ORDER BY sort_id DESC) - CANCEL_IN_PROGRESS
// keeps the most-recently-created runs and cancels older ones, including running tasks. Priority
// stays primary (a higher-priority arrival still preempts), consistent with the in-memory
// priority-aware design. It is a total order, so it is tie-free.
func cancelInProgressCompare(a, b slot) int {
	if a.priority != b.priority {
		return cmp.Compare(b.priority, a.priority)
	}
	if a.taskInsertedAtNs != b.taskInsertedAtNs {
		return cmp.Compare(b.taskInsertedAtNs, a.taskInsertedAtNs)
	}
	return cmp.Compare(b.taskId, a.taskId)
}

// reverseCompare flips a comparator's order while preserving ties, so an index built with it pops
// the worst element (under the original order) first.
func reverseCompare(c func(a, b slot) int) func(a, b slot) int {
	return func(a, b slot) int { return c(b, a) }
}

// slotOrder is how an index orders its slots: by compare, in heaps of the given arity (dheap).
type slotOrder struct {
	compare func(a, b slot) int
	arity   int
}

// newInMemorySlotIndex builds an index ordered by priorityCompare in heaps of the default arity.
// Use newSlotIndex to supply a different ordering (e.g. the reversed comparator for a running index).
func newInMemorySlotIndex(trackTimeouts bool) *inMemorySlotIndex {
	return newSlotIndex(trackTimeouts, slotOrder{compare: priorityCompare})
}

func newSlotIndex(trackTimeouts bool, order slotOrder) *inMemorySlotIndex {
	q := &inMemorySlotIndex{
		priorityQueue: dheap.New(order.arity, order.compare, nil),
		trackTimeouts: trackTimeouts,
		live:          make(map[int64]slot),
	}

	if trackTimeouts {
		q.timedOutQueue = dheap.New(order.arity, timedOutCompare, nil)
	}

	return q
}

// timedOutCompare orders the timeout queue: earliest timeout first, then lower taskId.
func timedOutCompare(a, b timeoutEntry) int {
	if a.timeoutAtMs != b.timeoutAtMs {
		return cmp.Compare(a.timeoutAtMs, b.timeoutAtMs)
	}
	return cmp.Compare(a.taskId, b.taskId)
}

// insert adds the slot, replacing the task's slot if it had one (e.g. a retry).
func (q *inMemorySlotIndex) insert(s slot) {
	old, ok := q.live[s.taskId]

	if ok && old == s {
		return
	}

	q.live[s.taskId] = s
	q.push(s)

	if ok {
		q.record(old, false)
		q.compact()
	}

	q.record(s, true)
}

func (q *inMemorySlotIndex) push(s slot) {
	q.priorityQueue.Push(s)

	if q.trackTimeouts {
		q.timedOutQueue.Push(timeoutEntry{taskId: s.taskId, timeoutAtMs: s.scheduleTimeoutAtMs})
	}
}

func (q *inMemorySlotIndex) record(s slot, added bool) {
	if q.recording {
		q.journal = append(q.journal, undoEntry[slot]{value: s, added: added})
	}
}

// remove takes the task's live slot out; its heap entries go stale.
func (q *inMemorySlotIndex) remove(s slot) {
	delete(q.live, s.taskId)
	q.record(s, false)
	q.compact()
}

func (q *inMemorySlotIndex) delete(taskId int64) (slot, bool) {
	if q == nil {
		return slot{}, false
	}

	s, ok := q.live[taskId]

	if ok {
		q.remove(s)
	}

	return s, ok
}

func (q *inMemorySlotIndex) get(taskId int64) (slot, bool) {
	if q == nil {
		return slot{}, false
	}

	s, ok := q.live[taskId]

	return s, ok
}

// isLive: the entry is the task's current slot. Two entries of one task that are equal are one
// slot, and whichever is reached first takes it out of live.
func (q *inMemorySlotIndex) isLive(s slot) bool {
	cur, ok := q.live[s.taskId]

	return ok && cur == s
}

// top drops the stale entries at the top of the priority queue and returns the first live one.
func (q *inMemorySlotIndex) top() (slot, bool) {
	for {
		s, ok := q.priorityQueue.Peek()

		if !ok || q.isLive(s) {
			return s, ok
		}

		q.priorityQueue.Pop()
	}
}

func (q *inMemorySlotIndex) popTimedOut(now time.Time) []slot {
	if q == nil || !q.trackTimeouts {
		return nil
	}

	nowMs := now.UnixMilli()

	var timedOut []slot

	for {
		e, ok := q.timedOutQueue.Peek()

		if !ok {
			break
		}

		s, live := q.live[e.taskId]

		if !live || s.scheduleTimeoutAtMs != e.timeoutAtMs {
			q.timedOutQueue.Pop()
			continue
		}

		if e.timeoutAtMs > nowMs {
			break
		}

		q.timedOutQueue.Pop()
		timedOut = append(timedOut, s)
		q.remove(s)
	}

	return timedOut
}

// pop removes and returns the n smallest slots, in ascending order; fewer if the index holds fewer.
func (q *inMemorySlotIndex) pop(n int) []slot {
	if q == nil || n <= 0 {
		return nil
	}

	popped := make([]slot, 0, min(n, q.len()))

	for len(popped) < n {
		s, ok := q.top()

		if !ok {
			break
		}

		q.priorityQueue.Pop()
		popped = append(popped, s)
		q.remove(s)
	}

	return popped
}

// peek returns the slot at the head of the index (the smallest under its comparator) without
// removing it; ok is false if the index is empty.
func (q *inMemorySlotIndex) peek() (slot, bool) {
	if q == nil {
		return slot{}, false
	}

	return q.top()
}

func (q *inMemorySlotIndex) len() int {
	if q == nil {
		return 0
	}

	return len(q.live)
}

// compact rebuilds a heap once its stale entries outnumber the live ones, which bounds both heaps
// at about twice the live slots. A rebuild is linear, so it costs O(1) per removal over time.
func (q *inMemorySlotIndex) compact() {
	const slack = 32

	if q.priorityQueue.Len() > 2*len(q.live)+slack {
		vs := make([]slot, 0, len(q.live))

		for _, s := range q.live {
			vs = append(vs, s)
		}

		q.priorityQueue.Init(vs)
	}

	if q.trackTimeouts && q.timedOutQueue.Len() > 2*len(q.live)+slack {
		es := make([]timeoutEntry, 0, len(q.live))

		for _, s := range q.live {
			es = append(es, timeoutEntry{taskId: s.taskId, timeoutAtMs: s.scheduleTimeoutAtMs})
		}

		q.timedOutQueue.Init(es)
	}
}

// begin opens an undo scope. Writes from here on record their inverse until commit (discard the
// log) or rollback (apply it). Outside a scope writes record nothing.
func (q *inMemorySlotIndex) begin() {
	q.journal = q.journal[:0]
	q.recording = true
}

// commit closes the undo scope and discards the journal. Releasing the journal keeps one large
// batch from pinning its capacity for the life of the index.
func (q *inMemorySlotIndex) commit() {
	q.journal = nil
	q.recording = false
}

// rollback closes the undo scope and reverses every recorded change in LIFO order, restoring the
// slots the index held at begin. An undone insert leaves a stale entry; an undone removal pushes
// the slot again, next to a stale copy that is equal to it and so counts as the same slot.
func (q *inMemorySlotIndex) rollback() {
	q.recording = false

	for i := len(q.journal) - 1; i >= 0; i-- {
		e := q.journal[i]

		if e.added {
			if q.isLive(e.value) {
				delete(q.live, e.value.taskId)
			}
		} else {
			q.live[e.value.taskId] = e.value
			q.push(e.value)
		}
	}

	q.journal = nil
	q.compact()
}
