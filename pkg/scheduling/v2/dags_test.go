package v2

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// chain: a -> b, with an on-failure step
func dagCreated(eventID int64, run int) repov2.EventRow {
	return row(eventID, taskID(run), repov2.EventKindTaskCreated, map[string]any{
		"dag": map[string]any{
			"steps":      []map[string]any{{"name": "a"}, {"name": "b", "parents": []string{"a"}}},
			"on_failure": "on_failure",
		},
	})
}

func stepCreated(eventID int64, run int, node int64, step string, skipped bool) repov2.EventRow {
	return row(eventID, taskID(run), repov2.EventKindDurableEntryCreated, map[string]any{
		"node_id": node, "kind": repov2.DurableEntryKindRun, "step": step, "dag": true, "skipped": skipped,
	})
}

func stepSatisfied(eventID int64, run int, node int64, status repov2.TaskFinalStatus) repov2.EventRow {
	return row(eventID, taskID(run), repov2.EventKindDurableEntrySatisfied, map[string]any{
		"node_id": node, "status": status, "dag": true,
	})
}

func TestDAGRunIsNeverAssignedAndStartsItsRoots(t *testing.T) {
	s := newTestScheduler()
	s.apply(workerUp(1, workerID(1), 10, ""))
	s.apply(dagCreated(2, 1))

	require.Empty(t, s.tasks)

	d := s.pass(t0)
	require.Empty(t, d.Assignments)
	require.Equal(t, []repov2.DAGAdvance{{
		TaskID: taskID(1), CreatedEventID: 2, LatestNodeID: 0, Start: true,
		Steps: []repov2.DAGStep{{Name: "a"}},
	}}, d.DAGs)

	// pending until an event of the run is read
	require.Empty(t, s.pass(t0.Add(time.Second)).DAGs)
}

func TestDAGRunMovesOnFromItsStepsEvents(t *testing.T) {
	s := newTestScheduler()
	s.apply(dagCreated(2, 1))
	s.pass(t0)

	s.apply(stepCreated(3, 1, 1, "a", false))
	require.Empty(t, s.pass(t0).DAGs, "a is running")

	s.apply(stepSatisfied(4, 1, 1, repov2.TaskFinalStatusCompleted))
	d := s.pass(t0)
	require.Len(t, d.DAGs, 1)
	require.Equal(t, int64(1), d.DAGs[0].LatestNodeID)
	require.False(t, d.DAGs[0].Start)
	require.Equal(t, []repov2.DAGStep{{Name: "b"}}, d.DAGs[0].Steps)

	s.apply(stepCreated(5, 1, 2, "b", false))
	s.apply(stepSatisfied(6, 1, 2, repov2.TaskFinalStatusCompleted))
	d = s.pass(t0)
	require.Equal(t, []repov2.DAGStep{{Name: "on_failure", Skipped: true}}, d.DAGs[0].Steps)

	s.apply(stepCreated(7, 1, 3, "on_failure", true))
	s.apply(stepSatisfied(8, 1, 3, repov2.TaskFinalStatusCompleted))
	d = s.pass(t0)
	require.Equal(t, &repov2.DAGDone{Status: repov2.TaskFinalStatusCompleted}, d.DAGs[0].Done)

	s.apply(row(9, taskID(1), repov2.EventKindTaskCompleted, map[string]any{}))
	require.Empty(t, s.dags)
}

func TestDAGRunReadsItsEventsInAnyOrder(t *testing.T) {
	s := newTestScheduler()

	// a step's events read before the run's TASK_CREATED
	s.apply(stepSatisfied(4, 1, 1, repov2.TaskFinalStatusFailed))
	s.apply(stepCreated(3, 1, 1, "a", false))
	require.Empty(t, s.pass(t0).DAGs, "the run is not defined yet")

	s.apply(dagCreated(2, 1))
	d := s.pass(t0)
	require.Len(t, d.DAGs, 1)
	require.Equal(t, []repov2.DAGStep{{Name: "b", Cancelled: true}, {Name: "on_failure"}}, d.DAGs[0].Steps)
}

func TestDAGRunReplayStartsOverOnTheSameLog(t *testing.T) {
	s := newTestScheduler()
	s.apply(dagCreated(2, 1))
	s.apply(stepCreated(3, 1, 1, "a", false))
	s.apply(stepSatisfied(4, 1, 1, repov2.TaskFinalStatusCompleted))
	s.apply(row(5, taskID(1), repov2.EventKindTaskCompleted, map[string]any{}))

	// the replay's TASK_CREATED comes after the final event, and says the log goes on from node 1
	replay := dagCreated(10, 1)
	replay.Header = []byte(`{"dag":{"steps":[{"name":"a"},{"name":"b","parents":["a"]}],"on_failure":"on_failure"},"latest_node_id":1}`)
	s.apply(replay)
	d := s.pass(t0)
	require.Len(t, d.DAGs, 1)
	require.True(t, d.DAGs[0].Start)
	require.Equal(t, int64(1), d.DAGs[0].LatestNodeID)
	require.Equal(t, []repov2.DAGStep{{Name: "a"}}, d.DAGs[0].Steps)
}

func TestDAGRunReadOnlyThroughItsStepsIsPruned(t *testing.T) {
	s := newTestScheduler()
	s.apply(stepSatisfied(4, 1, 1, repov2.TaskFinalStatusCompleted))
	require.Len(t, s.dags, 1)

	s.prune(4)
	require.Empty(t, s.dags)
}

func TestDAGDecisionTimesOut(t *testing.T) {
	s := newTestScheduler()
	s.apply(dagCreated(2, 1))
	require.Len(t, s.pass(t0).DAGs, 1)

	require.Empty(t, s.pass(t0.Add(ackTimeout-time.Second)).DAGs)
	require.Len(t, s.pass(t0.Add(ackTimeout)).DAGs, 1, "decided on afresh")
}

// a single-step DAG in one concurrency group of max_runs 1
func gatedDAG(eventID int64, run int, strategy string) repov2.EventRow {
	return row(eventID, taskID(run), repov2.EventKindTaskCreated, map[string]any{
		"dag":         map[string]any{"steps": []map[string]any{{"name": "a"}}},
		"concurrency": []map[string]any{{"strategy_id": "s", "key": "k", "strategy": strategy, "max_runs": 1}},
	})
}

func stepCreatedFor(eventID int64, run int, node int64, step string, task int) repov2.EventRow {
	return row(eventID, taskID(run), repov2.EventKindDurableEntryCreated, map[string]any{
		"node_id": node, "kind": repov2.DurableEntryKindRun, "step": step, "dag": true, "task_id": taskID(task),
	})
}

func TestDAGRunWaitsForItsConcurrencyGroup(t *testing.T) {
	s := newTestScheduler()
	s.apply(gatedDAG(2, 1, "GROUP_ROUND_ROBIN"))
	s.apply(gatedDAG(3, 2, "GROUP_ROUND_ROBIN"))

	d := s.pass(t0)
	require.Len(t, d.DAGs, 1)
	require.Equal(t, taskID(1), d.DAGs[0].TaskID)
	require.True(t, d.DAGs[0].Start)

	s.apply(stepCreated(4, 1, 1, "a", false))
	require.Empty(t, s.pass(t0).DAGs, "the group's slot is the first run's until it is final")

	s.apply(stepSatisfied(5, 1, 1, repov2.TaskFinalStatusCompleted))
	d = s.pass(t0)
	require.Len(t, d.DAGs, 1)
	require.Equal(t, taskID(1), d.DAGs[0].TaskID)
	require.NotNil(t, d.DAGs[0].Done)

	s.apply(row(6, taskID(1), repov2.EventKindTaskCompleted, map[string]any{}))
	d = s.pass(t0)
	require.Len(t, d.DAGs, 1)
	require.Equal(t, taskID(2), d.DAGs[0].TaskID)
	require.True(t, d.DAGs[0].Start)
}

func TestDAGRunStartNotReadBackGivesItsSlotBack(t *testing.T) {
	s := newTestScheduler()
	s.apply(gatedDAG(2, 1, "GROUP_ROUND_ROBIN"))
	s.apply(gatedDAG(3, 2, "GROUP_ROUND_ROBIN"))
	require.Equal(t, taskID(1), s.pass(t0).DAGs[0].TaskID)

	d := s.pass(t0.Add(ackTimeout))
	require.Len(t, d.DAGs, 1)
	require.Equal(t, taskID(1), d.DAGs[0].TaskID, "the oldest is admitted again")
}

func TestDAGRunTurnedAwayBeforeStartingIsCancelled(t *testing.T) {
	s := newTestScheduler()
	s.apply(gatedDAG(2, 1, "CANCEL_NEWEST"))
	s.pass(t0)
	s.apply(stepCreated(4, 1, 1, "a", false))

	s.apply(gatedDAG(5, 2, "CANCEL_NEWEST"))
	d := s.pass(t0)
	require.Len(t, d.DAGs, 1)
	require.Equal(t, taskID(2), d.DAGs[0].TaskID)
	require.Equal(t, &repov2.DAGDone{Status: repov2.TaskFinalStatusCancelled, Reason: CancelReasonConcurrencyLimit}, d.DAGs[0].Done)
}

func TestDAGRunTurnedAwayWhileRunningCancelsItsSteps(t *testing.T) {
	s := newTestScheduler()
	s.apply(gatedDAG(2, 1, "CANCEL_IN_PROGRESS"))
	s.pass(t0)
	s.apply(stepCreatedFor(3, 1, 1, "a", 9))
	s.apply(created(4, taskID(9), "a"))

	s.apply(gatedDAG(5, 2, "CANCEL_IN_PROGRESS"))
	d := s.pass(t0)
	require.Len(t, d.Cancels, 1)
	require.Equal(t, taskID(9), d.Cancels[0].TaskID)
	require.Len(t, d.DAGs, 1)
	require.Equal(t, taskID(2), d.DAGs[0].TaskID, "the newest starts")

	// the step's cancel read back ends the first run, CANCELLED
	s.apply(row(6, taskID(9), repov2.EventKindTaskCancelled, map[string]any{}))
	s.apply(stepSatisfied(7, 1, 1, repov2.TaskFinalStatusCancelled))
	d = s.pass(t0)
	require.Len(t, d.DAGs, 1)
	require.Equal(t, &repov2.DAGDone{Status: repov2.TaskFinalStatusCancelled, Reason: CancelReasonConcurrencyLimit}, d.DAGs[0].Done)
}

// a -> b, b with a wait_for sleep and a cancel_if user event
func gatedDAGCreated(eventID int64, run int) repov2.EventRow {
	return row(eventID, taskID(run), repov2.EventKindTaskCreated, map[string]any{
		"dag": map[string]any{
			"steps": []map[string]any{{"name": "a"}, {"name": "b", "parents": []string{"a"}, "conditions": true}},
		},
	})
}

func gateCreated(eventID int64, run int, node int64, step string, sleepUntil time.Time, cancelOn string) repov2.EventRow {
	return row(eventID, taskID(run), repov2.EventKindDurableEntryCreated, map[string]any{
		"node_id": node, "kind": repov2.DurableEntryKindWait, "step": step, "dag": true,
		"conditions": []map[string]any{
			{"kind": "SLEEP", "action": repov2.GateQueue, "or_group_id": id(4, 1), "sleep_until": sleepUntil, "readable_data_key": "sleep"},
			{"kind": "USER_EVENT", "action": repov2.GateCancel, "or_group_id": id(4, 2), "event_key": cancelOn, "readable_data_key": "abort"},
		},
	})
}

func gateSatisfied(eventID int64, run int, node int64, action string) repov2.EventRow {
	return row(eventID, taskID(run), repov2.EventKindDurableEntrySatisfied, map[string]any{
		"node_id": node, "kind": repov2.DurableEntryKindWait, "dag": true, "action": action, "status": repov2.TaskFinalStatusCompleted,
	})
}

func userEvent(eventID int64, key string) repov2.EventRow {
	return row(eventID, id(5, int(eventID)), repov2.EventKindUserEventReceived, map[string]any{"key": key})
}

func TestDAGStepWithConditionsIsGatedUntilTheyDecide(t *testing.T) {
	s := newTestScheduler()
	s.apply(gatedDAGCreated(2, 1))
	s.pass(t0)
	s.apply(stepCreated(3, 1, 1, "a", false))
	s.apply(stepSatisfied(4, 1, 1, repov2.TaskFinalStatusCompleted))

	d := s.pass(t0)
	require.Equal(t, []repov2.DAGStep{{Name: "b", Gated: true}}, d.DAGs[0].Steps)

	s.apply(gateCreated(5, 1, 2, "b", t0.Add(time.Minute), "abort"))
	d = s.pass(t0)
	require.Empty(t, d.DAGs, "b waits on its gate")
	require.Empty(t, d.Waits)

	s.apply(userEvent(6, "other"))
	require.Empty(t, s.pass(t0).Waits)

	s.apply(userEvent(7, "abort"))
	d = s.pass(t0)
	require.Len(t, d.Waits, 1)
	require.True(t, d.Waits[0].DAG)
	require.Equal(t, "b", d.Waits[0].Step)
	require.Equal(t, repov2.GateCancel, d.Waits[0].Action)
	require.Equal(t, []repov2.WaitEvent{{Action: repov2.GateCancel, ReadableDataKey: "abort", TopicID: id(5, 7), EventID: 7}}, d.Waits[0].Events)

	s.apply(gateSatisfied(8, 1, 2, repov2.GateCancel))
	require.Empty(t, s.eventWaits)
	d = s.pass(t0)
	require.Equal(t, []repov2.DAGStep{{Name: "b", Cancelled: true}}, d.DAGs[0].Steps)
}

func TestDAGStepGateSleepQueuesTheStep(t *testing.T) {
	s := newTestScheduler()
	s.apply(gatedDAGCreated(2, 1))
	s.pass(t0)
	s.apply(stepCreated(3, 1, 1, "a", false))
	s.apply(stepSatisfied(4, 1, 1, repov2.TaskFinalStatusCompleted))
	s.pass(t0)
	s.apply(gateCreated(5, 1, 2, "b", t0.Add(time.Minute), "abort"))

	require.Empty(t, s.pass(t0.Add(30*time.Second)).Waits)

	d := s.pass(t0.Add(time.Minute))
	require.Len(t, d.Waits, 1)
	require.Equal(t, repov2.GateQueue, d.Waits[0].Action)

	s.apply(gateSatisfied(6, 1, 2, repov2.GateQueue))
	d = s.pass(t0.Add(time.Minute))
	require.Equal(t, []repov2.DAGStep{{Name: "b"}}, d.DAGs[0].Steps)
	require.Equal(t, int64(2), d.DAGs[0].LatestNodeID)
}

func TestUserEventExpressionMatchesOnTheHeaderPayload(t *testing.T) {
	s := newTestScheduler()
	s.apply(gatedDAGCreated(2, 1))
	s.pass(t0)
	s.apply(stepCreated(3, 1, 1, "a", false))
	s.apply(stepSatisfied(4, 1, 1, repov2.TaskFinalStatusCompleted))
	s.pass(t0)

	s.apply(row(5, taskID(1), repov2.EventKindDurableEntryCreated, map[string]any{
		"node_id": 2, "kind": repov2.DurableEntryKindWait, "step": "b", "dag": true,
		"conditions": []map[string]any{
			{"kind": "USER_EVENT", "action": repov2.GateQueue, "or_group_id": id(4, 1), "event_key": "order", "expression": "input.total > 100", "readable_data_key": "order"},
		},
	}))

	s.apply(row(6, id(5, 6), repov2.EventKindUserEventReceived, map[string]any{"key": "order"}))
	require.Empty(t, s.pass(t0).Waits, "no payload in the header: the expression cannot match")

	s.apply(row(7, id(5, 7), repov2.EventKindUserEventReceived, map[string]any{"key": "order", "payload": map[string]any{"total": 50}}))
	require.Empty(t, s.pass(t0).Waits)

	s.apply(row(8, id(5, 8), repov2.EventKindUserEventReceived, map[string]any{"key": "order", "payload": map[string]any{"total": 150}}))
	d := s.pass(t0)
	require.Len(t, d.Waits, 1)
	require.Equal(t, int64(8), d.Waits[0].Events[0].EventID)
}
