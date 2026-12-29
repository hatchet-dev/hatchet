package v2

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

func evicted(eventID int64, task uuid.UUID, restore bool) repov2.EventRow {
	return row(eventID, task, repov2.EventKindTaskEvicted, map[string]any{"attempt": 0, "invocation_count": 1, "at": t0, "restore": restore})
}

func requeuedWith(eventID int64, q repov2.Requeue) repov2.EventRow {
	return row(eventID, q.TaskID, repov2.EventKindTaskRequeued, map[string]any{"abandoned_attempt": q.Attempt, "reason": q.Reason, "at": t0})
}

func TestEvictedTaskGivesUpItsSlotUntilItsWaitIsSatisfied(t *testing.T) {
	s := waiting(0)
	s.apply(waitCreated(4, taskID(1), 1, sleep("k", uuid.New(), time.Second)))
	s.apply(evicted(5, taskID(1), false))

	require.Equal(t, int32(0), s.workers[workerID(1)].used[repov2.SlotTypeDefault])

	// the slot goes to another task meanwhile
	s.apply(created(6, taskID(2), "a"))
	require.Equal(t, []uuid.UUID{taskID(2)}, assignedTasks(s.pass(t0)))

	d := s.pass(t0.Add(time.Second))
	require.Len(t, d.Waits, 1)
	require.Empty(t, d.Requeues, "restored once the satisfaction is read")

	s.apply(waitSatisfied(7, taskID(1), 1))
	d = s.pass(t0.Add(time.Second))
	require.Equal(t, []repov2.Requeue{{TaskID: taskID(1), Attempt: 0, Reason: repov2.RequeueEvicted}}, d.Requeues)

	s.apply(requeuedWith(8, d.Requeues[0]))
	require.Equal(t, int32(0), s.tasks[taskID(1)].reassigns, "a restore is no internal retry")
	require.Equal(t, int32(1), s.tasks[taskID(1)].attempt)
}

func TestEvictionWithNothingToWaitOnRestoresAtOnce(t *testing.T) {
	s := waiting(0)
	s.apply(evicted(5, taskID(1), true))

	require.Len(t, s.pass(t0).Requeues, 1)
	require.Empty(t, s.pass(t0).Requeues, "pending")

	s.releaseUnwritten()
	require.Len(t, s.pass(t0).Requeues, 1, "decided again when its write did not happen")
}

func TestEvictedTaskStillTimesOut(t *testing.T) {
	s := waiting(0)
	deadline := t0.Add(5 * time.Second)
	s.apply(row(4, taskID(1), repov2.EventKindTaskAssigned, map[string]any{"worker_id": workerID(1), "process_id": uuid.Nil, "attempt": 0, "at": t0, "timeout_at": deadline}))
	s.apply(waitCreated(5, taskID(1), 1, sleep("k", uuid.New(), time.Minute)))
	s.apply(evicted(6, taskID(1), false))

	require.Empty(t, s.pass(deadline.Add(-time.Second)).Fails)

	d := s.pass(deadline)
	require.Len(t, d.Fails, 1)
	require.Equal(t, "timeout", d.Fails[0].Reason)
}
