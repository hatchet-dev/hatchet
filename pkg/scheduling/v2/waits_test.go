package v2

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

func sleep(key string, group uuid.UUID, d time.Duration) repov2.WaitCondition {
	until := t0.Add(d)

	return repov2.WaitCondition{Kind: sqlcv2.V2WaitKindSLEEP, ReadableDataKey: key, Action: "CREATE", OrGroupID: group, SleepFor: d.String(), SleepUntil: &until}
}

func waitCreated(eventID int64, task uuid.UUID, node int64, conditions ...repov2.WaitCondition) repov2.EventRow {
	return row(eventID, task, repov2.EventKindDurableEntryCreated, map[string]any{
		"node_id": node, "kind": repov2.DurableEntryKindWait, "task_id": task, "conditions": conditions,
	})
}

func waitSatisfied(eventID int64, task uuid.UUID, node int64) repov2.EventRow {
	return row(eventID, task, repov2.EventKindDurableEntrySatisfied, map[string]any{
		"node_id": node, "kind": repov2.DurableEntryKindWait, "task_id": task, "status": "COMPLETED",
	})
}

// groupSatisfied is the DURABLE_ENTRY_SATISFIED of one or-group of a wait with others still open.
func groupSatisfied(eventID int64, task uuid.UUID, node int64, group uuid.UUID) repov2.EventRow {
	return row(eventID, task, repov2.EventKindDurableEntrySatisfied, map[string]any{
		"node_id": node, "kind": repov2.DurableEntryKindWait, "task_id": task, "or_group_id": group,
	})
}

// waiting is a scheduler holding one durable task, assigned and started.
func waiting(horizon time.Duration) *scheduler {
	s := newScheduler(uuid.Nil, "default", 1, PoolOpts{AckTimeout: ackTimeout, HeartbeatTimeout: 15 * time.Second, WaitHorizon: horizon, MaxReassignments: 10})

	if horizon > 0 {
		s.waitsUntil = t0.Add(horizon)
	}

	s.apply(workerUp(1, workerID(1), 1, "a"))
	s.apply(created(2, taskID(1), "a"))
	s.apply(assigned(3, taskID(1), workerID(1), 0, t0))

	return s
}

func TestSleepIsSatisfiedOnceItsDeadlinePasses(t *testing.T) {
	s := waiting(0)
	s.apply(waitCreated(4, taskID(1), 1, sleep("sleep:1s-0", uuid.New(), time.Second)))

	d := s.pass(t0.Add(500 * time.Millisecond))
	require.Empty(t, d.Waits)
	require.Equal(t, t0.Add(time.Second), d.wakeAt)

	d = s.pass(t0.Add(time.Second))
	require.Len(t, d.Waits, 1)
	require.Equal(t, repov2.WaitSatisfied{TaskID: taskID(1), NodeID: 1, OrGroupID: d.Waits[0].OrGroupID, Complete: true, Groups: []uuid.UUID{d.Waits[0].OrGroupID}, RegisteredBy: 4, Result: []byte(`{"CREATE":{"sleep:1s-0":[{"sleep_duration":"1s"}]}}`)}, d.Waits[0])

	// pending until its event is read back
	require.Empty(t, s.pass(t0.Add(2*time.Second)).Waits)

	s.apply(waitSatisfied(5, taskID(1), 1))
	require.Len(t, s.unrouted, 1)
	require.Nil(t, s.waitOf(waitKey{task: taskID(1), node: 1}))

	// a late registration does not hold it again
	s.apply(waitCreated(4, taskID(1), 1, sleep("sleep:1s-0", uuid.New(), time.Second)))
	require.Nil(t, s.waitOf(waitKey{task: taskID(1), node: 1}))
}

func TestUnwrittenSatisfactionIsDecidedAgain(t *testing.T) {
	s := waiting(0)
	s.apply(waitCreated(4, taskID(1), 1, sleep("k", uuid.New(), time.Second)))

	require.Len(t, s.pass(t0.Add(time.Second)).Waits, 1)
	require.Empty(t, s.pass(t0.Add(time.Second)).Waits, "pending")

	s.releaseUnwritten()
	require.Len(t, s.pass(t0.Add(time.Second)).Waits, 1)
}

func TestWaitIsSatisfiedOnceEveryOrGroupIs(t *testing.T) {
	s := waiting(0)
	a, b := uuid.New(), uuid.New()
	s.apply(waitCreated(4, taskID(1), 1, sleep("short", a, time.Second), sleep("long", b, 3*time.Second), sleep("longer", b, 5*time.Second)))

	// the first group is decided on its own, leaving the wait open
	d := s.pass(t0.Add(2 * time.Second))
	require.Len(t, d.Waits, 1)
	require.Equal(t, a, d.Waits[0].OrGroupID)
	require.False(t, d.Waits[0].Complete)
	require.JSONEq(t, `{"CREATE":{"short":[{"sleep_duration":"1s"}]}}`, string(d.Waits[0].Result))

	s.apply(groupSatisfied(5, taskID(1), 1, a))
	require.NotNil(t, s.waitOf(waitKey{task: taskID(1), node: 1}))
	require.Empty(t, s.pass(t0.Add(2*time.Second)).Waits)

	// the last group completes it, with every group's data
	d = s.pass(t0.Add(3 * time.Second))
	require.Len(t, d.Waits, 1)
	require.Equal(t, b, d.Waits[0].OrGroupID)
	require.True(t, d.Waits[0].Complete)
	require.JSONEq(t, `{"CREATE":{"short":[{"sleep_duration":"1s"}],"long":[{"sleep_duration":"3s"}]}}`, string(d.Waits[0].Result))

	// the sleep of the satisfied group's other alternative decides nothing
	s.apply(waitSatisfied(6, taskID(1), 1))
	require.Empty(t, s.pass(t0.Add(5*time.Second)).Waits)
}

func TestFinalTaskDropsItsWaits(t *testing.T) {
	s := waiting(0)
	s.apply(waitCreated(4, taskID(1), 1, sleep("k", uuid.New(), time.Second)))
	s.apply(completed(5, taskID(1)))

	require.Empty(t, s.pass(t0.Add(time.Second)).Waits)
	require.Empty(t, s.waits)
}

func TestSleepPastTheHorizonIsReadWhenTheHorizonReachesIt(t *testing.T) {
	s := waiting(time.Hour)
	s.apply(waitCreated(4, taskID(1), 1, sleep("k", uuid.New(), 2*time.Hour)))
	require.Empty(t, s.waits)

	_, _, due := s.waitsDue(t0.Add(29 * time.Minute))
	require.False(t, due)

	from, until, due := s.waitsDue(t0.Add(time.Hour + 30*time.Minute))
	require.True(t, due)
	require.Equal(t, t0.Add(time.Hour), from)
	require.Equal(t, t0.Add(2*time.Hour+30*time.Minute), until)

	until2 := t0.Add(2 * time.Hour)
	s.extendWaits([]waitRow{{task: taskID(1), node: 1, kind: sqlcv2.V2WaitKindSLEEP, orGroupID: uuid.New(), key: "k", sleepUntil: &until2, registeredAt: t0}}, until)
	require.NotNil(t, s.waitOf(waitKey{task: taskID(1), node: 1}))

	d := s.pass(t0.Add(2 * time.Hour))
	require.Len(t, d.Waits, 1)
	require.Equal(t, `{"CREATE":{"k":[{"sleep_duration":"7200s"}]}}`, string(d.Waits[0].Result))
}

func TestWaitRegisteredAndReadFromTheDatabaseIsHeldOnce(t *testing.T) {
	s := waiting(time.Hour)
	until := t0.Add(time.Minute)
	s.loadWaits([]waitRow{{task: taskID(1), node: 1, kind: sqlcv2.V2WaitKindSLEEP, orGroupID: uuid.New(), key: "k", sleepUntil: &until, registeredAt: t0}})
	s.apply(waitCreated(4, taskID(1), 1, sleep("k", uuid.New(), time.Minute)))

	require.Len(t, s.timers, 1)
	require.Len(t, s.pass(t0.Add(time.Minute)).Waits, 1)
}

func eventWait(key, scope string, group uuid.UUID) repov2.WaitCondition {
	return repov2.WaitCondition{Kind: sqlcv2.V2WaitKindUSEREVENT, ReadableDataKey: key, Action: "CREATE", OrGroupID: group, EventKey: key, EventScope: scope}
}

func pushed(eventID int64, key, scope string) repov2.EventRow {
	return row(eventID, id(5, int(eventID)), repov2.EventKindUserEventReceived, map[string]any{"namespace": "default", "key": key, "scope": scope})
}

func TestScopedConditionMatchesOnlyItsScope(t *testing.T) {
	s := waiting(0)
	s.apply(waitCreated(4, taskID(1), 1, eventWait("k", "a", uuid.New())))

	s.apply(pushed(5, "k", "b"))
	s.apply(pushed(6, "k", ""))
	require.Empty(t, s.pass(t0).Waits)

	s.apply(pushed(7, "k", "a"))
	d := s.pass(t0)
	require.Len(t, d.Waits, 1)
	require.Equal(t, int64(7), d.Waits[0].Events[0].EventID)
}

func TestLookbackMatchIsSatisfiedOnRegistration(t *testing.T) {
	s := waiting(0)
	group := uuid.New()
	matched := eventWait("k", "", group)
	matched.Matched = &repov2.WaitEvent{Action: "CREATE", ReadableDataKey: "k", ChunkID: 1, TopicID: id(5, 1), EventID: 1}

	s.apply(waitCreated(4, taskID(1), 1, matched, eventWait("other", "", uuid.New())))

	// the matched group is decided at once; the other or-group is still waiting
	d := s.pass(t0)
	require.Len(t, d.Waits, 1)
	require.Equal(t, group, d.Waits[0].OrGroupID)
	require.False(t, d.Waits[0].Complete)
	require.Equal(t, []int64{1}, []int64{d.Waits[0].Events[0].EventID})
	s.apply(groupSatisfied(5, taskID(1), 1, group))

	s.apply(pushed(6, "other", ""))
	d = s.pass(t0)
	require.Len(t, d.Waits, 1)
	require.True(t, d.Waits[0].Complete)
	require.ElementsMatch(t, []int64{1, 6}, []int64{d.Waits[0].Events[0].EventID, d.Waits[0].Events[1].EventID})
}

func TestNodeRegisteredAgainAfterItsSatisfactionIsHeld(t *testing.T) {
	s := waiting(0)
	s.apply(waitCreated(4, taskID(1), 1, sleep("k", uuid.New(), time.Second)))
	require.Len(t, s.pass(t0.Add(time.Second)).Waits, 1)
	s.apply(waitSatisfied(5, taskID(1), 1))

	// a reset runs the node anew
	s.apply(waitCreated(9, taskID(1), 1, sleep("k", uuid.New(), 2*time.Second)))
	require.NotNil(t, s.waitOf(waitKey{task: taskID(1), node: 1}))
	require.Empty(t, s.pass(t0.Add(time.Second)).Waits)
	require.Len(t, s.pass(t0.Add(2*time.Second)).Waits, 1)
}
