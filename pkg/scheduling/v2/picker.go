package v2

import (
	"strconv"
	"strings"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// The picker gives a task that is not sticky the worker pick would scan for, from a heap per
// demand: O(log workers) a decision instead of O(workers). The heaps are lazy. A pass only takes
// slots, so a worker's recorded room is an upper bound, and the top is refreshed until it is exact
// before it is read; a top with no room is dropped, since no later task of the demand finds room
// there either. A sticky task ranks its desired worker on its own, so it is scanned for.

func newPicker(workers []*worker) *picker {
	return &picker{workers: workers, heaps: make(map[demand]*workerHeap), openAt: make(map[string]int)}
}

// open: some worker that runs the action has a free slot of a type its queue needs. A pass only
// takes slots, so an action found closed stays closed for the rest of it.
func (p *picker) open(actionID string, slotTypes map[string]int) bool {
	if at, ok := p.openAt[actionID]; ok && at == p.taken {
		return true
	}

	for _, w := range p.workers {
		if _, runs := w.actions[actionID]; !runs {
			continue
		}

		for slotType := range slotTypes {
			if w.free(slotType) > 0 {
				p.openAt[actionID] = p.taken
				return true
			}
		}
	}

	return false
}

func (p *picker) pick(t *task) *worker {
	if t.affinity.sticky != "" && t.affinity.sticky != sqlcv2.V2StickyStrategyNONE {
		return pick(p.workers, t)
	}

	d := demand{actionID: t.actionID, slotType: t.slotType, labels: labelsKey(t.affinity)}
	h, ok := p.heaps[d]

	if !ok {
		h = newWorkerHeap(p.workers, d, t.affinity)
		p.heaps[d] = h
	}

	return h.top()
}

// labelsKey names a task's desired labels: tasks with the same key rank every worker the same.
func labelsKey(a affinity) string {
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
		b.WriteString(strconv.FormatBool(l.Required))
		b.WriteByte(0)
		b.WriteString(strconv.FormatInt(int64(l.Weight), 10))
		b.WriteByte(0)
	}

	return b.String()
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

// top is the worker of highest rank with a free slot, then the one with the most free, then the
// first in id order; nil when none has one.
func (h *workerHeap) top() *worker {
	for len(h.entries) > 0 {
		e := &h.entries[0]

		if room := e.w.free(h.slotType); room != e.room {
			e.room = room
			h.down(0)

			continue
		}

		if e.room > 0 {
			return e.w
		}

		last := len(h.entries) - 1
		h.entries[0] = h.entries[last]
		h.entries = h.entries[:last]
		h.down(0)
	}

	return nil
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
	for n := len(h.entries); ; {
		best := i

		for _, c := range []int{2*i + 1, 2*i + 2} {
			if c < n && h.less(c, best) {
				best = c
			}
		}

		if best == i {
			return
		}

		h.entries[i], h.entries[best] = h.entries[best], h.entries[i]
		i = best
	}
}
