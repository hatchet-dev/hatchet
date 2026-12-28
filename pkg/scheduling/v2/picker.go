package v2

import (
	"strconv"
	"strings"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	"github.com/hatchet-dev/hatchet/pkg/scheduling/dheap"
)

// The picker gives a task that is not sticky the worker pick would scan for, from a heap per
// demand: O(log workers) a decision instead of O(workers). The heaps are lazy. A pass only takes
// slots, so a worker's recorded room is an upper bound, and the top is refreshed until it is exact
// before it is read; a top with no room is dropped, since no later task of the demand finds room
// there either. A sticky task ranks its desired worker on its own, so it is scanned for.

func newPicker(workers []*worker, heapArity int) *picker {
	return &picker{workers: workers, heaps: make(map[demand]*workerHeap), openAt: make(map[string]int), heapArity: heapArity}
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
		h = newWorkerHeap(p.workers, d, t.affinity, p.heapArity)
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

func newWorkerHeap(workers []*worker, d demand, a affinity, heapArity int) *workerHeap {
	var entries []heapEntry

	for i, w := range workers {
		if _, runs := w.actions[d.actionID]; !runs {
			continue
		}

		rank, ok := a.rank(w)

		if !ok {
			continue
		}

		entries = append(entries, heapEntry{w: w, rank: rank, pos: int32(i), room: w.free(d.slotType)}) //nolint:gosec // a pass has far fewer workers
	}

	h := &workerHeap{slotType: d.slotType, entries: dheap.New(heapArity, compareHeapEntries, nil)}
	h.entries.Init(entries)

	return h
}

// top is the worker of highest rank with a free slot, then the one with the most free, then the
// first in id order; nil when none has one.
func (h *workerHeap) top() *worker {
	for h.entries.Len() > 0 {
		e := h.entries.At(0)

		if room := e.w.free(h.slotType); room != e.room {
			e.room = room
			h.entries.Set(0, e)

			continue
		}

		if e.room > 0 {
			return e.w
		}

		h.entries.Pop()
	}

	return nil
}

// compareHeapEntries branches on each field rather than calling cmp.Compare, which is not inlined
// here and is most of a pick's cost.
func compareHeapEntries(a, b heapEntry) int {
	switch {
	case a.rank != b.rank:
		return sign(a.rank < b.rank)
	case a.room != b.room:
		return sign(a.room < b.room)
	default:
		return sign(a.pos > b.pos)
	}
}

// sign is 1 when later is set, else -1.
func sign(later bool) int {
	if later {
		return 1
	}

	return -1
}
