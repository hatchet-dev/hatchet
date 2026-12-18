package v2

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

func labelledWorker(eventID int64, n int, slots int32, labels map[string]any) repov2.EventRow {
	var ls []map[string]any

	for k, v := range labels {
		switch v := v.(type) {
		case string:
			ls = append(ls, map[string]any{"key": k, "str_value": v})
		case int:
			ls = append(ls, map[string]any{"key": k, "int_value": v})
		}
	}

	return row(eventID, workerID(n), repov2.EventKindWorkerUp, map[string]any{
		"process_id": processA, "actions": []string{"a"}, "slots": map[string]int32{repov2.SlotTypeDefault: slots}, "labels": ls, "at": t0,
	})
}

func createdWith(eventID int64, task int, fields map[string]any) repov2.EventRow {
	h := map[string]any{"action_id": "a", "queue": "a", "priority": 1, "slots": map[string]int32{repov2.SlotTypeDefault: 1}}

	for k, v := range fields {
		h[k] = v
	}

	return row(eventID, taskID(task), repov2.EventKindTaskCreated, h)
}

func assignedTo(t *testing.T, d decisions) []int {
	var out []int

	for _, a := range d.Assignments {
		for n := 1; n <= 9; n++ {
			if a.WorkerID == workerID(n) {
				out = append(out, n)
			}
		}
	}

	require.Len(t, out, len(d.Assignments))

	return out
}

func TestRequiredLabelKeepsATaskOffOtherWorkers(t *testing.T) {
	s := newTestScheduler()
	s.apply(labelledWorker(1, 1, 5, map[string]any{"affinity": "foo"}))
	s.apply(labelledWorker(2, 2, 5, map[string]any{"affinity": "bar"}))
	s.apply(createdWith(3, 1, map[string]any{"desired_worker_labels": []map[string]any{{"key": "affinity", "strValue": "bar", "required": true, "comparator": "EQUAL"}}}))
	s.apply(createdWith(4, 2, map[string]any{"desired_worker_labels": []map[string]any{{"key": "affinity", "strValue": "baz", "required": true, "comparator": "EQUAL"}}}))

	// the second task matches no worker and stays queued
	require.Equal(t, []int{2}, assignedTo(t, s.pass(t0)))
}

func TestLabelWeightPrefersAWorkerWithoutRequiringIt(t *testing.T) {
	s := newTestScheduler()
	s.apply(labelledWorker(1, 1, 5, map[string]any{"memory": 1024}))
	s.apply(labelledWorker(2, 2, 1, map[string]any{"memory": 4096}))

	labels := []map[string]any{{"key": "memory", "intValue": 2048, "weight": 10, "comparator": "GREATER_THAN_OR_EQUAL"}}
	s.apply(createdWith(3, 1, map[string]any{"desired_worker_labels": labels}))
	s.apply(createdWith(4, 2, map[string]any{"desired_worker_labels": labels}))

	// the preferred worker has one slot; the second task runs on the other one rather than wait
	require.Equal(t, []int{2, 1}, assignedTo(t, s.pass(t0)))
}

func TestStickyTaskGoesToItsDesiredWorker(t *testing.T) {
	s := newTestScheduler()
	s.apply(labelledWorker(1, 1, 5, nil))
	s.apply(labelledWorker(2, 2, 1, nil))
	s.apply(createdWith(3, 1, map[string]any{"sticky": sqlcv2.V2StickyStrategySOFT, "desired_worker_id": workerID(2)}))
	s.apply(createdWith(4, 2, map[string]any{"sticky": sqlcv2.V2StickyStrategySOFT, "desired_worker_id": workerID(2)}))
	s.apply(createdWith(5, 3, map[string]any{"sticky": sqlcv2.V2StickyStrategyHARD, "desired_worker_id": workerID(2)}))

	// SOFT falls back once its worker is full; HARD waits for it
	require.Equal(t, []int{2, 1}, assignedTo(t, s.pass(t0)))
	require.Equal(t, taskQueued, s.tasks[taskID(3)].state)
	require.Equal(t, pendingNone, s.tasks[taskID(3)].pending)
}

func TestWorkerLabelsPutChangesWhereTasksGo(t *testing.T) {
	s := newTestScheduler()
	s.apply(labelledWorker(1, 1, 5, map[string]any{"affinity": "foo"}))
	s.apply(createdWith(2, 1, map[string]any{"desired_worker_labels": []map[string]any{{"key": "affinity", "strValue": "bar", "required": true, "comparator": "EQUAL"}}}))

	require.Empty(t, s.pass(t0).Assignments)

	s.apply(row(3, workerID(1), repov2.EventKindWorkerLabelsPut, map[string]any{"labels": []map[string]any{{"key": "affinity", "str_value": "bar"}}}))
	require.Equal(t, []int{1}, assignedTo(t, s.pass(t0)))
}
