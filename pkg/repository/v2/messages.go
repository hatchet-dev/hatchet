package v2

import (
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
)

// SchedulerTopic mirrors the SQL function v2_scheduler_topic: the one outbox topic the
// (tenant, namespace) scheduler consumes. Written by the ingestion layer only.
func SchedulerTopic(tenantID uuid.UUID, namespace string) string {
	return fmt.Sprintf("v2_sched.%s.%s", tenantID, namespace)
}

// DispatchTopic is the outbox topic a gRPC (dispatcher) process consumes. Written by schedulers
// only: it carries scheduling decisions back to the process that owns the worker's stream, which
// is the process that then writes the decision to the event log.
func DispatchTopic(processID uuid.UUID) string {
	return fmt.Sprintf("v2_dispatch.%s", processID)
}

type SchedulerMessageKind string

const (
	// SchedulerMessageTaskCreated: a task exists and wants a worker.
	SchedulerMessageTaskCreated SchedulerMessageKind = "task_created"
	// SchedulerMessageTaskFinalized: a task reached a final state; its slot is free and whoever
	// waits on it can be told.
	SchedulerMessageTaskFinalized SchedulerMessageKind = "task_finalized"
	// SchedulerMessageWorkerUp: a worker's listener is connected to a dispatcher.
	SchedulerMessageWorkerUp SchedulerMessageKind = "worker_up"
	// SchedulerMessageWorkerDown: a worker's listener went away.
	SchedulerMessageWorkerDown SchedulerMessageKind = "worker_down"
)

// SchedulerMessage is the payload of a message on a scheduler topic. One struct for every kind
// keeps the decode on the single-threaded loop to one unmarshal.
type SchedulerMessage struct {
	Kind SchedulerMessageKind `json:"kind"`

	// Trace is the trace context of whatever caused the message, so that one task is one trace
	// across the processes it passes through.
	Trace map[string]string `json:"trace,omitempty"`

	// EventID is the log event this message was written with (filled in SQL from the sequence).
	EventID int64 `json:"event_id,omitempty"`
	// ChunkID is the chunk that event is in.
	ChunkID int64 `json:"chunk_id,omitempty"`

	// task_created, task_finalized
	TaskID uuid.UUID `json:"task_id,omitempty"`

	// task_created
	ActionID string `json:"action_id,omitempty"`
	Priority int32  `json:"priority,omitempty"`
	SlotType string `json:"slot_type,omitempty"`
	// set when a durable task waits on this task: the entry of its log that the task's end satisfies
	Waiter *Waiter `json:"waiter,omitempty"`

	// task_finalized
	Status string `json:"status,omitempty"`
	// Undelivered is set when finalizing the task satisfied a durable log entry (the event is
	// written) but the process that wrote it does not hold the waiting task's durable stream:
	// the scheduler routes the delivery to the process that does.
	Undelivered *Waiter `json:"undelivered,omitempty"`

	// worker_up, worker_down
	WorkerID         uuid.UUID        `json:"worker_id,omitempty"`
	ProcessID        uuid.UUID        `json:"process_id,omitempty"`
	DurableProcessID *uuid.UUID       `json:"durable_process_id,omitempty"`
	Actions          []string         `json:"actions,omitempty"`
	Slots            map[string]int32 `json:"slots,omitempty"`
}

// Waiter is the durable log entry of a task that waits on another task.
type Waiter struct {
	TaskID uuid.UUID `json:"task_id"`
	NodeID int64     `json:"node_id"`
}

// AssignedRow is the part of a v2_active_tasks_view row the dispatcher builds the worker's action
// from. The JSON names are the column names.
type AssignedRow struct {
	ID                 uuid.UUID       `json:"id"`
	ConfigID           uuid.UUID       `json:"config_id"`
	RootTaskID         uuid.UUID       `json:"root_task_id"`
	ParentTaskID       *uuid.UUID      `json:"parent_task_id"`
	ChildIndex         *int32          `json:"child_index"`
	ChildKey           *string         `json:"child_key"`
	DisplayName        string          `json:"display_name"`
	ActionID           string          `json:"action_id"`
	Priority           int32           `json:"priority"`
	AdditionalMetadata json.RawMessage `json:"additional_metadata"`
	TriggeringEventID  *uuid.UUID      `json:"triggering_event_id"`
}

type DispatchMessageKind string

const (
	// DispatchMessageAssign: the task is assigned (TASK_ASSIGNED is in the log); send it to the worker.
	DispatchMessageAssign DispatchMessageKind = "assign"
	// DispatchMessageEntrySatisfied: a durable log entry of a task whose durable stream is on this
	// process is satisfied. The event is already in the log; this is the delivery.
	DispatchMessageEntrySatisfied DispatchMessageKind = "entry_satisfied"
)

// DispatchMessage is the payload of a message on a dispatch topic.
type DispatchMessage struct {
	Kind      DispatchMessageKind `json:"kind"`
	Trace     map[string]string   `json:"trace,omitempty"`
	TenantID  uuid.UUID           `json:"tenant_id"`
	Namespace string              `json:"namespace"`
	TaskID    uuid.UUID           `json:"task_id"`

	// assign
	WorkerID       uuid.UUID `json:"worker_id,omitempty"`
	IsDurable      bool      `json:"is_durable,omitempty"`
	CreatedChunkID int64     `json:"created_chunk_id,omitempty"`
	CreatedEventID int64     `json:"created_event_id,omitempty"`
	// Attempt is which assignment of the task this is; the worker's reports name it.
	Attempt int32 `json:"attempt"`
	// The three fields below are filled in SQL by the statement that inserts the message (see
	// InsertAssignment): the task's row as it is after the assignment, its input when small
	// enough to ride along (base64; absent means read it from the log), and for a durable task
	// the invocation this assignment started and where its log stands.
	Task            *AssignedRow `json:"task,omitempty"`
	Input           *string      `json:"input,omitempty"`
	InvocationCount *int32       `json:"invocation_count,omitempty"`
	// LatestNodeID is the last node of a durable task's log at the time of the assignment: zero
	// unless an earlier invocation got as far as writing to it.
	LatestNodeID *int64 `json:"latest_node_id,omitempty"`
	// Waiter is who waits on the task, so that whoever finalizes it can satisfy the wait
	Waiter *Waiter `json:"waiter,omitempty"`

	// entry_satisfied: TaskID is the waiting (parent) task
	NodeID           int64     `json:"node_id,omitempty"`
	SatisfiedByTask  uuid.UUID `json:"satisfied_by_task,omitempty"`
	SatisfiedStatus  string    `json:"satisfied_status,omitempty"`
	SatisfiedChunkID int64     `json:"satisfied_chunk_id,omitempty"`
	SatisfiedEventID int64     `json:"satisfied_event_id,omitempty"`
}
