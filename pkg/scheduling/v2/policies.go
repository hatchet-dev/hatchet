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

func (s *scheduler) group(t *task, position int) *concurrency.Group {
	c := t.concurrency[position]
	k := groupKey{strategyID: c.StrategyID, key: c.Key}

	g, ok := s.groups[k]

	if !ok {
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
		if g, ok := s.groups[groupKey{strategyID: t.concurrency[i].StrategyID, key: t.concurrency[i].Key}]; ok {
			g.Remove(t.createdEventID)
		}
	}
}

// admission is what the concurrency strategies decided in one pass.
type admission struct {
	// admitted are the queued tasks every group of theirs has a slot for
	admitted map[*task]bool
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
	a := admission{admitted: make(map[*task]bool)}

	// the groups with a task in line, and the tasks put in line by this pass
	waiting := s.groupsWithQueued()
	var lined []*task

	for len(waiting) > 0 {
		next := make(map[groupKey]bool)

		for _, k := range sortedKeys(waiting) {
			fill, cancel, _ := s.groups[k].Decide(now)

			for _, sl := range cancel {
				if t, ok := s.bySlot[sl.TaskID]; ok {
					a.cancelled = append(a.cancelled, t)
				}
			}

			for _, sl := range fill {
				t, ok := s.bySlot[sl.TaskID]

				if !ok {
					continue
				}

				a.filled = append(a.filled, t)

				// a shared strategy can sit at another position for another version
				at := t.positionOf(k)

				if at+1 == len(t.concurrency) {
					a.admitted[t] = true
					continue
				}

				nc := t.concurrency[at+1]
				s.group(t, at+1).Enqueue(t.slot())
				next[groupKey{strategyID: nc.StrategyID, key: nc.Key}] = true
				lined = append(lined, t)
			}
		}

		waiting = next
	}

	// a task left in line at a later group waits at its first one again; giveBack does that for
	// every task filled and not assigned
	for _, t := range lined {
		if !a.admitted[t] {
			a.filled = append(a.filled, t)
		}
	}

	return a
}

func (t *task) positionOf(k groupKey) int {
	for i, c := range t.concurrency {
		if c.StrategyID == k.strategyID && c.Key == k.key {
			return i
		}
	}

	return len(t.concurrency) - 1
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

// giveBack returns the slots a pass filled for tasks it did not assign: the task waits at its
// first group again, as though the pass had not run.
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

// cancel decides to cancel a task its strategy turned away. It leaves its groups and its queue
// now; a worker running it keeps its slot until the task's final event.
func (s *scheduler) cancel(t *task, now time.Time) repov2.Cancel {
	s.dropSlots(t)
	s.dequeue(t)
	t.pending = &pending{kind: pendingCancel, at: now}

	c := repov2.Cancel{
		TaskID:    t.id,
		Attempt:   t.attempt,
		IsDurable: t.slotType == repov2.SlotTypeDurable,
		Waiter:    t.waiter,
		Reason:    CancelReasonConcurrencyLimit,
	}

	if t.state == taskAssigned {
		c.WorkerID, c.ProcessID = t.workerID, t.processID
	}

	return c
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
	// pending are the units of the assignments not read back yet, by task
	pending map[uuid.UUID]repov2.AdmittedUnits
}

func (s *scheduler) rateLimit(key string) *rateLimit {
	rl, ok := s.rateLimits[key]

	if !ok {
		rl = &rateLimit{pending: make(map[uuid.UUID]repov2.AdmittedUnits)}
		s.rateLimits[key] = rl
	}

	return rl
}

func (rl *rateLimit) define(eventID int64, limit int32, window time.Duration) {
	if rl.defined && eventID <= rl.definedBy {
		return
	}

	rl.limit, rl.window, rl.defined, rl.definedBy = limit, window, true, eventID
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

	for _, u := range rl.pending {
		if u.WindowStart.After(start) {
			start = u.WindowStart
		}
	}

	if !now.Before(start.Add(rl.window)) {
		return now, 0
	}

	if start.Equal(rl.windowStart) {
		used = rl.value
	}

	for _, u := range rl.pending {
		if u.WindowStart.Equal(start) {
			used += u.Units
		}
	}

	return start, used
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

// consume takes the units of the task's rate limits if every key has room for them at now, and
// returns what it took; a key nobody has defined has no room. Otherwise it takes nothing and
// returns when the key that refused could have room again (zero for an undefined one).
func (s *scheduler) consume(t *task, now time.Time) ([]repov2.AdmittedUnits, time.Time, bool) {
	if len(t.rateLimits) == 0 {
		return nil, time.Time{}, true
	}

	out := make([]repov2.AdmittedUnits, 0, len(t.rateLimits))

	for _, l := range t.rateLimits {
		rl, ok := s.rateLimits[l.Key]

		if !ok || !rl.defined {
			return nil, time.Time{}, false
		}

		if now.Before(rl.pausedUntil) {
			return nil, rl.pausedUntil, false
		}

		start, used := rl.current(now)

		if used+l.Units > rl.limit {
			return nil, rl.blockedUntil(now), false
		}

		out = append(out, repov2.AdmittedUnits{Key: l.Key, Units: l.Units, WindowStart: start})
	}

	for _, u := range out {
		s.rateLimits[u.Key].pending[t.id] = u
	}

	return out, time.Time{}, true
}

// unconsume drops the units of an assignment that is no longer pending.
func (s *scheduler) unconsume(t *task) {
	for _, l := range t.rateLimits {
		if rl, ok := s.rateLimits[l.Key]; ok {
			delete(rl.pending, t.id)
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
