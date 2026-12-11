package v2

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// A task command is a pure decide function and a thin shell around it. decide takes the command and
// the locked state of the rows the command touches, and returns the events to append, each with the
// view changes that project it, or a refusal. It does no I/O and reads no clock: ids, times and the
// chunk the events land in are arguments. The shell (commandTx) locks and reads the rows, calls
// decide and writes what it returned, in one transaction.

// Refusals: the rows a command touches do not allow it, and nothing is written.
var (
	// the task is final, or not the tenant's
	errTaskNotActive = errors.New("task is not active")
	// the report comes from an attempt that has since been requeued
	errTaskOtherAttempt = errors.New("task is on another attempt")
	// the durable task has been invoked again since the request was made
	errStaleInvocation = errors.New("durable task is on another invocation")
	// the durable task's log has moved past the node the request extends
	errDurableLogMoved = errors.New("durable task log has moved")
)

// IsTaskNotActive: a worker's report cannot apply because the task is finalized (or unknown to the
// tenant), or because it comes from an attempt that has since been requeued. Either way it is a
// duplicate or arrives too late, and is dropped rather than retried.
func IsTaskNotActive(err error) bool {
	return errors.Is(err, errTaskNotActive) || errors.Is(err, errTaskOtherAttempt)
}

// IsStaleInvocation: a durable task request came from an invocation that has been superseded, or
// from a process whose view of the task's log is behind.
func IsStaleInvocation(err error) bool {
	return errors.Is(err, errStaleInvocation) || errors.Is(err, errDurableLogMoved)
}

// activeRun is what a decision reads from a task's locked v2_active_runs row; nil when the task is
// not active.
type activeRun struct {
	Attempt int32
}

// durableLog is what a decision reads from a task's locked v2_durable_log_view row; nil when the
// task is not durable or is already final.
type durableLog struct {
	InvocationCount      int32
	LatestNodeID         int64
	LatestSatisfiedOrder int64
}

// appendOp is one event to append and the view changes that project it. The shell writes the
// event, then its changes, so each change's last_event_id is that event's id.
type appendOp struct {
	TopicID uuid.UUID
	Kind    EventKind
	Header  any
	Body    []byte
	Views   []viewChange
}

// The view changes a decision returns. Each is one write to one view (see their queue methods).

// runCreated inserts the task's v2_active_runs row.
type runCreated struct {
	Task              *CreateTaskOpts
	ScheduleTimeoutAt time.Time
}

// runStarted marks the active row RUNNING.
type runStarted struct {
	TaskID    uuid.UUID
	StartedAt time.Time
}

// runFinalized moves the active row to v2_finalized_runs. StartedAt is the start written in the
// same batch, for a task whose active row does not have one yet.
type runFinalized struct {
	TaskID       uuid.UUID
	Status       TaskFinalStatus
	StartedAt    *time.Time
	FinalizedAt  time.Time
	ErrorMessage *string
}

// durableLogCreated inserts a durable task's v2_durable_log_view row.
type durableLogCreated struct {
	TaskID uuid.UUID
}

// durableLogClosed deletes a final durable task's log row and its wait conditions.
type durableLogClosed struct {
	TaskID uuid.UUID
}

// durableEntryCreated moves a durable task's log to its new latest node.
type durableEntryCreated struct {
	TaskID uuid.UUID
	NodeID int64
}

// durableEntrySatisfied bumps a durable task's satisfied order.
type durableEntrySatisfied struct {
	TaskID uuid.UUID
}

// waitRegistered inserts the TASK_COMPLETION wait of a durable task's entry on a child.
type waitRegistered struct {
	TaskID          uuid.UUID
	NodeID          int64
	WaitForTaskID   uuid.UUID
	ReadableDataKey string
}

// waitDeleted deletes that wait once the child's end satisfies the entry.
type waitDeleted struct {
	TaskID        uuid.UUID
	NodeID        int64
	WaitForTaskID uuid.UUID
}

// decideCreate appends USER_EVENT_RECEIVED for each event, then TASK_CREATED for each task. Every
// row it writes is new, so it reads nothing and refuses nothing.
func decideCreate(namespace string, events []*UserEvent, tasks []CreateTaskOpts, now time.Time) []appendOp {
	ops := make([]appendOp, 0, len(events)+len(tasks))

	// the events ahead of the tasks they triggered: a reader of the log sees the cause first
	for _, e := range events {
		ops = append(ops, appendOp{
			TopicID: e.ID,
			Kind:    EventKindUserEventReceived,
			Header:  userEventHeader{Namespace: namespace, Key: e.Key},
			Body:    e.Payload,
		})
	}

	for i := range tasks {
		ops = append(ops, taskCreated(namespace, &tasks[i], nil, now))
	}

	return ops
}

// decideSpawn extends a durable parent's log with one entry per child, registers the parent's wait
// on each, and creates the children. tasks' node ids continue the parent's log from its latest
// node. parentRun is read only when the parent's held start report is written with the spawn
// (spawn.StartedAt), which is then appended first.
func decideSpawn(namespace string, spawn DurableSpawn, tasks []CreateTaskOpts, parentRun *activeRun, parentLog *durableLog, now time.Time) ([]appendOp, error) {
	ops := make([]appendOp, 0, 1+2*len(tasks))

	if spawn.StartedAt != nil {
		if err := checkRun(spawn.TaskID, parentRun, spawn.Attempt); err != nil {
			return nil, err
		}

		ops = append(ops, taskStarted(spawn.TaskID, spawn.Attempt, *spawn.StartedAt))
	}

	// node ids are handed out by the process holding the parent's durable stream: this is what
	// stops a superseded invocation, or a second process, from writing into the same log
	switch {
	case parentLog == nil:
		return nil, fmt.Errorf("durable task %s: %w", spawn.TaskID, errTaskNotActive)
	case parentLog.InvocationCount != spawn.InvocationCount:
		return nil, fmt.Errorf("durable task %s is on invocation %d, not %d: %w", spawn.TaskID, parentLog.InvocationCount, spawn.InvocationCount, errStaleInvocation)
	case parentLog.LatestNodeID != tasks[0].NodeID-1:
		return nil, fmt.Errorf("durable task %s log is at node %d, not %d: %w", spawn.TaskID, parentLog.LatestNodeID, tasks[0].NodeID-1, errDurableLogMoved)
	}

	for i := range tasks {
		t := &tasks[i]

		// the parent's entry and its wait on the child come before the child's TASK_CREATED: the
		// wait's pointer is the entry's event
		ops = append(ops,
			appendOp{
				TopicID: spawn.TaskID,
				Kind:    EventKindDurableEntryCreated,
				Header:  durableEntryHeader{NodeID: t.NodeID, InvocationCount: spawn.InvocationCount, Kind: "RUN", TaskID: t.ID},
				Views: []viewChange{
					durableEntryCreated{TaskID: spawn.TaskID, NodeID: t.NodeID},
					waitRegistered{TaskID: spawn.TaskID, NodeID: t.NodeID, WaitForTaskID: t.ID, ReadableDataKey: t.Config.Name},
				},
			},
			taskCreated(namespace, t, &Waiter{TaskID: spawn.TaskID, NodeID: t.NodeID}, now),
		)
	}

	return ops, nil
}

// decideStart appends TASK_STARTED. attempt, when the worker named one, must be the task's current
// attempt.
func decideStart(taskID uuid.UUID, attempt *int32, run *activeRun, now time.Time) ([]appendOp, error) {
	if err := checkRun(taskID, run, attempt); err != nil {
		return nil, err
	}

	return []appendOp{taskStarted(taskID, attempt, now)}, nil
}

// decideFinalize appends the task's final event and, when a durable task waits on it, satisfies the
// waiting entry: DURABLE_ENTRY_SATISFIED on the waiter's topic, in the same transaction, so there is
// no state in which the task is final and the entry is not. own is the task's own durable log;
// waiter is the waiting task's, nil when that task is already final: then nothing is appended to
// its topic, whose final event stays its last. chunkID is the chunk the events land in, which the
// entry names so the waiter can read the output without it being copied. The satisfied entry is
// returned when the caller delivers it itself (opts.DeliveredBy).
func decideFinalize(opts FinalizeTaskOpts, run *activeRun, own, waiter *durableLog, now time.Time, chunkID int64) ([]appendOp, *SatisfiedEntry, error) {
	if err := checkRun(opts.TaskID, run, opts.Attempt); err != nil {
		return nil, nil, err
	}

	kind, ok := finalEventKinds[opts.Status]

	if !ok {
		return nil, nil, fmt.Errorf("no event kind for final status %s", opts.Status)
	}

	// a NUL in the worker's error message is rejected by a text column and would fail the whole
	// batch (v1 strips it too since #5774)
	errorMessage := opts.ErrorMessage

	if errorMessage != nil && strings.ContainsRune(*errorMessage, 0) {
		msg := strings.ReplaceAll(*errorMessage, "\x00", "")
		errorMessage = &msg
	}

	ops := make([]appendOp, 0, 3)

	if opts.StartedAt != nil {
		// the held start report goes ahead of the final event; the finalized row takes its time
		ops = append(ops, appendOp{
			TopicID: opts.TaskID,
			Kind:    EventKindTaskStarted,
			Header:  reportHeader{Attempt: opts.Attempt, At: *opts.StartedAt},
		})
	}

	satisfies := opts.Waiter != nil && waiter != nil
	header := reportHeader{Attempt: opts.Attempt, At: now, Reason: "worker_report", Error: errorMessage}

	if satisfies {
		header.SatisfiedWaiter = &satisfiedWaiter{Waiter: *opts.Waiter, DeliveredBy: opts.DeliveredBy}
	}

	final := appendOp{
		TopicID: opts.TaskID,
		Kind:    kind,
		Header:  header,
		Body:    opts.Payload,
		Views: []viewChange{runFinalized{
			TaskID:       opts.TaskID,
			Status:       opts.Status,
			StartedAt:    opts.StartedAt,
			FinalizedAt:  now,
			ErrorMessage: errorMessage,
		}},
	}

	if own != nil {
		final.Views = append(final.Views, durableLogClosed{TaskID: opts.TaskID})
	}

	ops = append(ops, final)

	if !satisfies {
		return ops, nil, nil
	}

	ops = append(ops, appendOp{
		TopicID: opts.Waiter.TaskID,
		Kind:    EventKindDurableEntrySatisfied,
		Header:  durableEntryHeader{NodeID: opts.Waiter.NodeID, TaskID: opts.TaskID, Status: string(opts.Status), ChunkID: chunkID},
		Views: []viewChange{
			durableEntrySatisfied{TaskID: opts.Waiter.TaskID},
			waitDeleted{TaskID: opts.Waiter.TaskID, NodeID: opts.Waiter.NodeID, WaitForTaskID: opts.TaskID},
		},
	})

	if opts.DeliveredBy == nil {
		// the scheduler routes the entry to the waiter's stream
		return ops, nil, nil
	}

	return ops, &SatisfiedEntry{
		Waiter:          *opts.Waiter,
		InvocationCount: waiter.InvocationCount,
		// the waiter's row is locked, so this is the order the update below writes
		SatisfiedOrder: waiter.LatestSatisfiedOrder + 1,
		Status:         string(opts.Status),
		Payload:        opts.Payload,
	}, nil
}

// checkRun refuses a report for a task that is not active, or that names another attempt than
// the task's current one.
func checkRun(taskID uuid.UUID, run *activeRun, attempt *int32) error {
	if run == nil {
		return fmt.Errorf("task %s: %w", taskID, errTaskNotActive)
	}

	if attempt != nil && *attempt != run.Attempt {
		return fmt.Errorf("task %s is on attempt %d, not %d: %w", taskID, run.Attempt, *attempt, errTaskOtherAttempt)
	}

	return nil
}

func taskStarted(taskID uuid.UUID, attempt *int32, at time.Time) appendOp {
	return appendOp{
		TopicID: taskID,
		Kind:    EventKindTaskStarted,
		Header:  reportHeader{Attempt: attempt, At: at},
		Views:   []viewChange{runStarted{TaskID: taskID, StartedAt: at}},
	}
}

// taskCreated is a task's TASK_CREATED and its rows. waiter is the durable entry the task is, when
// a durable parent spawned it.
func taskCreated(namespace string, t *CreateTaskOpts, waiter *Waiter, now time.Time) appendOp {
	header := taskCreatedHeader{
		Namespace:           namespace,
		TaskVersionID:       t.Config.ID,
		Revision:            t.Config.Revision,
		ActionID:            t.Config.ActionID,
		Queue:               t.Config.ActionID,
		Priority:            t.priority(),
		SlotType:            t.Config.SlotType(),
		Sticky:              t.Config.Sticky,
		DesiredWorker:       t.DesiredWorkerID,
		DesiredWorkerLabels: t.DesiredWorkerLabels,
		RootTaskID:          t.RootTaskID,
		ParentTaskID:        t.ParentTaskID,
		ChildIndex:          t.ChildIndex,
		ChildKey:            t.ChildKey,
		AdditionalMetadata:  t.AdditionalMetadata,
		Waiter:              waiter,
	}

	if t.TriggeringEventID != nil {
		header.Trigger = &taskTrigger{EventID: *t.TriggeringEventID}
	}

	views := []viewChange{runCreated{Task: t, ScheduleTimeoutAt: now.Add(t.Config.ScheduleTimeout)}}

	if t.Config.IsDurable() {
		views = append(views, durableLogCreated{TaskID: t.ID})
	}

	return appendOp{TopicID: t.ID, Kind: EventKindTaskCreated, Header: header, Body: t.Input, Views: views}
}
