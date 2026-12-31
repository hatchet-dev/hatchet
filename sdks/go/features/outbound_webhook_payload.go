package features

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/client/rest"
	"github.com/hatchet-dev/hatchet/pkg/enums"
)

// TaskWebhookData holds the fields that are sent for every outbound webhook event.
type TaskWebhookData struct {
	TaskExternalID uuid.UUID `json:"task_external_id"`
	RetryCount     int32     `json:"retry_count"`
	TaskName       string    `json:"task_name"`
	StepID         uuid.UUID `json:"step_id"`
	WorkflowRunID  uuid.UUID `json:"workflow_run_id"`
}

// Task returns the fields that are sent for every outbound webhook event.
func (d TaskWebhookData) Task() TaskWebhookData {
	return d
}

// TaskStartedWebhookData is the data of a task-started event.
type TaskStartedWebhookData struct {
	TaskWebhookData
	WorkerID   *uuid.UUID `json:"worker_id"`
	AssignedAt *time.Time `json:"assigned_at"`
	AckedAt    time.Time  `json:"acked_at"`
}

// TaskCompletedWebhookData is the data of a task-completed event.
type TaskCompletedWebhookData struct {
	TaskWebhookData
}

// TaskFailedWebhookReason is why a task failed.
type TaskFailedWebhookReason string

const (
	TaskFailedWebhookReasonError                      TaskFailedWebhookReason = "error"
	TaskFailedWebhookReasonExecutionTimedOut          TaskFailedWebhookReason = "execution-timed-out"
	TaskFailedWebhookReasonSchedulingTimedOut         TaskFailedWebhookReason = "scheduling-timed-out"
	TaskFailedWebhookReasonMaxReassignmentsReached    TaskFailedWebhookReason = "max-reassignments-reached"
	TaskFailedWebhookReasonExpressionEvaluationFailed TaskFailedWebhookReason = "expression-evaluation-failed"
)

// TaskFailedWebhookData is the data of a task-failed event.
type TaskFailedWebhookData struct {
	TaskWebhookData
	Reason TaskFailedWebhookReason `json:"reason"`
}

// TaskCancelledWebhookData is the data of a task-cancelled event.
type TaskCancelledWebhookData struct {
	TaskWebhookData
}

// OutboundWebhookData is one of TaskStartedWebhookData, TaskCompletedWebhookData,
// TaskFailedWebhookData, or TaskCancelledWebhookData.
type OutboundWebhookData interface {
	Task() TaskWebhookData
}

// OutboundWebhookPayload is the body of an outbound webhook request. Unmarshalling a request
// body into it sets Data to the type that matches EventType, so use a type switch on Data to
// read the fields that are specific to an event.
type OutboundWebhookPayload struct {
	EventType            rest.V1OutboundWebhookEventType `json:"event_type"`
	WorkflowID           uuid.UUID                       `json:"workflow_id"`
	TimestampUnixSeconds int64                           `json:"timestamp_unix_seconds"`
	Data                 OutboundWebhookData             `json:"data"`
}

func (p *OutboundWebhookPayload) UnmarshalJSON(body []byte) error {
	var raw struct {
		EventType            rest.V1OutboundWebhookEventType `json:"event_type"`
		WorkflowID           uuid.UUID                       `json:"workflow_id"`
		TimestampUnixSeconds int64                           `json:"timestamp_unix_seconds"`
		Data                 json.RawMessage                 `json:"data"`
	}

	if err := json.Unmarshal(body, &raw); err != nil {
		return err
	}

	data, err := unmarshalOutboundWebhookData(raw.EventType, raw.Data)
	if err != nil {
		return err
	}

	*p = OutboundWebhookPayload{
		EventType:            raw.EventType,
		WorkflowID:           raw.WorkflowID,
		TimestampUnixSeconds: raw.TimestampUnixSeconds,
		Data:                 data,
	}

	return nil
}

func unmarshalOutboundWebhookData(eventType rest.V1OutboundWebhookEventType, data json.RawMessage) (OutboundWebhookData, error) {
	switch eventType {
	case enums.V1OutboundWebhookEventTypeTaskStarted:
		return unmarshalWebhookDataAs[TaskStartedWebhookData](data)
	case enums.V1OutboundWebhookEventTypeTaskCompleted:
		return unmarshalWebhookDataAs[TaskCompletedWebhookData](data)
	case enums.V1OutboundWebhookEventTypeTaskFailed:
		return unmarshalWebhookDataAs[TaskFailedWebhookData](data)
	case enums.V1OutboundWebhookEventTypeTaskCancelled:
		return unmarshalWebhookDataAs[TaskCancelledWebhookData](data)
	default:
		return nil, fmt.Errorf("unknown outbound webhook event type %q", eventType)
	}
}

func unmarshalWebhookDataAs[T OutboundWebhookData](data json.RawMessage) (OutboundWebhookData, error) {
	var parsed T

	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, fmt.Errorf("could not unmarshal outbound webhook data: %w", err)
	}

	return parsed, nil
}
