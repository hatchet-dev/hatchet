package concurrency

import (
	"math"
	"time"

	"github.com/hatchet-dev/hatchet/pkg/enums"
)

// Slot is a task's place in a Group.
type Slot struct {
	// TaskID is unique within the group's owner and orders tasks created at the same instant
	TaskID     int64
	InsertedAt time.Time
	Priority   int32
	// ScheduleTimeoutAt is when a queued slot is given up on; zero for never
	ScheduleTimeoutAt time.Time
}

// Group is one concurrency key of a strategy, held in memory by its owner, with no database or
// undo state: the strategies' ordering and decisions over slots the caller adds and removes.
type Group struct {
	sq     *subQueue
	decide decideFn
}

// NewGroup builds a group whose slots are kept in heaps of the given arity (dheap).
func NewGroup(key string, kind enums.V1ConcurrencyStrategy, maxRuns int32, heapArity int) *Group {
	return &Group{
		sq:     newSubQueue(key, maxRuns, &slotOrder{compare: comparatorForStrategy(kind), arity: heapArity}),
		decide: decideFor(kind),
	}
}

func (g *Group) Enqueue(s Slot) {
	g.sq.enqueue(s.slot())
}

// AddRunning holds a slot of the group for the task, wherever it was before.
func (g *Group) AddRunning(s Slot) {
	g.sq.queued.delete(s.TaskID)
	g.sq.addRunning(s.slot())
}

// Remove takes the task out of the group, running or queued.
func (g *Group) Remove(taskID int64) {
	if _, ok := g.sq.removeRunning(taskID); !ok {
		g.sq.queued.delete(taskID)
	}
}

// ObserveMaxRuns applies a task's evaluation of the limit: the newest task's value wins.
func (g *Group) ObserveMaxRuns(maxRuns int32, insertedAt time.Time) {
	g.sq.observeMaxRuns(maxRuns, insertedAt.UnixNano())
}

// Decide moves queued slots that may run into the running set and returns them, with the slots the
// strategy cancels (queued or running, all removed from the group) and the queued slots past
// their schedule timeout (removed too).
func (g *Group) Decide(now time.Time) (fill, cancel, timedOut []Slot) {
	timedOut = toSlots(g.sq.queued.popTimedOut(now))
	toFill, toCancel := g.decide(g.sq)

	if g.sq.queued.len() == 0 {
		g.sq.queued = nil
	}

	return toSlots(toFill), toSlots(toCancel), timedOut
}

func (g *Group) Running() int {
	return g.sq.running.len()
}

func (g *Group) Queued() int {
	return g.sq.queued.len()
}

func (g *Group) Empty() bool {
	return g.Running() == 0 && g.Queued() == 0
}

func (s Slot) slot() slot {
	timeoutAtMs := int64(math.MaxInt64)

	if !s.ScheduleTimeoutAt.IsZero() {
		timeoutAtMs = s.ScheduleTimeoutAt.UnixMilli()
	}

	return slot{
		taskId:              s.TaskID,
		taskInsertedAtNs:    s.InsertedAt.UnixNano(),
		scheduleTimeoutAtMs: timeoutAtMs,
		priority:            s.Priority,
	}
}

func toSlots(in []slot) []Slot {
	if len(in) == 0 {
		return nil
	}

	out := make([]Slot, len(in))

	for i, s := range in {
		out[i] = Slot{TaskID: s.taskId, InsertedAt: time.Unix(0, s.taskInsertedAtNs).UTC(), Priority: s.priority}

		if s.scheduleTimeoutAtMs != math.MaxInt64 {
			out[i].ScheduleTimeoutAt = time.UnixMilli(s.scheduleTimeoutAtMs).UTC()
		}
	}

	return out
}
