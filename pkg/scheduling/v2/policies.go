package v2

import (
	"cmp"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/enums"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/scheduling/v1/concurrency"
)

// Concurrency groups. A task is in line at its first group; each group that admits it puts it in
// line at the next, and it is admitted once its last group has. Its slot in every group is its
// TASK_CREATED event, so the order of the strategies follows the log alone.

func compareGroupKeys(a, b groupKey) int {
	return cmp.Or(cmp.Compare(a.strategyID, b.strategyID), cmp.Compare(a.key, b.key))
}

func (t *task) slot() concurrency.Slot {
	return concurrency.Slot{TaskID: t.createdEventID, InsertedAt: createdAt(t.createdEventID), Priority: t.priority}
}

// createdAt stands in for a creation instant where the v1 strategies order by one.
func createdAt(createdEventID int64) time.Time {
	return time.Unix(0, createdEventID)
}

func (t *task) groupKey(position int) groupKey {
	c := t.concurrency[position]

	return groupKey{strategyID: c.StrategyID, key: c.Key}
}

// positionOf is where the group is among the task's: a shared strategy can sit at another position
// for another version.
func (t *task) positionOf(k groupKey) int {
	for i := range t.concurrency {
		if t.groupKey(i) == k {
			return i
		}
	}

	return len(t.concurrency) - 1
}

// heldSlots is what an assignment of the task holds, for its TASK_ASSIGNED.
func (t *task) heldSlots() []repov2.HeldSlot {
	if len(t.concurrency) == 0 {
		return nil
	}

	out := make([]repov2.HeldSlot, len(t.concurrency))

	for i, c := range t.concurrency {
		out[i] = repov2.HeldSlot{Key: c.Key, Position: int32(i)} //nolint:gosec
	}

	return out
}

func (s *scheduler) group(t *task, position int) *concurrency.Group {
	k := t.groupKey(position)
	g, ok := s.groups[k]

	if !ok {
		c := t.concurrency[position]
		g = concurrency.NewGroup(c.Key, enums.V1ConcurrencyStrategy(c.Strategy), c.MaxRuns, s.heapArity)
		s.groups[k] = g
	}

	return g
}

// track makes the task findable by its slot and has its groups observe its max runs.
func (s *scheduler) track(t *task) {
	if len(t.concurrency) == 0 {
		return
	}

	s.bySlot[t.createdEventID] = t

	for i, c := range t.concurrency {
		s.group(t, i).ObserveMaxRuns(c.MaxRuns, createdAt(t.createdEventID))
	}
}

// queueSlots puts a queued task in line at its first group.
func (s *scheduler) queueSlots(t *task) {
	if len(t.concurrency) == 0 {
		return
	}

	s.dropSlots(t)
	s.group(t, 0).Enqueue(t.slot())
}

// holdSlots: an assigned task, or one with an assignment pending, holds a slot of every group.
func (s *scheduler) holdSlots(t *task) {
	for i := range t.concurrency {
		s.group(t, i).AddRunning(t.slot())
	}
}

func (s *scheduler) dropSlots(t *task) {
	for i := range t.concurrency {
		if g, ok := s.groups[t.groupKey(i)]; ok {
			g.Remove(t.createdEventID)
		}
	}
}

// admit runs the strategies of every group with a task in line, in rounds; a round decides its
// groups in key order, so the outcome is the state's alone.
func (s *scheduler) admit(now time.Time) admission {
	a := admission{admitted: make(map[*task]bool), byAction: make(map[string][]*task)}

	waiting := make(map[groupKey]bool)

	for k, g := range s.groups {
		if g.Queued() > 0 {
			waiting[k] = true
		}
	}

	for len(waiting) > 0 {
		next := make(map[groupKey]bool)

		for _, k := range slices.SortedFunc(maps.Keys(waiting), compareGroupKeys) {
			fill, cancel, _ := s.groups[k].Decide(now)

			a.cancelled = append(a.cancelled, s.tasksIn(cancel)...)

			for _, t := range s.tasksIn(fill) {
				a.filled = append(a.filled, t)

				if after, ok := s.lineUpAfter(t, k); ok {
					next[after] = true
				} else {
					a.admitted[t] = true
					a.byAction[t.actionID] = append(a.byAction[t.actionID], t)
				}
			}
		}

		waiting = next
	}

	return a
}

// allows: the task has no concurrency strategy, or every group of its admitted it.
func (a admission) allows(t *task) bool {
	return len(t.concurrency) == 0 || a.admitted[t]
}

func (s *scheduler) tasksIn(slots []concurrency.Slot) []*task {
	out := make([]*task, 0, len(slots))

	for _, sl := range slots {
		if t, ok := s.bySlot[sl.TaskID]; ok {
			out = append(out, t)
		}
	}

	return out
}

// lineUpAfter puts the task in line at its group after k, unless k is its last.
func (s *scheduler) lineUpAfter(t *task, k groupKey) (groupKey, bool) {
	next := t.positionOf(k) + 1

	if next == len(t.concurrency) {
		return groupKey{}, false
	}

	s.group(t, next).Enqueue(t.slot())

	return t.groupKey(next), true
}

// giveBack returns the slots the pass filled for tasks it did not assign: they wait at their
// first group again, as though the pass had not run.
func (s *scheduler) giveBack(a admission) {
	for _, t := range a.filled {
		if t.pending == pendingNone && t.state == taskQueued {
			s.queueSlots(t)
		}
	}

	maps.DeleteFunc(s.groups, func(_ groupKey, g *concurrency.Group) bool { return g.Empty() })
}

// cancelTurnedAway cancels the tasks the strategies turned away, each once however many of its
// groups did.
func (s *scheduler) cancelTurnedAway(a admission, d *decisions) {
	for _, t := range a.cancelled {
		if t.pending != pendingCancel {
			d.Cancels = append(d.Cancels, s.cancel(t, CancelReasonConcurrencyLimit))
		}
	}
}

// cancel decides to cancel the task. It leaves its groups and queue now; a worker running it keeps
// its slot until the task's final event.
func (s *scheduler) cancel(t *task, reason string) repov2.Cancel {
	// the cancel replaces an assignment not read back yet
	if t.pending == pendingAssign {
		s.unreserve(t)
	}

	s.dropSlots(t)
	s.dequeue(t)
	s.markPending(t, pendingCancel)

	c := repov2.Cancel{TaskID: t.id, Attempt: t.attempt, IsDurable: t.durable(), Waiter: t.waiter, Reason: reason}

	if t.state == taskAssigned {
		c.WorkerID, c.ProcessID = t.workerID, t.processID
	}

	return c
}

// uncancel puts a task whose cancel was not carried out back in its groups.
func (s *scheduler) uncancel(t *task) {
	if t.state == taskQueued {
		s.enqueue(t)
	} else {
		s.holdSlots(t)
	}
}

// Rate limits. A key counts the units the log says were admitted into its current window, plus
// the units of the assignments decided and not read back yet.

func (s *scheduler) rateLimit(key string) *rateLimit {
	rl, ok := s.rateLimits[key]

	if !ok {
		rl = &rateLimit{pending: make(map[uuid.UUID]repov2.AdmittedUnits), pendingWindows: make(map[int64]*pendingWindow)}
		s.rateLimits[key] = rl
	}

	return rl
}

// define sets the limit unless an event newer than eventID set it.
func (rl *rateLimit) define(eventID int64, limit int32, window time.Duration) {
	if rl.defined && eventID <= rl.definedBy {
		return
	}

	rl.limit, rl.window, rl.defined, rl.definedBy = limit, window, true, eventID
}

// defineRateLimits applies the limits a task defines: they hold for every task.
func (s *scheduler) defineRateLimits(eventID int64, limits []repov2.TaskRateLimit) {
	for _, l := range limits {
		if l.Limit != nil {
			s.rateLimit(l.Key).define(eventID, *l.Limit, l.Window)
		}
	}
}

// countAdmitted counts the units an assignment read back admitted: a later window starts over, an
// earlier one is over already.
func (s *scheduler) countAdmitted(units []repov2.AdmittedUnits) {
	for _, u := range units {
		rl := s.rateLimit(u.Key)

		switch {
		case u.WindowStart.After(rl.windowStart):
			rl.windowStart, rl.value = u.WindowStart, u.Units
		case u.WindowStart.Equal(rl.windowStart):
			rl.value += u.Units
		}
	}
}

// current is the window an admission at now falls in, and the units counted in it so far. A
// window that has run its length is over, and the next starts at now.
func (rl *rateLimit) current(now time.Time) (start time.Time, used int32) {
	start = rl.windowStart

	if rl.latest != nil {
		start = latest(start, rl.latest.start)
	}

	if !now.Before(start.Add(rl.window)) {
		return now, 0
	}

	if start.Equal(rl.windowStart) {
		used = rl.value
	}

	if pw, ok := rl.pendingWindows[start.UnixNano()]; ok {
		used += pw.units
	}

	return start, used
}

func (rl *rateLimit) addPending(taskID uuid.UUID, u repov2.AdmittedUnits) {
	rl.pending[taskID] = u

	pw, ok := rl.pendingWindows[u.WindowStart.UnixNano()]

	if !ok {
		pw = &pendingWindow{start: u.WindowStart}
		rl.pendingWindows[u.WindowStart.UnixNano()] = pw
	}

	pw.units += u.Units
	pw.tasks++

	if rl.latest == nil || pw.start.After(rl.latest.start) {
		rl.latest = pw
	}
}

func (rl *rateLimit) dropPending(taskID uuid.UUID) {
	u, ok := rl.pending[taskID]

	if !ok {
		return
	}

	delete(rl.pending, taskID)

	pw := rl.pendingWindows[u.WindowStart.UnixNano()]

	pw.units -= u.Units

	if pw.tasks--; pw.tasks > 0 {
		return
	}

	delete(rl.pendingWindows, u.WindowStart.UnixNano())

	if rl.latest != pw {
		return
	}

	rl.latest = nil

	for _, other := range rl.pendingWindows {
		if rl.latest == nil || other.start.After(rl.latest.start) {
			rl.latest = other
		}
	}
}

// rateLimited: a key of the task has no room for its units at now. until is when it could, zero
// for a key nobody has defined.
func (s *scheduler) rateLimited(t *task, now time.Time) (until time.Time, limited bool) {
	for _, l := range t.rateLimits {
		rl, ok := s.rateLimits[l.Key]

		if !ok || !rl.defined {
			return time.Time{}, true
		}

		if now.Before(rl.pausedUntil) {
			return rl.pausedUntil, true
		}

		if start, used := rl.current(now); used+l.Units > rl.limit {
			return start.Add(rl.window), true
		}
	}

	return time.Time{}, false
}

// consume takes the task's units in the windows current at now, pending until its assignment is
// read back.
func (s *scheduler) consume(t *task, now time.Time) []repov2.AdmittedUnits {
	if len(t.rateLimits) == 0 {
		return nil
	}

	out := make([]repov2.AdmittedUnits, 0, len(t.rateLimits))

	for _, l := range t.rateLimits {
		rl := s.rateLimits[l.Key]
		start, _ := rl.current(now)
		u := repov2.AdmittedUnits{Key: l.Key, Units: l.Units, WindowStart: start}

		rl.addPending(t.id, u)
		out = append(out, u)
	}

	return out
}

func (s *scheduler) unconsume(t *task) {
	for _, l := range t.rateLimits {
		if rl, ok := s.rateLimits[l.Key]; ok {
			rl.dropPending(t.id)
		}
	}
}
