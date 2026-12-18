package v2

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

const ackTimeout = 5 * time.Second

func id(prefix, n int) uuid.UUID {
	return uuid.MustParse(fmt.Sprintf("00000000-0000-7000-%04d-%012d", prefix, n))
}

func taskID(n int) uuid.UUID   { return id(1, n) }
func workerID(n int) uuid.UUID { return id(2, n) }

var processA = id(3, 1)

func row(eventID int64, topic uuid.UUID, kind repov2.EventKind, header map[string]any) repov2.EventRow {
	h, err := json.Marshal(header)
	if err != nil {
		panic(err)
	}

	return repov2.EventRow{ID: eventID, TopicID: topic, Kind: kind, Header: h}
}

func created(eventID int64, task uuid.UUID, action string) repov2.EventRow {
	return row(eventID, task, repov2.EventKindTaskCreated, map[string]any{"action_id": action, "queue": action, "priority": 1, "slots": map[string]int32{repov2.SlotTypeDefault: 1}})
}

func workerUp(eventID int64, worker uuid.UUID, slots int32, actions ...string) repov2.EventRow {
	return row(eventID, worker, repov2.EventKindWorkerUp, map[string]any{
		"process_id": processA, "actions": actions, "slots": map[string]int32{repov2.SlotTypeDefault: slots}, "at": t0,
	})
}

func assigned(eventID int64, task, worker uuid.UUID, attempt int32, at time.Time) repov2.EventRow {
	return row(eventID, task, repov2.EventKindTaskAssigned, map[string]any{
		"worker_id": worker, "process_id": processA, "attempt": attempt, "at": at,
	})
}

// insertedAt stamps the row with the database's instant, which liveness reads.
func insertedAt(r repov2.EventRow, at time.Time) repov2.EventRow {
	r.InsertedAt = at
	return r
}

func heartbeat(eventID int64, worker uuid.UUID, at time.Time) repov2.EventRow {
	return insertedAt(row(eventID, worker, repov2.EventKindWorkerHeartbeat, map[string]any{}), at)
}

func newTestScheduler() *scheduler {
	return newScheduler(uuid.Nil, "default", 1, PoolOpts{AckTimeout: ackTimeout, HeartbeatTimeout: 15 * time.Second, MaxReassignments: 10})
}

func TestAssignmentIsPendingUntilItsEventIsRead(t *testing.T) {
	s := newTestScheduler()
	s.apply(workerUp(1, workerID(1), 1, "a"))
	s.apply(created(2, taskID(1), "a"))

	d := s.pass(t0)
	require.Len(t, d.Assignments, 1)
	require.Equal(t, int32(1), s.workers[workerID(1)].used[repov2.SlotTypeDefault])

	// while pending, the task is not decided on again
	require.Equal(t, 0, s.pass(t0.Add(time.Second)).Len())

	// the scheduler's own event, read back from the log, takes the slot over without counting twice
	s.apply(assigned(3, taskID(1), workerID(1), 0, t0))
	require.Equal(t, pendingNone, s.tasks[taskID(1)].pending)
	require.Equal(t, int32(1), s.workers[workerID(1)].used[repov2.SlotTypeDefault])

	// and read twice, it is a no-op
	s.apply(assigned(3, taskID(1), workerID(1), 0, t0))
	require.Equal(t, int32(1), s.workers[workerID(1)].used[repov2.SlotTypeDefault])
}

func TestUnwrittenAssignmentIsDecidedAgain(t *testing.T) {
	s := newTestScheduler()
	s.apply(workerUp(1, workerID(1), 1, "a"))
	s.apply(created(2, taskID(1), "a"))

	require.Len(t, s.pass(t0).Assignments, 1)

	// no TASK_ASSIGNED came back: its guard did not hold or its pass failed
	s.releaseUnwritten()
	d := s.pass(t0)
	require.Len(t, d.Assignments, 1)
	require.Equal(t, int32(0), d.Assignments[0].Attempt)
	require.Equal(t, int32(1), s.workers[workerID(1)].used[repov2.SlotTypeDefault])
}

func TestAckTimeoutReadsTheLogNotTheDatabase(t *testing.T) {
	s := newTestScheduler()
	s.apply(workerUp(1, workerID(1), 2, "a"))
	s.apply(created(2, taskID(1), "a"))
	s.apply(created(3, taskID(2), "a"))
	s.pass(t0)
	s.apply(assigned(4, taskID(1), workerID(1), 0, t0))
	s.apply(assigned(5, taskID(2), workerID(1), 0, t0))

	// task 1's worker reported; task 2's did not
	s.apply(row(6, taskID(1), repov2.EventKindTaskStarted, map[string]any{"attempt": 0, "at": t0}))

	d := s.pass(t0.Add(ackTimeout))
	require.Len(t, d.Lost, 1)
	require.Equal(t, taskID(2), d.Lost[0].TaskID)

	// pending: not decided on again until its event is read or it times out
	require.Empty(t, s.pass(t0.Add(ackTimeout+time.Second)).Lost)

	// TASK_ASSIGNMENT_LOST read back opens a second window from its own instant, then a requeue
	lostAt := t0.Add(ackTimeout)
	s.apply(row(7, taskID(2), repov2.EventKindTaskAssignmentLost, map[string]any{"attempt": 0, "at": lostAt}))
	require.Empty(t, s.pass(lostAt.Add(ackTimeout-time.Second)).Requeues)

	d = s.pass(lostAt.Add(ackTimeout))
	require.Len(t, d.Requeues, 1)
	require.Equal(t, repov2.RequeueUnacknowledged, d.Requeues[0].Reason)
}

func TestFinalTaskIsNotReopenedByALateCreation(t *testing.T) {
	s := newTestScheduler()
	s.apply(workerUp(1, workerID(1), 1, "a"))

	// the wake-up carried the final event, the re-read the creation below it
	s.apply(row(5, taskID(1), repov2.EventKindTaskCompleted, map[string]any{}))
	s.apply(created(4, taskID(1), "a"))

	require.NotContains(t, s.tasks, taskID(1))
	require.Equal(t, 0, s.pass(t0).Len())

	s.prune(5)
	require.Empty(t, s.tombstones)
}

func TestReplayReopensAFinalTaskOnItsNextAttempt(t *testing.T) {
	s := newTestScheduler()
	s.apply(workerUp(1, workerID(1), 1, "a"))
	s.apply(created(2, taskID(1), "a"))
	s.apply(assigned(3, taskID(1), workerID(1), 0, t0))
	s.apply(row(4, taskID(1), repov2.EventKindTaskCompleted, map[string]any{}))

	s.apply(row(6, taskID(1), repov2.EventKindTaskCreated, map[string]any{"action_id": "a", "queue": "a", "priority": 1, "slots": map[string]int32{repov2.SlotTypeDefault: 1}, "attempt": 1}))

	d := s.pass(t0)
	require.Len(t, d.Assignments, 1)
	require.Equal(t, int32(1), d.Assignments[0].Attempt)

	// the run's own earlier events, read again, change nothing
	s.apply(created(2, taskID(1), "a"))
	s.apply(row(4, taskID(1), repov2.EventKindTaskCompleted, map[string]any{}))
	require.Contains(t, s.tasks, taskID(1))
}

func TestWorkerVerdictIsPending(t *testing.T) {
	s := newTestScheduler()
	s.apply(workerUp(1, workerID(1), 1, "a"))
	s.goLive(t0)

	late := t0.Add(15 * time.Second)

	d := s.pass(late)
	require.Len(t, d.Verdicts, 1)

	// no second verdict, and nothing assigned to it, while the verdict is pending
	s.apply(created(2, taskID(1), "a"))
	d = s.pass(late.Add(time.Second))
	require.Empty(t, d.Verdicts)
	require.Empty(t, d.Assignments)

	// read back, the worker is gone
	s.apply(row(3, workerID(1), repov2.EventKindWorkerDown, map[string]any{"process_id": processA, "at": late}))
	require.NotContains(t, s.workers, workerID(1))
}

// TestSameInputSameDecisions runs the same rows and instants through two schedulers whose maps were
// filled in different orders, and expects the same decisions in the same order.
func TestSameInputSameDecisions(t *testing.T) {
	var rows []repov2.EventRow

	eventID := int64(0)
	next := func() int64 { eventID++; return eventID }

	for w := 1; w <= 4; w++ {
		rows = append(rows, workerUp(next(), workerID(w), 2, "a", "b", "c"))
	}

	for n := 1; n <= 12; n++ {
		rows = append(rows, created(next(), taskID(n), []string{"a", "b", "c"}[n%3]))
	}

	run := func(order []int) []byte {
		s := newTestScheduler()

		for _, i := range order {
			s.apply(rows[i])
		}

		s.goLive(t0)

		var out []decisions

		for i := 0; i < 3; i++ {
			out = append(out, s.pass(t0.Add(time.Duration(i)*ackTimeout)))
		}

		raw, err := json.Marshal(fmt.Sprintf("%+v", out))
		require.NoError(t, err)

		return raw
	}

	forward := make([]int, len(rows))
	for i := range forward {
		forward[i] = i
	}

	// workers in reverse; tasks keep their relative order, which is the queue's
	shuffled := append([]int{3, 2, 1, 0}, forward[4:]...)

	require.Equal(t, string(run(forward)), string(run(shuffled)))
}

func TestHeartbeatIsTimedByTheDatabase(t *testing.T) {
	s := newTestScheduler()
	s.apply(workerUp(1, workerID(1), 1, "a"))
	s.goLive(t0)

	// the gRPC host's clock is an hour ahead; the row's inserted_at is what counts
	hb := heartbeat(2, workerID(1), t0.Add(10*time.Second))
	hb.Header = []byte(`{"at":"` + t0.Add(time.Hour).Format(time.RFC3339) + `"}`)
	s.apply(hb)

	require.Equal(t, t0.Add(10*time.Second), s.workers[workerID(1)].lastHeartbeatAt)
	require.Empty(t, s.pass(t0.Add(24*time.Second)).Verdicts)
	require.Len(t, s.pass(t0.Add(25*time.Second)).Verdicts, 1)
}

func TestSilentWorkerGetsNothingAndLosesItsAssignments(t *testing.T) {
	s := newTestScheduler()
	s.apply(workerUp(1, workerID(1), 2, "a"))
	s.apply(created(2, taskID(1), "a"))
	s.goLive(t0)
	s.pass(t0)
	s.apply(assigned(3, taskID(1), workerID(1), 0, t0))
	s.apply(created(4, taskID(2), "a"))

	// silent: no assignment, whether or not its verdict has been written
	late := t0.Add(15 * time.Second)
	d := s.pass(late)
	require.Len(t, d.Verdicts, 1)
	require.Empty(t, d.Assignments)

	// its overdue assignment is requeued, not pushed again
	require.Empty(t, d.Lost)
	require.Len(t, d.Requeues, 1)
	require.Equal(t, taskID(1), d.Requeues[0].TaskID)

	// a heartbeat brings it back once the verdict was refused, without a WORKER_UP
	s.releaseUnwritten()
	s.apply(heartbeat(5, workerID(1), late))
	d = s.pass(late)
	require.Empty(t, d.Verdicts)
	require.Len(t, d.Assignments, 1)
}

func TestDAGRunIsNeverQueued(t *testing.T) {
	s := newTestScheduler()
	dag := uuid.New()

	s.apply(row(1, dag, repov2.EventKindTaskCreated, map[string]any{"priority": 1}))

	_, held := s.tasks[dag]
	require.False(t, held)
}

func TestRetryWaitsForItsBackoff(t *testing.T) {
	s := newTestScheduler()
	s.apply(workerUp(1, workerID(1), 1, "a"))
	s.apply(created(2, taskID(1), "a"))
	s.apply(assigned(3, taskID(1), workerID(1), 0, t0))

	retryAt := t0.Add(2 * time.Second)
	s.apply(row(4, taskID(1), repov2.EventKindTaskRequeued, map[string]any{"abandoned_attempt": 0, "reason": repov2.RequeueRetry, "at": t0, "retry_at": retryAt}))

	d := s.pass(t0.Add(time.Second))
	require.Empty(t, d.Assignments)
	require.Equal(t, retryAt, d.wakeAt)

	d = s.pass(retryAt)
	require.Len(t, d.Assignments, 1)
	require.Equal(t, int32(1), d.Assignments[0].Attempt)
}

func TestRetryWithoutBackoffIsQueuedAtOnce(t *testing.T) {
	s := newTestScheduler()
	s.apply(workerUp(1, workerID(1), 1, "a"))
	s.apply(created(2, taskID(1), "a"))
	s.apply(assigned(3, taskID(1), workerID(1), 0, t0))
	s.apply(row(4, taskID(1), repov2.EventKindTaskRequeued, map[string]any{"abandoned_attempt": 0, "reason": repov2.RequeueRetry, "at": t0}))

	d := s.pass(t0)
	require.Len(t, d.Assignments, 1)
	require.Equal(t, int32(1), d.Assignments[0].Attempt)
}

func TestFinalTaskLeavesBackoff(t *testing.T) {
	s := newTestScheduler()
	s.apply(workerUp(1, workerID(1), 1, "a"))
	s.apply(created(2, taskID(1), "a"))
	s.apply(assigned(3, taskID(1), workerID(1), 0, t0))
	s.apply(row(4, taskID(1), repov2.EventKindTaskRequeued, map[string]any{"abandoned_attempt": 0, "reason": repov2.RequeueRetry, "at": t0, "retry_at": t0.Add(time.Minute)}))
	s.apply(row(5, taskID(1), repov2.EventKindTaskCancelled, map[string]any{}))

	require.Empty(t, s.backoff)
	require.Empty(t, s.pass(t0.Add(time.Hour)).Assignments)
}

func TestRunningTaskIsTimedOutAtItsDeadline(t *testing.T) {
	s := newTestScheduler()
	s.apply(workerUp(1, workerID(1), 1, "a"))
	s.apply(row(2, taskID(1), repov2.EventKindTaskCreated, map[string]any{"action_id": "a", "queue": "a", "priority": 1, "slots": map[string]int32{repov2.SlotTypeDefault: 1}, "execution_timeout": 5 * time.Second}))

	d := s.pass(t0)
	require.Len(t, d.Assignments, 1)
	require.Equal(t, 5*time.Second, d.Assignments[0].ExecutionTimeout)

	deadline := t0.Add(5 * time.Second)
	s.apply(row(3, taskID(1), repov2.EventKindTaskAssigned, map[string]any{"worker_id": workerID(1), "process_id": processA, "attempt": 0, "at": t0, "timeout_at": deadline}))
	s.apply(row(4, taskID(1), repov2.EventKindTaskStarted, map[string]any{"attempt": 0, "at": t0}))

	require.Empty(t, s.pass(deadline.Add(-time.Second)).Fails)

	// a refresh of another attempt moves nothing; one of the current attempt moves the deadline
	s.apply(row(5, taskID(1), repov2.EventKindTaskTimeoutRefreshed, map[string]any{"attempt": 1, "increment": 10 * time.Second, "at": t0}))
	s.apply(row(6, taskID(1), repov2.EventKindTaskTimeoutRefreshed, map[string]any{"attempt": 0, "increment": 10 * time.Second, "at": t0}))
	require.Empty(t, s.pass(deadline).Fails)

	d = s.pass(deadline.Add(10 * time.Second))
	require.Len(t, d.Fails, 1)
	require.Equal(t, int32(0), d.Fails[0].Attempt)

	s.apply(row(7, taskID(1), repov2.EventKindTaskFailed, map[string]any{"attempt": 0, "at": deadline}))
	require.NotContains(t, s.tasks, taskID(1))
}

func TestFailNotWrittenIsDecidedAgain(t *testing.T) {
	s := newTestScheduler()
	s.apply(workerUp(1, workerID(1), 1, "a"))
	s.apply(row(2, taskID(1), repov2.EventKindTaskCreated, map[string]any{"action_id": "a", "queue": "a", "priority": 1, "slots": map[string]int32{repov2.SlotTypeDefault: 1}, "execution_timeout": 5 * time.Second}))
	s.pass(t0)

	deadline := t0.Add(5 * time.Second)
	s.apply(row(3, taskID(1), repov2.EventKindTaskAssigned, map[string]any{"worker_id": workerID(1), "process_id": processA, "attempt": 0, "at": t0, "timeout_at": deadline}))
	s.apply(row(4, taskID(1), repov2.EventKindTaskStarted, map[string]any{"attempt": 0, "at": t0}))
	require.Len(t, s.pass(deadline).Fails, 1)

	// refused, or its transaction failed: the next pass decides it again, with no wait
	s.releaseUnwritten()
	require.Len(t, s.pass(deadline).Fails, 1)
}

func TestOnlyADAGRunHasNoExecutionTimeout(t *testing.T) {
	s := newTestScheduler()
	s.apply(row(1, taskID(1), repov2.EventKindTaskCreated, map[string]any{"action_id": "a", "queue": "a", "priority": 1, "is_durable": true, "slots": map[string]int32{repov2.SlotTypeDurable: 1}, "execution_timeout": 5 * time.Second}))

	dag := repository.DAGOrchestratorActionId("my-dag")
	s.apply(row(2, taskID(2), repov2.EventKindTaskCreated, map[string]any{"action_id": dag, "queue": dag, "priority": 1, "is_dag": true, "is_durable": true, "slots": map[string]int32{repov2.SlotTypeDurable: 1}, "execution_timeout": 5 * time.Second}))

	require.Equal(t, 5*time.Second, s.tasks[taskID(1)].execTimeout)
	require.Zero(t, s.tasks[taskID(2)].execTimeout)
}

func workerDown(eventID int64, worker uuid.UUID) repov2.EventRow {
	return row(eventID, worker, repov2.EventKindWorkerDown, map[string]any{"process_id": processA})
}

func TestRunningTaskOfADeadWorkerIsRequeued(t *testing.T) {
	s := newTestScheduler()
	s.apply(workerUp(1, workerID(1), 1, "a"))
	s.apply(row(2, taskID(1), repov2.EventKindTaskCreated, map[string]any{"action_id": "a", "queue": "a", "priority": 1, "is_durable": true, "slots": map[string]int32{repov2.SlotTypeDurable: 1}}))
	s.pass(t0)
	s.apply(assigned(3, taskID(1), workerID(1), 0, t0))
	s.apply(started(4, taskID(1)))

	require.Empty(t, s.pass(t0.Add(time.Hour)).Requeues, "a running task stays with a live worker")

	s.apply(workerDown(5, workerID(1)))

	d := s.pass(t0.Add(time.Hour))
	require.Len(t, d.Requeues, 1)
	require.Equal(t, repov2.RequeueWorkerDown, d.Requeues[0].Reason)
	require.Equal(t, int32(0), d.Requeues[0].Attempt)

	// pending: decided once
	require.Empty(t, s.pass(t0.Add(time.Hour+time.Second)).Requeues)

	s.apply(row(6, taskID(1), repov2.EventKindTaskRequeued, map[string]any{"abandoned_attempt": 0, "reason": repov2.RequeueWorkerDown}))
	require.Equal(t, int32(1), s.tasks[taskID(1)].reassigns)
}

func TestTaskOutOfReassignmentsIsFailedNotRequeued(t *testing.T) {
	s := newTestScheduler()
	s.apply(workerUp(1, workerID(1), 1, "a"))
	s.apply(row(2, taskID(1), repov2.EventKindTaskCreated, map[string]any{"action_id": "a", "queue": "a", "priority": 1, "slots": map[string]int32{repov2.SlotTypeDefault: 1}, "max_reassignments": 0}))
	s.pass(t0)
	s.apply(assigned(3, taskID(1), workerID(1), 0, t0))
	s.apply(started(4, taskID(1)))
	s.apply(workerDown(5, workerID(1)))

	d := s.pass(t0.Add(time.Second))
	require.Empty(t, d.Requeues)
	require.Len(t, d.Fails, 1)
	require.Equal(t, "max_reassignments", d.Fails[0].Reason)
	require.False(t, d.Fails[0].Retryable)
}

func TestReplayedDurableTaskStartsTheInvocationAfterItsLast(t *testing.T) {
	s := newTestScheduler()
	s.apply(row(1, workerID(1), repov2.EventKindWorkerUp, map[string]any{"process_id": processA, "actions": []string{"a"}, "slots": map[string]int32{repov2.SlotTypeDurable: 1}, "at": t0}))
	s.apply(row(2, taskID(1), repov2.EventKindTaskCreated, map[string]any{"action_id": "a", "queue": "a", "priority": 1, "is_durable": true, "slots": map[string]int32{repov2.SlotTypeDurable: 1}, "invocation_count": 2}))

	d := s.pass(t0)
	require.Len(t, d.Assignments, 1)
	require.Equal(t, int32(3), d.Assignments[0].InvocationCount)
}
