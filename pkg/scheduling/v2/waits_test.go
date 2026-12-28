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

// waiting is a scheduler holding one durable task, assigned and started.
func waiting(horizon time.Duration) *scheduler {
	s := newScheduler(uuid.Nil, "default", 1, PoolOpts{AckTimeout: ackTimeout, HeartbeatTimeout: 15 * time.Second, WaitHorizon: horizon, MaxReassignments: 10})

	if horizon > 0 {
		s.waits.until = t0.Add(horizon)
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
	require.Equal(t, repov2.WaitSatisfied{TaskID: taskID(1), NodeID: 1, Result: []byte(`{"CREATE":{"sleep:1s-0":[{"sleep_duration":"1s"}]}}`)}, d.Waits[0])

	// pending until its event is read back
	require.Empty(t, s.pass(t0.Add(2*time.Second)).Waits)

	s.apply(waitSatisfied(5, taskID(1), 1))
	require.Len(t, s.unrouted, 1)
	require.Nil(t, s.waits.waitOf(waitKey{task: taskID(1), node: 1}))

	// a late registration does not hold it again
	s.apply(waitCreated(4, taskID(1), 1, sleep("sleep:1s-0", uuid.New(), time.Second)))
	require.Nil(t, s.waits.waitOf(waitKey{task: taskID(1), node: 1}))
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

	require.Empty(t, s.pass(t0.Add(2*time.Second)).Waits)

	d := s.pass(t0.Add(3 * time.Second))
	require.Len(t, d.Waits, 1)
	require.JSONEq(t, `{"CREATE":{"short":[{"sleep_duration":"1s"}],"long":[{"sleep_duration":"3s"}]}}`, string(d.Waits[0].Result))
}

func TestFinalTaskDropsItsWaits(t *testing.T) {
	s := waiting(0)
	s.apply(waitCreated(4, taskID(1), 1, sleep("k", uuid.New(), time.Second)))
	s.apply(completed(5, taskID(1)))

	require.Empty(t, s.pass(t0.Add(time.Second)).Waits)
	require.Empty(t, s.waits.byTask)
}

func TestSleepPastTheHorizonIsReadWhenTheHorizonReachesIt(t *testing.T) {
	s := waiting(time.Hour)
	s.apply(waitCreated(4, taskID(1), 1, sleep("k", uuid.New(), 2*time.Hour)))
	require.Empty(t, s.waits.byTask)

	_, _, due := s.waits.due(t0.Add(29 * time.Minute))
	require.False(t, due)

	from, until, due := s.waits.due(t0.Add(time.Hour + 30*time.Minute))
	require.True(t, due)
	require.Equal(t, t0.Add(time.Hour), from)
	require.Equal(t, t0.Add(2*time.Hour+30*time.Minute), until)

	until2 := t0.Add(2 * time.Hour)
	s.waits.extend([]waitRow{{task: taskID(1), node: 1, kind: sqlcv2.V2WaitKindSLEEP, orGroupID: uuid.New(), key: "k", sleepUntil: &until2, registeredAt: t0}}, until)
	require.NotNil(t, s.waits.waitOf(waitKey{task: taskID(1), node: 1}))

	d := s.pass(t0.Add(2 * time.Hour))
	require.Len(t, d.Waits, 1)
	require.Equal(t, `{"CREATE":{"k":[{"sleep_duration":"7200s"}]}}`, string(d.Waits[0].Result))
}

func TestWaitRegisteredAndReadFromTheDatabaseIsHeldOnce(t *testing.T) {
	s := waiting(time.Hour)
	until := t0.Add(time.Minute)
	s.waits.load([]waitRow{{task: taskID(1), node: 1, kind: sqlcv2.V2WaitKindSLEEP, orGroupID: uuid.New(), key: "k", sleepUntil: &until, registeredAt: t0}})
	s.apply(waitCreated(4, taskID(1), 1, sleep("k", uuid.New(), time.Minute)))

	require.Equal(t, 1, s.waits.timers.Len())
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
	require.Empty(t, s.pass(t0).Waits, "the other or-group is still waiting")

	s.apply(pushed(5, "other", ""))
	d := s.pass(t0)
	require.Len(t, d.Waits, 1)
	require.ElementsMatch(t, []int64{1, 5}, []int64{d.Waits[0].Events[0].EventID, d.Waits[0].Events[1].EventID})
}

func TestNodeRegisteredAgainAfterItsSatisfactionIsHeld(t *testing.T) {
	s := waiting(0)
	s.apply(waitCreated(4, taskID(1), 1, sleep("k", uuid.New(), time.Second)))
	require.Len(t, s.pass(t0.Add(time.Second)).Waits, 1)
	s.apply(waitSatisfied(5, taskID(1), 1))

	// a reset runs the node anew
	s.apply(waitCreated(9, taskID(1), 1, sleep("k", uuid.New(), 2*time.Second)))
	require.NotNil(t, s.waits.waitOf(waitKey{task: taskID(1), node: 1}))
	require.Empty(t, s.pass(t0.Add(time.Second)).Waits)
	require.Len(t, s.pass(t0.Add(2*time.Second)).Waits, 1)
}

func conditionMatched(eventID int64, task uuid.UUID, node int64, group uuid.UUID, by int64) repov2.EventRow {
	return row(eventID, task, repov2.EventKindWaitConditionMatched, map[string]any{
		"node_id": node, "or_group_id": group, "action": "CREATE", "readable_data_key": "a", "event_key": "a", "chunk_id": 1, "topic_id": id(5, int(by)), "event_id": by,
	})
}

func TestMatchedOrGroupSurvivesATakeover(t *testing.T) {
	g1, g2 := uuid.New(), uuid.New()

	s := waiting(0)
	s.apply(waitCreated(4, taskID(1), 1, eventWait("a", "", g1), eventWait("b", "", g2)))
	s.apply(pushed(5, "a", ""))

	d := s.pass(t0)
	require.Empty(t, d.Waits, "b's or-group is still open")
	require.Equal(t, []repov2.WaitMatched{{
		TaskID: taskID(1), NodeID: 1, OrGroupID: g1, Action: "CREATE", ReadableDataKey: "a", EventKey: "a",
		Event: repov2.WaitEvent{Action: "CREATE", ReadableDataKey: "a", TopicID: id(5, 5), EventID: 5},
	}}, d.Matches)

	// the successor resumes past event 5 and has only the rows, with the match the write recorded
	m := d.Matches[0].Event
	successor := waiting(0)
	successor.waits.load([]waitRow{
		{task: taskID(1), node: 1, kind: sqlcv2.V2WaitKindUSEREVENT, action: "CREATE", orGroupID: g1, key: "a", eventKey: "a", matched: &m, lastEventID: 4},
		{task: taskID(1), node: 1, kind: sqlcv2.V2WaitKindUSEREVENT, action: "CREATE", orGroupID: g2, key: "b", eventKey: "b", lastEventID: 4},
	})
	require.Empty(t, successor.pass(t0).Matches, "the database has the match already")

	successor.apply(pushed(6, "b", ""))
	d = successor.pass(t0)
	require.Len(t, d.Waits, 1)
	require.ElementsMatch(t, []int64{5, 6}, []int64{d.Waits[0].Events[0].EventID, d.Waits[0].Events[1].EventID})
	require.Empty(t, d.Matches, "the satisfied wait's write deletes its rows")
}

func TestUnwrittenMatchIsDecidedAgainUntilReadBack(t *testing.T) {
	g1, g2 := uuid.New(), uuid.New()

	s := waiting(0)
	s.apply(waitCreated(4, taskID(1), 1, eventWait("a", "", g1), eventWait("a2", "", g1), eventWait("b", "", g2)))
	s.apply(pushed(5, "a", ""))
	s.apply(pushed(6, "a2", ""))

	require.Len(t, s.pass(t0).Matches, 1, "one match per or-group")
	require.Empty(t, s.pass(t0).Matches, "pending")

	s.releaseUnwritten()
	require.Len(t, s.pass(t0).Matches, 1)

	s.apply(conditionMatched(7, taskID(1), 1, g1, 5))
	s.releaseUnwritten()
	require.Empty(t, s.pass(t0).Matches)
	require.Empty(t, s.waits.unrecorded)
}
