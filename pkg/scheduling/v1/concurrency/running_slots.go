package concurrency

import (
	"cmp"
	"slices"
)

const maxSmallRunning = 64

// runningSlots holds a sub-queue's running slots. Most keys run a few slots, which are kept in a
// slice sorted by taskId: far smaller than a heap and a map. Once a key runs more than
// maxSmallRunning slots they move to a heap index ordered worst-first, so updates stay O(log n).
type runningSlots struct {
	small []slot
	large *inMemorySlotIndex
}

func (r *runningSlots) find(taskId int64) (int, bool) {
	return slices.BinarySearchFunc(r.small, taskId, func(s slot, id int64) int {
		return cmp.Compare(s.taskId, id)
	})
}

// insert adds s, replacing any slot with the same taskId. order is the strategy's slot ordering.
func (r *runningSlots) insert(s slot, order *slotOrder) {
	if r.large != nil {
		r.large.insert(s)
		return
	}

	i, found := r.find(s.taskId)

	switch {
	case found:
		r.small[i] = s
	case len(r.small) < maxSmallRunning:
		r.small = slices.Insert(r.small, i, s)
	default:
		r.large = newSlotIndex(false, slotOrder{compare: reverseCompare(order.compare), arity: order.arity})

		for _, existing := range r.small {
			r.large.insert(existing)
		}

		r.large.insert(s)
		r.small = nil
	}
}

func (r *runningSlots) delete(taskId int64) (slot, bool) {
	if r.large != nil {
		return r.large.delete(taskId)
	}

	i, found := r.find(taskId)
	if !found {
		return slot{}, false
	}

	s := r.small[i]
	r.small = slices.Delete(r.small, i, i+1)

	return s, true
}

func (r *runningSlots) get(taskId int64) (slot, bool) {
	if r.large != nil {
		return r.large.get(taskId)
	}

	i, found := r.find(taskId)
	if !found {
		return slot{}, false
	}

	return r.small[i], true
}

func (r *runningSlots) len() int {
	if r.large != nil {
		return r.large.len()
	}

	return len(r.small)
}

// worst returns the slot ranked last under compare; ok is false if there are no running slots.
func (r *runningSlots) worst(compare func(a, b slot) int) (s slot, ok bool) {
	if r.large != nil {
		return r.large.peek()
	}

	if len(r.small) == 0 {
		return slot{}, false
	}

	return slices.MaxFunc(r.small, compare), true
}
