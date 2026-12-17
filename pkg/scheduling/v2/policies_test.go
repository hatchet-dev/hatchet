package v2

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// The concurrency strategies and rate limits, driven by synthetic event logs: every test feeds the
// scheduler the rows a namespace's log would hold and checks the decisions of its passes.

type key struct {
	strategy string
	key      string
	kind     string
	maxRuns  int32
}

func gated(eventID int64, task uuid.UUID, keys ...key) repov2.EventRow {
	cs := make([]map[string]any, len(keys))

	for i, k := range keys {
		cs[i] = map[string]any{"strategy_id": k.strategy, "key": k.key, "strategy": k.kind, "max_runs": k.maxRuns}
	}

	return row(eventID, task, repov2.EventKindTaskCreated, map[string]any{"action_id": "a", "queue": "a", "priority": 1, "slots": map[string]int32{repov2.SlotTypeDefault: 1}, "concurrency": cs})
}

type use struct {
	key    string
	units  int32
	limit  *int32
	window time.Duration
}

func limited(eventID int64, task uuid.UUID, uses ...use) repov2.EventRow {
	ls := make([]map[string]any, len(uses))

	for i, u := range uses {
		ls[i] = map[string]any{"key": u.key, "units": u.units}

		if u.limit != nil {
			ls[i]["limit"], ls[i]["window"] = *u.limit, u.window
		}
	}

	return row(eventID, task, repov2.EventKindTaskCreated, map[string]any{"action_id": "a", "queue": "a", "priority": 1, "slots": map[string]int32{repov2.SlotTypeDefault: 1}, "rate_limits": ls})
}

// gatedAndLimited is a task in one concurrency group that consumes one rate limit.
func gatedAndLimited(eventID int64, task uuid.UUID, k key, u use) repov2.EventRow {
	return row(eventID, task, repov2.EventKindTaskCreated, map[string]any{
		"action_id": "a", "queue": "a", "priority": 1, "slots": map[string]int32{repov2.SlotTypeDefault: 1},
		"concurrency": []map[string]any{{"strategy_id": k.strategy, "key": k.key, "strategy": k.kind, "max_runs": k.maxRuns}},
		"rate_limits": []map[string]any{{"key": u.key, "units": u.units}},
	})
}

func completed(eventID int64, task uuid.UUID) repov2.EventRow {
	return row(eventID, task, repov2.EventKindTaskCompleted, map[string]any{})
}

func cancelled(eventID int64, task uuid.UUID) repov2.EventRow {
	return row(eventID, task, repov2.EventKindTaskCancelled, map[string]any{"reason": CancelReasonConcurrencyLimit})
}

func started(eventID int64, task uuid.UUID) repov2.EventRow {
	return row(eventID, task, repov2.EventKindTaskStarted, map[string]any{"attempt": 0, "at": t0})
}

// assignedWith is the TASK_ASSIGNED the writer appends for an assignment.
func assignedWith(eventID int64, a repov2.Assignment, at time.Time) repov2.EventRow {
	return row(eventID, a.TaskID, repov2.EventKindTaskAssigned, map[string]any{
		"worker_id": a.WorkerID, "process_id": a.ProcessID, "attempt": a.Attempt, "at": at,
		"concurrency_held": a.ConcurrencyHeld, "rate_limits": a.RateLimits,
	})
}

func ratePut(eventID int64, k string, limit int32, window time.Duration) repov2.EventRow {
	return row(eventID, id(9, int(eventID)), repov2.EventKindRateLimitPut, map[string]any{"key": k, "limit": limit, "window": window})
}

func ratePaused(eventID int64, k string, until time.Time) repov2.EventRow {
	return row(eventID, id(9, int(eventID)), repov2.EventKindRateLimitPaused, map[string]any{"key": k, "paused_until": until})
}

func assignedTasks(d decisions) []uuid.UUID {
	out := make([]uuid.UUID, len(d.Assignments))

	for i, a := range d.Assignments {
		out[i] = a.TaskID
	}

	return out
}

func cancelledTasks(d decisions) []uuid.UUID {
	out := make([]uuid.UUID, len(d.Cancels))

	for i, c := range d.Cancels {
		out[i] = c.TaskID
	}

	return out
}

func ptr[T any](v T) *T { return &v }

// a scheduler with one worker of plenty of slots for action "a"
func withWorker() *scheduler {
	s := newTestScheduler()
	s.apply(workerUp(1, workerID(1), 100, "a"))

	return s
}

func TestRoundRobinRunsMaxRunsPerKeyOldestFirst(t *testing.T) {
	s := withWorker()
	rr := key{strategy: "s", key: "k", kind: "GROUP_ROUND_ROBIN", maxRuns: 1}
	other := key{strategy: "s", key: "other", kind: "GROUP_ROUND_ROBIN", maxRuns: 1}

	s.apply(gated(10, taskID(1), rr))
	s.apply(gated(11, taskID(2), rr))
	s.apply(gated(12, taskID(3), other))

	d := s.pass(t0)
	require.ElementsMatch(t, []uuid.UUID{taskID(1), taskID(3)}, assignedTasks(d))
	require.Equal(t, []repov2.HeldSlot{{Key: "k", Position: 0}}, d.Assignments[slicesIndex(assignedTasks(d), taskID(1))].ConcurrencyHeld)

	// while the assignment is pending the slot stays taken, and once its event is read too
	require.Empty(t, s.pass(t0).Assignments)

	for i, a := range d.Assignments {
		s.apply(assignedWith(int64(20+i), a, t0))
	}

	require.Empty(t, s.pass(t0).Assignments)

	s.apply(completed(30, taskID(1)))
	require.Equal(t, []uuid.UUID{taskID(2)}, assignedTasks(s.pass(t0)))
}

func slicesIndex(ids []uuid.UUID, want uuid.UUID) int {
	for i, id := range ids {
		if id == want {
			return i
		}
	}

	return -1
}

func TestCancelNewestTurnsAwayArrivalsAtCapacity(t *testing.T) {
	s := withWorker()
	k := key{strategy: "s", key: "k", kind: "CANCEL_NEWEST", maxRuns: 1}

	s.apply(gated(10, taskID(1), k))
	d := s.pass(t0)
	s.apply(assignedWith(11, d.Assignments[0], t0))

	s.apply(gated(12, taskID(2), k))
	d = s.pass(t0)
	require.Empty(t, d.Assignments)
	require.Equal(t, []uuid.UUID{taskID(2)}, cancelledTasks(d))
	require.Equal(t, uuid.Nil, d.Cancels[0].ProcessID, "a queued task has no worker to tell")
	require.Equal(t, CancelReasonConcurrencyLimit, d.Cancels[0].Reason)

	// while the cancel is pending nothing is decided on the task again
	require.Empty(t, s.pass(t0).Cancels)

	s.apply(cancelled(13, taskID(2)))
	require.NotContains(t, s.tasks, taskID(2))
}

func TestCancelInProgressCancelsTheRunningTaskForTheNewest(t *testing.T) {
	s := withWorker()
	k := key{strategy: "s", key: "k", kind: "CANCEL_IN_PROGRESS", maxRuns: 1}

	s.apply(gated(10, taskID(1), k))
	d := s.pass(t0)
	s.apply(assignedWith(11, d.Assignments[0], t0))
	s.apply(started(12, taskID(1)))

	s.apply(gated(13, taskID(2), k))
	d = s.pass(t0)
	require.Equal(t, []uuid.UUID{taskID(1)}, cancelledTasks(d))
	require.Equal(t, processA, d.Cancels[0].ProcessID, "the worker running it is told")
	require.Equal(t, workerID(1), d.Cancels[0].WorkerID)
	require.Equal(t, []uuid.UUID{taskID(2)}, assignedTasks(d))

	// the cancelled task keeps its worker slot until its final event
	require.Equal(t, int32(2), s.workers[workerID(1)].used[repov2.SlotTypeDefault])
	s.apply(cancelled(14, taskID(1)))
	require.Equal(t, int32(1), s.workers[workerID(1)].used[repov2.SlotTypeDefault])
}

func TestCancelQueuedExceptNewestKeepsTheNewestInLine(t *testing.T) {
	s := withWorker()
	k := key{strategy: "s", key: "k", kind: "CANCEL_QUEUED_EXCEPT_NEWEST", maxRuns: 1}

	s.apply(gated(10, taskID(1), k))
	d := s.pass(t0)
	s.apply(assignedWith(11, d.Assignments[0], t0))

	for i := 2; i <= 4; i++ {
		s.apply(gated(int64(10+i*2), taskID(i), k))
	}

	d = s.pass(t0)
	require.Empty(t, d.Assignments)
	require.ElementsMatch(t, []uuid.UUID{taskID(2), taskID(3)}, cancelledTasks(d))

	s.apply(completed(30, taskID(1)))
	require.Equal(t, []uuid.UUID{taskID(4)}, assignedTasks(s.pass(t0)))
}

func TestCancelQueuedExceptOldestKeepsTheOldestInLine(t *testing.T) {
	s := withWorker()
	k := key{strategy: "s", key: "k", kind: "CANCEL_QUEUED_EXCEPT_OLDEST", maxRuns: 1}

	s.apply(gated(10, taskID(1), k))
	d := s.pass(t0)
	s.apply(assignedWith(11, d.Assignments[0], t0))

	for i := 2; i <= 4; i++ {
		s.apply(gated(int64(10+i*2), taskID(i), k))
	}

	d = s.pass(t0)
	require.Empty(t, d.Assignments)
	require.ElementsMatch(t, []uuid.UUID{taskID(3), taskID(4)}, cancelledTasks(d))

	s.apply(completed(30, taskID(1)))
	require.Equal(t, []uuid.UUID{taskID(2)}, assignedTasks(s.pass(t0)))
}

func TestNewestTaskSetsTheGroupsMaxRuns(t *testing.T) {
	s := withWorker()

	s.apply(gated(10, taskID(1), key{strategy: "s", key: "k", kind: "GROUP_ROUND_ROBIN", maxRuns: 1}))
	s.apply(gated(11, taskID(2), key{strategy: "s", key: "k", kind: "GROUP_ROUND_ROBIN", maxRuns: 3}))
	s.apply(gated(12, taskID(3), key{strategy: "s", key: "k", kind: "GROUP_ROUND_ROBIN", maxRuns: 3}))

	require.Len(t, s.pass(t0).Assignments, 3)
}

func TestEveryGroupMustAdmitATask(t *testing.T) {
	s := withWorker()
	x := func(k string) key { return key{strategy: "first", key: k, kind: "GROUP_ROUND_ROBIN", maxRuns: 1} }
	y := func(k string) key { return key{strategy: "second", key: k, kind: "GROUP_ROUND_ROBIN", maxRuns: 1} }

	s.apply(gated(10, taskID(1), x("a"), y("shared")))
	d := s.pass(t0)
	require.Equal(t, []uuid.UUID{taskID(1)}, assignedTasks(d))
	require.Len(t, d.Assignments[0].ConcurrencyHeld, 2)
	s.apply(assignedWith(11, d.Assignments[0], t0))

	// its first group has room, its second does not: it waits at the first, holding nothing
	s.apply(gated(12, taskID(2), x("b"), y("shared")))
	require.Empty(t, s.pass(t0).Assignments)
	require.Equal(t, 0, s.groups[groupKey{"first", "b"}].Running())
	require.Equal(t, 1, s.groups[groupKey{"first", "b"}].Queued())
	require.Zero(t, s.groups[groupKey{"second", "shared"}].Queued())

	s.apply(completed(13, taskID(1)))
	require.Equal(t, []uuid.UUID{taskID(2)}, assignedTasks(s.pass(t0)))
}

func TestAdmittedTaskWithNoFreeWorkerSlotWaitsInLine(t *testing.T) {
	s := newTestScheduler()
	k := key{strategy: "s", key: "k", kind: "GROUP_ROUND_ROBIN", maxRuns: 1}

	s.apply(gated(10, taskID(1), k))
	require.Empty(t, s.pass(t0).Assignments)
	require.Equal(t, 0, s.groups[groupKey{"s", "k"}].Running(), "a slot it could not use is given back")

	s.apply(workerUp(11, workerID(1), 1, "a"))
	require.Equal(t, []uuid.UUID{taskID(1)}, assignedTasks(s.pass(t0)))
}

func TestCancelNotWrittenPutsTheTaskBackInItsGroup(t *testing.T) {
	s := withWorker()
	k := key{strategy: "s", key: "k", kind: "CANCEL_NEWEST", maxRuns: 1}

	s.apply(gated(10, taskID(1), k))
	d := s.pass(t0)
	s.apply(assignedWith(11, d.Assignments[0], t0))
	s.apply(gated(12, taskID(2), k))
	require.Len(t, s.pass(t0).Cancels, 1)

	// the cancel wrote nothing; meanwhile the running task completed
	s.releaseUnwritten()
	s.apply(completed(13, taskID(1)))
	require.Equal(t, []uuid.UUID{taskID(2)}, assignedTasks(s.pass(t0)))
}

func TestCancelOfAPendingAssignmentGivesBackItsSlotAndUnits(t *testing.T) {
	s := withWorker()
	s.apply(ratePut(5, "rl", 10, time.Hour))

	k := key{strategy: "s", key: "k", kind: "CANCEL_IN_PROGRESS", maxRuns: 1}
	u := use{key: "rl", units: 1}

	// the first task's assignment is decided, and its write fails: nothing is read back
	s.apply(gatedAndLimited(10, taskID(1), k, u))
	first := s.pass(t0).Assignments[0]

	s.apply(gatedAndLimited(11, taskID(2), k, u))
	d := s.pass(t0)
	require.Equal(t, []uuid.UUID{taskID(1)}, cancelledTasks(d))
	require.Equal(t, []uuid.UUID{taskID(2)}, assignedTasks(d))

	// only the second task's assignment holds a worker slot and units
	require.Equal(t, int32(1), s.workers[workerID(1)].used[repov2.SlotTypeDefault])
	_, used := s.rateLimits["rl"].current(t0)
	require.Equal(t, int32(1), used)

	// the first assignment was written after all: its event counts its unit once, in the same window
	s.apply(assignedWith(20, first, t0))
	_, used = s.rateLimits["rl"].current(t0)
	require.Equal(t, int32(2), used)
}

func TestAssignmentNotWrittenGivesItsSlotBack(t *testing.T) {
	s := withWorker()
	k := key{strategy: "s", key: "k", kind: "GROUP_ROUND_ROBIN", maxRuns: 1}

	s.apply(gated(10, taskID(1), k))
	s.apply(gated(11, taskID(2), k))
	require.Equal(t, []uuid.UUID{taskID(1)}, assignedTasks(s.pass(t0)))

	// the oldest is decided on again, not the one behind it
	s.releaseUnwritten()
	require.Equal(t, []uuid.UUID{taskID(1)}, assignedTasks(s.pass(t0)))
}

func TestConcurrencyIsTheSameWhicheverOrderTheLogIsRead(t *testing.T) {
	k := key{strategy: "s", key: "k", kind: "CANCEL_IN_PROGRESS", maxRuns: 2}
	log := []repov2.EventRow{
		workerUp(1, workerID(1), 100, "a"),
		gated(10, taskID(1), k),
		gated(11, taskID(2), k),
		gated(12, taskID(3), k),
		gated(13, taskID(4), k),
	}

	inOrder := newTestScheduler()

	for _, r := range log {
		inOrder.apply(r)
	}

	// a wake-up delivered the later rows first, and the tail all of them again
	shuffled := newTestScheduler()

	for _, i := range []int{0, 4, 2, 1, 3, 0, 1, 2, 3, 4} {
		shuffled.apply(log[i])
	}

	a, b := inOrder.pass(t0), shuffled.pass(t0)
	require.Equal(t, assignedTasks(a), assignedTasks(b))
	require.Equal(t, cancelledTasks(a), cancelledTasks(b))
	require.ElementsMatch(t, []uuid.UUID{taskID(3), taskID(4)}, assignedTasks(a))
	require.ElementsMatch(t, []uuid.UUID{taskID(1), taskID(2)}, cancelledTasks(a))
}

func TestUndefinedRateLimitAdmitsNothing(t *testing.T) {
	s := withWorker()
	s.apply(limited(10, taskID(1), use{key: "rl", units: 1}))

	d := s.pass(t0)
	require.Empty(t, d.Assignments)
	require.True(t, d.wakeAt.IsZero())

	s.apply(ratePut(11, "rl", 1, time.Minute))
	require.Equal(t, []uuid.UUID{taskID(1)}, assignedTasks(s.pass(t0)))
}

func TestRateLimitCountsUnitsPerWindow(t *testing.T) {
	s := withWorker()
	s.apply(ratePut(5, "rl", 3, time.Minute))

	s.apply(limited(10, taskID(1), use{key: "rl", units: 2}))
	s.apply(limited(11, taskID(2), use{key: "rl", units: 1}))
	s.apply(limited(12, taskID(3), use{key: "rl", units: 1}))

	d := s.pass(t0)
	require.Equal(t, []uuid.UUID{taskID(1), taskID(2)}, assignedTasks(d))
	require.Equal(t, []repov2.AdmittedUnits{{Key: "rl", Units: 2, WindowStart: t0}}, d.Assignments[0].RateLimits)
	require.Equal(t, t0.Add(time.Minute), d.wakeAt)

	// pending units count as much as the ones read back
	require.Empty(t, s.pass(t0.Add(time.Second)).Assignments)

	for i, a := range d.Assignments {
		s.apply(assignedWith(int64(20+i), a, t0))
	}

	require.Empty(t, s.pass(t0.Add(30*time.Second)).Assignments)

	// the window has run its length: the next starts when it is first used
	d = s.pass(t0.Add(time.Minute))
	require.Equal(t, []uuid.UUID{taskID(3)}, assignedTasks(d))
	require.Equal(t, t0.Add(time.Minute), d.Assignments[0].RateLimits[0].WindowStart)
}

func TestRateLimitWindowStartedByAPendingAssignment(t *testing.T) {
	s := withWorker()
	s.apply(ratePut(5, "rl", 1, time.Minute))
	s.apply(limited(10, taskID(1), use{key: "rl", units: 1}))
	s.apply(limited(11, taskID(2), use{key: "rl", units: 1}))

	require.Len(t, s.pass(t0).Assignments, 1)

	// the window the pending assignment started is the current one, not a fresh one at each pass
	require.Empty(t, s.pass(t0.Add(time.Second)).Assignments)
}

func TestRateLimitUnitsOfAnAssignmentNotWrittenAreGivenBack(t *testing.T) {
	s := withWorker()
	s.apply(ratePut(5, "rl", 1, time.Hour))
	s.apply(limited(10, taskID(1), use{key: "rl", units: 1}))

	require.Len(t, s.pass(t0).Assignments, 1)

	s.releaseUnwritten()
	require.Equal(t, []uuid.UUID{taskID(1)}, assignedTasks(s.pass(t0)))
}

func TestPausedRateLimitAdmitsNothingUntilThePauseEnds(t *testing.T) {
	s := withWorker()
	s.apply(ratePut(5, "rl", 10, time.Second))
	s.apply(ratePaused(6, "rl", t0.Add(time.Minute)))
	s.apply(ratePaused(7, "rl", t0.Add(time.Second)))
	s.apply(limited(10, taskID(1), use{key: "rl", units: 1}))

	d := s.pass(t0)
	require.Empty(t, d.Assignments)
	require.Equal(t, t0.Add(time.Minute), d.wakeAt, "an earlier pause does not shorten a later one")

	require.Equal(t, []uuid.UUID{taskID(1)}, assignedTasks(s.pass(t0.Add(time.Minute))))
}

func TestTaskDefinedRateLimitNewestWins(t *testing.T) {
	s := withWorker()
	s.apply(limited(10, taskID(1), use{key: "rl", units: 1, limit: ptr(int32(1)), window: time.Minute}))
	s.apply(limited(11, taskID(2), use{key: "rl", units: 1, limit: ptr(int32(2)), window: time.Minute}))
	s.apply(limited(12, taskID(3), use{key: "rl", units: 1}))

	// an older definition read late does not take over
	s.apply(ratePut(4, "rl", 1, time.Minute))

	require.Len(t, s.pass(t0).Assignments, 2)
}

func TestRateLimitFromTheSnapshot(t *testing.T) {
	s := withWorker()
	s.load(&repov2.NamespaceSnapshot{RateLimits: rateLimitRows("rl", 2, 1, time.Minute, t0)})
	s.apply(limited(10, taskID(1), use{key: "rl", units: 1}))
	s.apply(limited(11, taskID(2), use{key: "rl", units: 1}))

	// one unit of the window was used before the snapshot
	require.Equal(t, []uuid.UUID{taskID(1)}, assignedTasks(s.pass(t0.Add(time.Second))))
}

func TestRateLimitedTaskHoldsItsGroupSlot(t *testing.T) {
	s := withWorker()
	s.apply(ratePut(5, "rl", 1, time.Minute))

	k := key{strategy: "s", key: "k", kind: "GROUP_ROUND_ROBIN", maxRuns: 2}
	u := use{key: "rl", units: 1}

	s.apply(gatedAndLimited(10, taskID(1), k, u))
	s.apply(gatedAndLimited(11, taskID(2), k, u))
	s.apply(gated(12, taskID(3), k))

	// the group admits the two oldest; the rate limit turns the second away, and the task behind
	// it waits for the group as it would in v1, where the slot stays filled while rate limited
	d := s.pass(t0)
	require.Equal(t, []uuid.UUID{taskID(1)}, assignedTasks(d))
	require.Equal(t, t0.Add(time.Minute), d.wakeAt)
	require.Equal(t, 2, s.groups[groupKey{"s", "k"}].Queued())
	require.Equal(t, 1, s.groups[groupKey{"s", "k"}].Running())
}

func rateLimitRows(k string, limit, value int32, window time.Duration, windowStart time.Time) []*sqlcv2.ListRateLimitsByNamespaceRow {
	return []*sqlcv2.ListRateLimitsByNamespaceRow{{
		Key:         k,
		LimitValue:  limit,
		Value:       value,
		WindowSize:  pgtype.Interval{Microseconds: window.Microseconds(), Valid: true},
		WindowStart: pgtype.Timestamptz{Time: windowStart, Valid: true},
		LastEventID: 1,
	}}
}
