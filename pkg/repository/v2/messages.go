package v2

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// Waiter is the durable log entry of a task that waits on another task.
type Waiter struct {
	TaskID uuid.UUID `json:"task_id"`
	NodeID int64     `json:"node_id"`
	// DAG: the waiter is a DAG run, which the engine orchestrates when the entry is satisfied
	DAG bool `json:"dag,omitempty"`
}

// AssignedRow is the part of a v2_active_runs row the dispatcher builds the worker's action
// from. The JSON names are the column names.
type AssignedRow struct {
	ID                 uuid.UUID       `json:"id"`
	TaskVersionID      uuid.UUID       `json:"task_version_id"`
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
	// DispatchMessageWorkerDown: the scheduler's liveness verdict on a worker whose stream is on
	// this process (WORKER_DOWN is in the log); close the stream.
	DispatchMessageWorkerDown DispatchMessageKind = "worker_down"
	// DispatchMessageCancel: the scheduler cancelled a task assigned to a worker whose stream is on
	// this process (TASK_CANCELLED is in the log); tell the worker to stop it.
	DispatchMessageCancel DispatchMessageKind = "cancel"
)

// DispatchMessage is one payload of a push on a process's dispatch subject
// (msgqueue.V2DispatchTopic). The scheduler publishes it once the pass that wrote the decision
// has committed; the dispatcher delivers it to the worker's stream and keeps nothing. A lost
// assignment is covered by the scheduler's acknowledgement timeout, a lost satisfied entry by the
// durable stream's reconnect replay.
type DispatchMessage struct {
	Kind      DispatchMessageKind `json:"kind"`
	Trace     map[string]string   `json:"trace,omitempty"`
	TenantID  uuid.UUID           `json:"tenant_id"`
	Namespace string              `json:"namespace"`
	// TenantNamespaceID is the namespace's surrogate (v2_tenant_namespace.id): with the chunk it keys
	// every read of an event the message references, (tenant_namespace_id, topic_id, id).
	TenantNamespaceID int64     `json:"tenant_namespace_id"`
	TaskID            uuid.UUID `json:"task_id"`

	// assign, worker_down; At is the instant of a worker_down verdict
	WorkerID       uuid.UUID  `json:"worker_id,omitempty"`
	At             *time.Time `json:"at,omitempty"`
	IsDurable      bool       `json:"is_durable,omitempty"`
	CreatedChunkID int64      `json:"created_chunk_id,omitempty"`
	CreatedEventID int64      `json:"created_event_id,omitempty"`
	// Attempt is which assignment of the task this is; the worker's reports name it.
	Attempt int32 `json:"attempt"`
	// The task's row as it is after the assignment, its input when small enough to ride along
	// (base64; absent means read it from the log), and for a durable task the invocation this
	// assignment started and where its log stands.
	Task            *AssignedRow `json:"task,omitempty"`
	Input           *string      `json:"input,omitempty"`
	InvocationCount *int32       `json:"invocation_count,omitempty"`
	// LatestNodeID is the last node of a durable task's log at the time of the assignment: zero
	// unless an earlier invocation got as far as writing to it.
	LatestNodeID *int64 `json:"latest_node_id,omitempty"`
	// LatestSatisfiedOrder is the order of the log's last satisfied entry at the time of the
	// assignment: the invocation is told of the entries satisfied after it in their order
	LatestSatisfiedOrder *int64 `json:"latest_satisfied_order,omitempty"`
	// Waiter is who waits on the task, so that whoever finalizes it can satisfy the wait
	Waiter *Waiter `json:"waiter,omitempty"`

	// entry_satisfied: TaskID is the waiting (parent) task
	NodeID           int64     `json:"node_id,omitempty"`
	SatisfiedByTask  uuid.UUID `json:"satisfied_by_task,omitempty"`
	SatisfiedStatus  string    `json:"satisfied_status,omitempty"`
	SatisfiedChunkID int64     `json:"satisfied_chunk_id,omitempty"`
	SatisfiedOrder   int64     `json:"satisfied_order,omitempty"`
	SatisfiedEventID int64     `json:"satisfied_event_id,omitempty"`
	// SatisfiedDAG: the waiting task is a DAG run, whose operator reads a step's result as the
	// output the step returned (the dispatcher unwraps the {name: output} body for it)
	SatisfiedDAG bool `json:"satisfied_dag,omitempty"`
}

// SatisfiedEntry is a durable log entry whose DURABLE_ENTRY_SATISFIED event is written and that
// is ready to be sent to its worker.
type SatisfiedEntry struct {
	Waiter
	TenantID        uuid.UUID
	InvocationCount int32
	// SatisfiedOrder is the entry's place in the order its task's entries were satisfied; zero
	// when the deliverer could not know it.
	SatisfiedOrder int64
	Status         string
	Payload        []byte
	Trace          map[string]string
}
