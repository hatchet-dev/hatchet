// Package dheap is the schedulers' heap: a d-ary min-heap in one slice. A wider heap is shallower,
// so a sift moves an element through fewer levels but compares more children at each; the
// children of a node are adjacent, so they are read from the same cache lines. Which arity is
// fastest depends on the processor and the element, so it is a parameter.
package dheap

import "iter"

const (
	DefaultArity = 4
	MaxArity     = 16
)

// Heap orders values by compare, smallest first. moved, when set, is told each value's new
// position as it moves, and -1 when it leaves, so that callers can find values to remove or fix.
type Heap[T any] struct {
	items   []T
	compare func(a, b T) int
	moved   func(v T, i int)
	d       int32
}

// New builds an empty heap of arity d: below 2 is DefaultArity, above MaxArity is MaxArity.
func New[T any](d int, compare func(a, b T) int, moved func(v T, i int)) Heap[T] {
	if d < 2 {
		d = DefaultArity
	}

	return Heap[T]{compare: compare, moved: moved, d: int32(min(d, MaxArity))} //nolint:gosec // at most MaxArity
}

func (h *Heap[T]) Len() int { return len(h.items) }

// At is the value at position i; At(0) is the smallest.
func (h *Heap[T]) At(i int) T { return h.items[i] }

func (h *Heap[T]) Peek() (v T, ok bool) {
	if len(h.items) == 0 {
		return v, false
	}

	return h.items[0], true
}

func (h *Heap[T]) Push(v T) {
	h.items = append(h.items, v)

	if i := len(h.items) - 1; !h.up(i) {
		h.place(i, v)
	}
}

// PushMany adds the values and restores the order once, which is cheaper than pushing each when
// they are many.
func (h *Heap[T]) PushMany(vs iter.Seq[T]) {
	for v := range vs {
		h.items = append(h.items, v)
		h.place(len(h.items)-1, v)
	}

	h.heapify()
}

// Init makes the heap hold the values, which it then owns, in place of what it held.
func (h *Heap[T]) Init(vs []T) {
	h.items = vs

	for i, v := range vs {
		h.place(i, v)
	}

	h.heapify()
}

func (h *Heap[T]) heapify() {
	for i := (len(h.items) - 2) / int(h.d); i >= 0 && len(h.items) > 1; i-- {
		h.down(i)
	}
}

func (h *Heap[T]) Pop() T {
	return h.Remove(0)
}

// Remove takes out the value at position i.
func (h *Heap[T]) Remove(i int) T {
	v, n := h.items[i], len(h.items)-1
	last := h.items[n]

	var zero T
	h.items[n] = zero
	h.items = h.items[:n]

	if h.moved != nil {
		h.moved(v, -1)
	}

	if i != n {
		h.place(i, last)
		h.Fix(i)
	}

	return v
}

// Set replaces the value at position i and restores the order.
func (h *Heap[T]) Set(i int, v T) {
	h.place(i, v)
	h.Fix(i)
}

// Fix restores the order after the value at position i changed.
func (h *Heap[T]) Fix(i int) {
	if !h.down(i) {
		h.up(i)
	}
}

func (h *Heap[T]) place(i int, v T) {
	h.items[i] = v

	if h.moved != nil {
		h.moved(v, i)
	}
}

// up and down move the value through a hole: each level costs one write, not a swap's two, and
// the value is written once where it stops. Both report whether it moved.
func (h *Heap[T]) up(i int) bool {
	x, i0, d := h.items[i], i, int(h.d)

	for i > 0 {
		p := (i - 1) / d

		if h.compare(x, h.items[p]) >= 0 {
			break
		}

		h.place(i, h.items[p])
		i = p
	}

	if i == i0 {
		return false
	}

	h.place(i, x)

	return true
}

func (h *Heap[T]) down(i int) bool {
	items, d := h.items, int(h.d)
	x, i0 := items[i], i

	for {
		first := d*i + 1

		if first >= len(items) {
			break
		}

		kids := items[first:min(first+d, len(items))]
		best := 0

		for c := 1; c < len(kids); c++ {
			if h.compare(kids[c], kids[best]) < 0 {
				best = c
			}
		}

		if h.compare(kids[best], x) >= 0 {
			break
		}

		h.place(i, kids[best])
		i = first + best
	}

	if i == i0 {
		return false
	}

	h.place(i, x)

	return true
}

func (h *Heap[T]) Arity() int { return int(h.d) }
