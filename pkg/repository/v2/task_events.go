package v2

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// TaskEventType is the type of a task's event as the API reports it (v1's V1EventTypeOlap).
type TaskEventType string

const (
	TaskEventQueued     TaskEventType = "QUEUED"
	TaskEventAssigned   TaskEventType = "ASSIGNED"
	TaskEventStarted    TaskEventType = "STARTED"
	TaskEventFinished   TaskEventType = "FINISHED"
	TaskEventFailed     TaskEventType = "FAILED"
	TaskEventCancelled  TaskEventType = "CANCELLED"
	TaskEventSkipped    TaskEventType = "SKIPPED"
	TaskEventRetrying   TaskEventType = "RETRYING"
	TaskEventReassigned TaskEventType = "REASSIGNED"
)

// TaskEvent is one event of a task's history, read from its topic.
type TaskEvent struct {
	// ID is the log event's; a retry's FAILED and RETRYING share it
	ID         int64
	TaskID     uuid.UUID
	Type       TaskEventType
	At         time.Time
	Message    string
	Error      *string
	WorkerID   *uuid.UUID
	RetryCount int32
}

// ListTaskEvents reads a task's history from its topic, oldest first. A retried attempt is a
// FAILED event, then a RETRYING one.
func (r *viewController) ListTaskEvents(ctx context.Context, tenantID, taskID uuid.UUID) ([]*TaskEvent, error) {
	runs, err := r.LookupRuns(ctx, tenantID, []uuid.UUID{taskID})

	if err != nil {
		return nil, err
	}

	if len(runs) == 0 {
		return nil, fmt.Errorf("task %s not found", taskID)
	}

	place, err := r.partitions.Resolve(ctx, tenantID, runs[0].Namespace)

	if err != nil {
		return nil, err
	}

	rows, err := r.topicEvents(ctx, place, runs[0])

	if err != nil {
		return nil, err
	}

	var (
		out     []*TaskEvent
		attempt int32
	)

	for _, row := range rows {
		header, err := HeaderOf(row.Payload)

		if err != nil {
			return nil, err
		}

		ev := &TaskEvent{ID: row.ID, TaskID: taskID, At: row.InsertedAt.Time, RetryCount: attempt}

		switch EventKind(row.Kind) { // nolint: exhaustive // the task's lifecycle events; the rest are not shown
		case EventKindTaskCreated:
			var h TaskCreatedHeader

			if err := json.Unmarshal(header, &h); err != nil {
				return nil, err
			}

			attempt = h.Attempt
			ev.RetryCount, ev.Type, ev.Message = attempt, TaskEventQueued, "Task is queued."
		case EventKindTaskAssigned:
			var h TaskAssignedHeader

			if err := json.Unmarshal(header, &h); err != nil {
				return nil, err
			}

			attempt = h.Attempt
			ev.RetryCount, ev.Type, ev.Message, ev.WorkerID = attempt, TaskEventAssigned, "Assigned to worker.", &h.WorkerID
		case EventKindTaskStarted:
			ev.Type, ev.Message = TaskEventStarted, "Task started."
		case EventKindTaskCompleted:
			ev.Type, ev.Message = TaskEventFinished, "Task completed."
		case EventKindTaskFailed, EventKindTaskCancelled, EventKindTaskSkipped:
			var h ReportHeader

			if err := json.Unmarshal(header, &h); err != nil {
				return nil, err
			}

			ev.Type, ev.Message, ev.Error = TaskEventFailed, "Task failed.", h.Error

			switch EventKind(row.Kind) { // nolint: exhaustive // only the final kinds reach here; FAILED is the default above
			case EventKindTaskCancelled:
				ev.Type, ev.Message = TaskEventCancelled, "Task was cancelled."
			case EventKindTaskSkipped:
				ev.Type, ev.Message = TaskEventSkipped, "Task was skipped."
			}
		case EventKindTaskRequeued:
			var h TaskRequeuedHeader

			if err := json.Unmarshal(header, &h); err != nil {
				return nil, err
			}

			if h.Reason != RequeueRetry {
				ev.Type, ev.Message = TaskEventReassigned, requeueMessages[h.Reason]
				out = append(out, ev)

				continue
			}

			ev.Type, ev.Message, ev.Error = TaskEventFailed, "Task failed.", h.Error
			out = append(out, ev)

			out = append(out, &TaskEvent{ID: row.ID, TaskID: taskID, At: row.InsertedAt.Time, RetryCount: h.AbandonedAttempt + 1, Type: TaskEventRetrying, Message: retryMessage(h, row.InsertedAt.Time)})

			continue
		default:
			continue
		}

		out = append(out, ev)
	}

	return out, nil
}

// retryMessage is v1's message for a retry.
func retryMessage(h TaskRequeuedHeader, at time.Time) string {
	msg := fmt.Sprintf("This is retry number %d.", h.AbandonedAttempt+1)

	if h.RetryAt == nil {
		return msg
	}

	delay := h.RetryAt.Sub(at).Round(time.Millisecond)

	if h.Requested {
		return fmt.Sprintf("%s The task requested a retry in %s (%s).", msg, delay, h.RetryAt.Format(time.RFC3339))
	}

	return fmt.Sprintf("%s Retrying in %s (%s).", msg, delay, h.RetryAt.Format(time.RFC3339))
}

// requeueMessages are what a reassignment's event says, by why the scheduler gave up on the worker.
var requeueMessages = map[RequeueReason]string{
	RequeueUnacknowledged: "No worker acknowledged the task; it was queued again.",
	RequeueWorkerDown:     "The task's worker died; it was queued again.",
}
