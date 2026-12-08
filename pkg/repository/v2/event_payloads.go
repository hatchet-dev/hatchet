package v2

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// The payload of every event kind the ingestion layer writes. A payload is JSON and
// self-contained: together with the event row's own columns (id, tenant_id, topic_id, kind), the
// events of a topic carry everything the views hold about that topic, so the views can be rebuilt
// from the log alone. The json names follow the view columns they project onto.

// EventPayload is implemented by every typed payload.
type EventPayload interface {
	EventKind() EventKind
	missing() []string
}

// EventRef locates one event of the log.
type EventRef struct {
	ChunkID int64 `json:"chunk_id"`
	EventID int64 `json:"event_id"`
}

// DurableWaiter is the entry of a durable task's log that a spawned task's end satisfies.
type DurableWaiter struct {
	ParentTaskID uuid.UUID `json:"parent_task_id"`
	NodeID       int64     `json:"node_id"`
}

// TaskCreatedPayload is TASK_CREATED, on the new task's topic: every column the active view row
// is created with, and the input.
type TaskCreatedPayload struct {
	Namespace          string          `json:"namespace"`
	ConfigID           uuid.UUID       `json:"config_id"`
	IsDurable          bool            `json:"is_durable"`
	RootTaskID         uuid.UUID       `json:"root_task_id"`
	ParentTaskID       *uuid.UUID      `json:"parent_task_id,omitempty"`
	ChildIndex         *int32          `json:"child_index,omitempty"`
	ChildKey           *string         `json:"child_key,omitempty"`
	DisplayName        string          `json:"display_name"`
	ActionID           string          `json:"action_id"`
	Queue              string          `json:"queue"`
	Priority           int32           `json:"priority"`
	ScheduleTimeoutAt  time.Time       `json:"schedule_timeout_at"`
	TriggeringEventID  *uuid.UUID      `json:"triggering_event_id,omitempty"`
	AdditionalMetadata json.RawMessage `json:"additional_metadata,omitempty"`
	// Waiter is set on a task spawned by a durable task: the parent's entry its end satisfies.
	Waiter *DurableWaiter  `json:"waiter,omitempty"`
	Input  json.RawMessage `json:"input"`
}

func (*TaskCreatedPayload) EventKind() EventKind { return EventKindTaskCreated }

func (p *TaskCreatedPayload) missing() []string {
	var m []string

	m = need(m, p.Namespace != "", "namespace")
	m = need(m, p.ConfigID != uuid.Nil, "config_id")
	m = need(m, p.RootTaskID != uuid.Nil, "root_task_id")
	m = need(m, p.DisplayName != "", "display_name")
	m = need(m, p.ActionID != "", "action_id")
	m = need(m, p.Queue != "", "queue")
	m = need(m, !p.ScheduleTimeoutAt.IsZero(), "schedule_timeout_at")
	m = need(m, len(p.Input) > 0, "input")

	return m
}

// TaskStartedPayload is TASK_STARTED: the worker acknowledged the attempt.
type TaskStartedPayload struct {
	Attempt int32 `json:"attempt"`
	// StartedAt is when the worker reported the start, which can be earlier than the event when
	// the report was held back to ride with the worker's next write.
	StartedAt time.Time `json:"started_at"`
}

func (*TaskStartedPayload) EventKind() EventKind { return EventKindTaskStarted }

func (p *TaskStartedPayload) missing() []string {
	return need(nil, !p.StartedAt.IsZero(), "started_at")
}

// TaskCompletedPayload is TASK_COMPLETED, the task's final event.
type TaskCompletedPayload struct {
	Attempt int32           `json:"attempt"`
	Output  json.RawMessage `json:"output"`
}

func (*TaskCompletedPayload) EventKind() EventKind { return EventKindTaskCompleted }

func (p *TaskCompletedPayload) missing() []string {
	return need(nil, len(p.Output) > 0, "output")
}

// TaskFailedPayload is TASK_FAILED, the task's final event.
type TaskFailedPayload struct {
	Attempt      int32  `json:"attempt"`
	ErrorMessage string `json:"error_message"`
}

func (*TaskFailedPayload) EventKind() EventKind { return EventKindTaskFailed }

func (p *TaskFailedPayload) missing() []string {
	return need(nil, p.ErrorMessage != "", "error_message")
}

// DurableEntryCreatedPayload is DURABLE_ENTRY_CREATED, on the durable task's topic: an entry of its
// log that waits on a spawned task, and the wait condition it registers.
type DurableEntryCreatedPayload struct {
	NodeID          int64 `json:"node_id"`
	InvocationCount int32 `json:"invocation_count"`
	// Kind is the entry kind; RUN waits on ChildTaskID's end.
	Kind            string    `json:"kind"`
	ChildTaskID     uuid.UUID `json:"child_task_id"`
	ReadableDataKey string    `json:"readable_data_key"`
	OrGroupID       uuid.UUID `json:"or_group_id"`
}

func (*DurableEntryCreatedPayload) EventKind() EventKind { return EventKindDurableEntryCreated }

func (p *DurableEntryCreatedPayload) missing() []string {
	var m []string

	m = need(m, p.NodeID > 0, "node_id")
	m = need(m, p.Kind != "", "kind")
	m = need(m, p.ChildTaskID != uuid.Nil, "child_task_id")
	m = need(m, p.ReadableDataKey != "", "readable_data_key")
	m = need(m, p.OrGroupID != uuid.Nil, "or_group_id")

	return m
}

// DurableEntrySatisfiedPayload is DURABLE_ENTRY_SATISFIED, on the durable task's topic: the spawned
// task ended. SatisfiedOrder is the entry's place in the order the task's entries were satisfied,
// starting at 1; it is the order the worker is told, and the order of these events by id.
type DurableEntrySatisfiedPayload struct {
	NodeID          int64     `json:"node_id"`
	SatisfiedOrder  int64     `json:"satisfied_order"`
	ChildTaskID     uuid.UUID `json:"child_task_id"`
	Status          string    `json:"status"`
	ChildFinalEvent EventRef  `json:"child_final_event"`
}

func (*DurableEntrySatisfiedPayload) EventKind() EventKind { return EventKindDurableEntrySatisfied }

func (p *DurableEntrySatisfiedPayload) missing() []string {
	var m []string

	m = need(m, p.NodeID > 0, "node_id")
	m = need(m, p.SatisfiedOrder > 0, "satisfied_order")
	m = need(m, p.ChildTaskID != uuid.Nil, "child_task_id")
	m = need(m, p.Status != "", "status")
	m = need(m, p.ChildFinalEvent.ChunkID != 0, "child_final_event.chunk_id")
	m = need(m, p.ChildFinalEvent.EventID != 0, "child_final_event.event_id")

	return m
}

// UserEventReceivedPayload is USER_EVENT_RECEIVED, on the user event's own topic.
type UserEventReceivedPayload struct {
	Namespace          string          `json:"namespace"`
	Key                string          `json:"key"`
	Payload            json.RawMessage `json:"payload"`
	AdditionalMetadata json.RawMessage `json:"additional_metadata,omitempty"`
}

func (*UserEventReceivedPayload) EventKind() EventKind { return EventKindUserEventReceived }

func (p *UserEventReceivedPayload) missing() []string {
	var m []string

	m = need(m, p.Namespace != "", "namespace")
	m = need(m, p.Key != "", "key")
	m = need(m, len(p.Payload) > 0, "payload")

	return m
}

func need(missing []string, ok bool, field string) []string {
	if ok {
		return missing
	}

	return append(missing, field)
}

// EncodePayload is the bytes of the event's payload column.
func EncodePayload(p EventPayload) ([]byte, error) {
	if m := p.missing(); len(m) > 0 {
		return nil, fmt.Errorf("event kind %d payload is missing %s", p.EventKind(), strings.Join(m, ", "))
	}

	return json.Marshal(p)
}

// DecodePayload reads an event's payload as the type of its kind. It fails on a kind that has no
// payload type and on a payload that lacks a required field.
func DecodePayload(kind EventKind, data []byte) (EventPayload, error) {
	var p EventPayload

	switch kind {
	case EventKindTaskCreated:
		p = &TaskCreatedPayload{}
	case EventKindTaskStarted:
		p = &TaskStartedPayload{}
	case EventKindTaskCompleted:
		p = &TaskCompletedPayload{}
	case EventKindTaskFailed:
		p = &TaskFailedPayload{}
	case EventKindDurableEntryCreated:
		p = &DurableEntryCreatedPayload{}
	case EventKindDurableEntrySatisfied:
		p = &DurableEntrySatisfiedPayload{}
	case EventKindUserEventReceived:
		p = &UserEventReceivedPayload{}
	case EventKindTaskQueued, EventKindTaskAssigned, EventKindTaskCancelled, EventKindTaskRequeued, EventKindDurableInvocationStarted:
		// written by the scheduler, or not written yet
		return nil, fmt.Errorf("event kind %d has no payload type", kind)
	default:
		return nil, fmt.Errorf("event kind %d has no payload type", kind)
	}

	if err := json.Unmarshal(data, p); err != nil {
		return nil, fmt.Errorf("event kind %d payload is not JSON of its type: %w", kind, err)
	}

	if m := p.missing(); len(m) > 0 {
		return nil, fmt.Errorf("event kind %d payload is missing %s", kind, strings.Join(m, ", "))
	}

	return p, nil
}
