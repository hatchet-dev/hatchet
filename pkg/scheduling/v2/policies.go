package v2

import (
	"cmp"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/enums"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/scheduling/v1/concurrency"
)

// CancelReasonConcurrencyLimit is the reason on the TASK_CANCELLED of a task its concurrency
// strategy turned away.
const CancelReasonConcurrencyLimit = "concurrency_limit"

// groupKey is one concurrency group: a key of a strategy.
type groupKey struct {
	strategyID string
	key        string
}

func groupKeyCompare(a, b groupKey) int {
	return cmp.Or(cmp.Compare(a.strategyID, b.strategyID), cmp.Compare(a.key, b.key))
}

// A task's slot in its groups is its TASK_CREATED event: the id is unique in the namespace and
// orders tasks by creation, the same way whichever events were read first.
func (t *task) slot() concurrency.Slot {
	return concurrency.Slot{TaskID: t.createdEventID, InsertedAt: createdAt(t.createdEventID), Priority: t.priority}
}

// createdAt stands in for a task's creation instant wherever the v1 strategies order by one: the
// TASK_CREATED id, so that order and the newest task's max runs follow the log alone.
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

func (s *scheduler) group(t *task, position int) *concurrency.Group {
	k := t.groupKey(position)

	g, ok := s.groups[k]

	if !ok {
		c := t.concurrency[position]
		g = concurrency.NewGroup(c.Key, enums.V1ConcurrencyStrategy(c.Strategy), c.MaxRuns)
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

// queueSlots puts a queued task in line at its first group; it reaches the next only once the
// one before admits it, within a pass.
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

// admission is what the concurrency strategies decided in one pass.
type admission struct {
	// admitted are the queued tasks every group of theirs has a slot for; byAction has the same
	// tasks by action, in the order they were admitted
	admitted map[*task]bool
	byAction map[string][]*task
	// filled are the tasks a group gave a slot this pass, admitted or not; the ones not assigned
	// give them back
	filled []*task
	// cancelled are the tasks a strategy turned away, queued or assigned
	cancelled []*task
}

// admit runs the strategies of every group with queued tasks, in rounds: a task a group admits is
// put in line at its next group for the next round, and is admitted once its last group has. The
// groups of a round are decided in key order, so the outcome is the state's alone.
func (s *scheduler) admit(now time.Time) admission {
	a := admission{admitted: make(map[*task]bool), byAction: make(map[string][]*task)}

	for waiting := s.groupsWithQueued(); len(waiting) > 0; {
		next := make(map[groupKey]bool)

		for _, k := range sortedKeys(waiting) {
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

// groupsWithQueued are the groups a task is in line at.
func (s *scheduler) groupsWithQueued() map[groupKey]bool {
	out := make(map[groupKey]bool)

	for k, g := range s.groups {
		if g.Queued() > 0 {
			out[k] = true
		}
	}

	return out
}

// giveBack returns the slots a pass filled for tasks it did not assign, including those still in
// line at a later group: the task waits at its first group again, as though the pass had not run.
func (s *scheduler) giveBack(a admission) {
	for _, t := range a.filled {
		if t.pending == nil && t.state == taskQueued {
			s.queueSlots(t)
		}
	}

	for k, g := range s.groups {
		if g.Empty() {
			delete(s.groups, k)
		}
	}
}

func sortedKeys(m map[groupKey]bool) []groupKey {
	keys := make([]groupKey, 0, len(m))

	for k := range m {
		keys = append(keys, k)
	}

	slices.SortFunc(keys, groupKeyCompare)

	return keys
}

// cancelAll decides to cancel the tasks the strategies turned away, each once however many of its
// groups did.
func (s *scheduler) cancelAll(tasks []*task, now time.Time) []repov2.Cancel {
	var out []repov2.Cancel

	for _, t := range tasks {
		if !t.pending.is(pendingCancel) {
			out = append(out, s.cancelFor(t, CancelReasonConcurrencyLimit))
		}
	}

	return out
}

// cancelFor decides to cancel a task for the reason. It leaves its groups and its queue now; a
// worker running it keeps its slot until the task's final event.
func (s *scheduler) cancelFor(t *task, reason string) repov2.Cancel {
	// the cancel takes the place of an assignment not read back, as if it had timed out
	if t.pending.is(pendingAssign) {
		s.unreserve(t)
	}

	s.dropSlots(t)
	s.dequeue(t)
	s.markPending(t, pendingCancel)

	c := repov2.Cancel{
		TaskID:    t.id,
		Attempt:   t.attempt,
		IsDurable: t.durable,
		Waiter:    t.waiter,
		Reason:    reason,
	}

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

// rateLimit is a key's limit and the window being counted, as the log last recorded them, with
// the units of the assignments decided and not read back yet.
type rateLimit struct {
	limit  int32
	window time.Duration
	// defined: a RATE_LIMIT_PUT, a task that defines the key's limit, or the snapshot set the limit
	defined bool
	// definedBy is the event that set the limit; an older one does not change it
	definedBy   int64
	windowStart time.Time
	value       int32
	pausedUntil time.Time
	// pending are the units of the assignments not read back yet, by task; pendingWindows sums
	// them by window start and latest is the window among them that started last, so that
	// current reads them in O(1) rather than over every pending assignment
	pending        map[uuid.UUID]repov2.AdmittedUnits
	pendingWindows map[int64]*pendingWindow
	latest         *pendingWindow
}

// pendingWindow is the units pending in one window.
type pendingWindow struct {
	start time.Time
	units int32
}

func (s *scheduler) rateLimit(key string) *rateLimit {
	rl, ok := s.rateLimits[key]

	if !ok {
		rl = &rateLimit{pending: make(map[uuid.UUID]repov2.AdmittedUnits), pendingWindows: make(map[int64]*pendingWindow)}
		s.rateLimits[key] = rl
	}

	return rl
}

// addPending counts an assignment's units as pending in its window.
func (rl *rateLimit) addPending(taskID uuid.UUID, u repov2.AdmittedUnits) {
	rl.pending[taskID] = u

	pw, ok := rl.pendingWindows[u.WindowStart.UnixNano()]

	if !ok {
		pw = &pendingWindow{start: u.WindowStart}
		rl.pendingWindows[u.WindowStart.UnixNano()] = pw
	}

	pw.units += u.Units

	if rl.latest == nil || pw.start.After(rl.latest.start) {
		rl.latest = pw
	}
}

// dropPending takes an assignment's units out of the pending count.
func (rl *rateLimit) dropPending(taskID uuid.UUID) {
	u, ok := rl.pending[taskID]

	if !ok {
		return
	}

	delete(rl.pending, taskID)

	pw := rl.pendingWindows[u.WindowStart.UnixNano()]
	pw.units -= u.Units

	if pw.units > 0 {
		return
	}

	delete(rl.pendingWindows, u.WindowStart.UnixNano())

	if rl.latest == pw {
		rl.latest = nil

		for _, other := range rl.pendingWindows {
			if rl.latest == nil || other.start.After(rl.latest.start) {
				rl.latest = other
			}
		}
	}
}

func (rl *rateLimit) define(eventID int64, limit int32, window time.Duration) {
	if rl.defined && eventID <= rl.definedBy {
		return
	}

	rl.limit, rl.window, rl.defined, rl.definedBy = limit, window, true, eventID
}

// defineRateLimits applies the limits a task defines: they hold for every task, the newest
// definition winning.
func (s *scheduler) defineRateLimits(eventID int64, limits []repov2.TaskRateLimit) {
	for _, l := range limits {
		if l.Limit != nil {
			s.rateLimit(l.Key).define(eventID, *l.Limit, l.Window)
		}
	}
}

// countAdmitted counts the units an assignment read back from the log admitted.
func (s *scheduler) countAdmitted(units []repov2.AdmittedUnits) {
	for _, u := range units {
		s.rateLimit(u.Key).admitted(u)
	}
}

// admitted counts units the log says were admitted into a window: a later window starts over, an
// earlier one is over already.
func (rl *rateLimit) admitted(u repov2.AdmittedUnits) {
	switch {
	case u.WindowStart.After(rl.windowStart):
		rl.windowStart, rl.value = u.WindowStart, u.Units
	case u.WindowStart.Equal(rl.windowStart):
		rl.value += u.Units
	}
}

// current is the window an admission at now falls in and the units counted in it so far. A window
// that has run its length is over, and the next one starts at now.
func (rl *rateLimit) current(now time.Time) (start time.Time, used int32) {
	start = rl.windowStart

	if rl.latest != nil && rl.latest.start.After(start) {
		start = rl.latest.start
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

func (rl *rateLimit) room(now time.Time, units int32) bool {
	if now.Before(rl.pausedUntil) {
		return false
	}

	_, used := rl.current(now)

	return used+units <= rl.limit
}

// blockedUntil is when the key could admit again, for a task it turned away: the end of the pause
// or of the window.
func (rl *rateLimit) blockedUntil(now time.Time) time.Time {
	if now.Before(rl.pausedUntil) {
		return rl.pausedUntil
	}

	start, _ := rl.current(now)

	return start.Add(rl.window)
}

// rateLimited: a key of the task's rate limits has no room for its units at now. until is when it
// could, zero for a key nobody has defined.
func (s *scheduler) rateLimited(t *task, now time.Time) (until time.Time, limited bool) {
	for _, l := range t.rateLimits {
		rl, ok := s.rateLimits[l.Key]

		if !ok || !rl.defined {
			return time.Time{}, true
		}

		if !rl.room(now, l.Units) {
			return rl.blockedUntil(now), true
		}
	}

	return time.Time{}, false
}

// consume takes the units of the task's rate limits in the windows current at now, pending until
// its assignment is read back.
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

// unconsume drops the units of an assignment that is no longer pending.
func (s *scheduler) unconsume(t *task) {
	for _, l := range t.rateLimits {
		if rl, ok := s.rateLimits[l.Key]; ok {
			rl.dropPending(t.id)
		}
	}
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
