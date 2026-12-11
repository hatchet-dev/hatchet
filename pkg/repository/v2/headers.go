package v2

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// The headers of the log's events (event-sourced scheduler design 2.1, 2.2, 2.4): the JSON part of
// a framed payload. The writers frame them and the scheduler's state machine decodes them, from
// the same types. A kind's header fills the fields its row says.

// TaskCreatedHeader carries every column of the task's active row that is not derived from its
// version, so the views can be rebuilt from the log (the finalized row does not copy
// additional_metadata: it is read from here through created_event_id).
type TaskCreatedHeader struct {
	Namespace           string                  `json:"namespace"`
	TaskVersionID       uuid.UUID               `json:"task_version_id"`
	Revision            int64                   `json:"revision"`
	ActionID            string                  `json:"action_id"`
	Queue               string                  `json:"queue"`
	Priority            int32                   `json:"priority"`
	SlotType            string                  `json:"slot_type"`
	Sticky              sqlcv2.V2StickyStrategy `json:"sticky"`
	DesiredWorker       *uuid.UUID              `json:"desired_worker_id,omitempty"`
	DesiredWorkerLabels json.RawMessage         `json:"desired_worker_labels,omitempty"`
	RootTaskID          uuid.UUID               `json:"root_task_id"`
	ParentTaskID        *uuid.UUID              `json:"parent_task_id,omitempty"`
	ChildIndex          *int32                  `json:"child_index,omitempty"`
	ChildKey            *string                 `json:"child_key,omitempty"`
	AdditionalMetadata  json.RawMessage         `json:"additional_metadata,omitempty"`
	IdempotencyKey      *string                 `json:"idempotency_key,omitempty"`
	Waiter              *Waiter                 `json:"waiter,omitempty"`
	Trigger             *taskTrigger            `json:"trigger,omitempty"`
	// Concurrency is in position order: a task runs once every group has admitted it
	Concurrency []TaskConcurrency `json:"concurrency,omitempty"`
	RateLimits  []TaskRateLimit   `json:"rate_limits,omitempty"`
}

// TaskConcurrency is one concurrency strategy of a task, evaluated when the task was created.
type TaskConcurrency struct {
	// StrategyID is the strategy the key is a group of, from ConcurrencyStrategyID
	StrategyID string                            `json:"strategy_id"`
	Key        string                            `json:"key"`
	Strategy   sqlcv2.V2ConcurrencyLimitStrategy `json:"strategy"`
	MaxRuns    int32                             `json:"max_runs"`
}

// TaskRateLimit is one rate limit a task consumes, evaluated when the task was created. Limit and
// Window are set when the task defines the key's limit itself.
type TaskRateLimit struct {
	Key    string        `json:"key"`
	Units  int32         `json:"units"`
	Limit  *int32        `json:"limit,omitempty"`
	Window time.Duration `json:"window,omitempty"`
}

type taskTrigger struct {
	EventID uuid.UUID `json:"event_id"`
}

// ReportHeader is the header of a worker's reports: TASK_STARTED and the final events.
type ReportHeader struct {
	Attempt         *int32           `json:"attempt,omitempty"`
	At              time.Time        `json:"at"`
	Reason          string           `json:"reason,omitempty"`
	Error           *string          `json:"error,omitempty"`
	SatisfiedWaiter *SatisfiedWaiter `json:"satisfied_waiter,omitempty"`
}

// SatisfiedWaiter is the durable log entry a final event satisfied; DeliveredBy is the process that
// told the waiting worker, nil when none could and the scheduler routes it.
type SatisfiedWaiter struct {
	Waiter
	DeliveredBy *uuid.UUID `json:"delivered_by,omitempty"`
}

// TaskAssignedHeader is the scheduler's TASK_ASSIGNED.
type TaskAssignedHeader struct {
	WorkerID        uuid.UUID `json:"worker_id"`
	ProcessID       uuid.UUID `json:"process_id"`
	Attempt         int32     `json:"attempt"`
	At              time.Time `json:"at"`
	InvocationCount int32     `json:"invocation_count,omitempty"`
	// the slots held and the units admitted by this assignment (design 2.3)
	ConcurrencyHeld []HeldSlot      `json:"concurrency_held"`
	RateLimits      []AdmittedUnits `json:"rate_limits"`
}

type HeldSlot struct {
	Key      string `json:"key"`
	Position int32  `json:"position"`
}

type AdmittedUnits struct {
	Key         string    `json:"key"`
	Units       int32     `json:"units"`
	WindowStart time.Time `json:"window_start"`
}

// RequeueReason is why the scheduler gave up on an assignment.
type RequeueReason string

// RequeueUnacknowledged: no worker reported on the assignment in time.
const RequeueUnacknowledged RequeueReason = "unacknowledged"

// TaskRequeuedHeader is the scheduler's TASK_REQUEUED.
type TaskRequeuedHeader struct {
	AbandonedAttempt int32         `json:"abandoned_attempt"`
	Reason           RequeueReason `json:"reason"`
	At               time.Time     `json:"at"`
}

// AssignmentLostHeader is the scheduler's TASK_ASSIGNMENT_LOST.
type AssignmentLostHeader struct {
	Attempt   int32     `json:"attempt"`
	WorkerID  uuid.UUID `json:"worker_id"`
	ProcessID uuid.UUID `json:"process_id"`
	At        time.Time `json:"at"`
}

// WorkerDownReason is why WORKER_DOWN was appended.
type WorkerDownReason string

const (
	// the ingestion layer's
	WorkerDownStreamClosed WorkerDownReason = "stream_closed"
	WorkerDownUnsubscribed WorkerDownReason = "unsubscribed"
	// the scheduler's verdict
	WorkerDownHeartbeatTimeout WorkerDownReason = "heartbeat_timeout"
)

// WorkerHeader is the header of every WORKER_* event (design 2.2).
type WorkerHeader struct {
	Namespace        string           `json:"namespace,omitempty"`
	Name             string           `json:"name,omitempty"`
	At               time.Time        `json:"at,omitzero"`
	ProcessID        *uuid.UUID       `json:"process_id,omitempty"`
	DurableProcessID *uuid.UUID       `json:"durable_process_id,omitempty"`
	Reason           WorkerDownReason `json:"reason,omitempty"`
	// LastHeartbeatAt is on a heartbeat_timeout verdict
	LastHeartbeatAt *time.Time       `json:"last_heartbeat_at,omitempty"`
	Actions         []string         `json:"actions,omitempty"`
	Slots           map[string]int32 `json:"slots,omitempty"`
	Labels          []WorkerLabel    `json:"labels,omitempty"`
	SDK             *WorkerSDK       `json:"sdk,omitempty"`
}

// RateLimitHeader is the header of the RATE_LIMIT_* events on a key's topic.
type RateLimitHeader struct {
	Namespace   string        `json:"namespace"`
	Key         string        `json:"key"`
	Limit       int32         `json:"limit,omitempty"`
	Window      time.Duration `json:"window,omitempty"`
	PausedUntil *time.Time    `json:"paused_until,omitempty"`
}

// userEventHeader is the header of USER_EVENT_RECEIVED; the body is the event's payload. The
// metadata is here because the event's OLAP row (05b-olap-core.md) is projected from the header.
type userEventHeader struct {
	Namespace          string          `json:"namespace"`
	Key                string          `json:"key"`
	AdditionalMetadata json.RawMessage `json:"additional_metadata,omitempty"`
	// TriggeringWebhookName is set for an event an incoming webhook received (v1_event.triggering_webhook_name)
	TriggeringWebhookName *string `json:"triggering_webhook_name,omitempty"`
	// Scope is the event's filter scope as the caller sent or a webhook's expression evaluated it
	// (v1_event.scope); recorded on the event, evaluated by no filter in phase 1
	Scope *string `json:"scope,omitempty"`
}

type durableEntryHeader struct {
	NodeID          int64     `json:"node_id"`
	InvocationCount int32     `json:"invocation_count,omitempty"`
	Kind            string    `json:"kind,omitempty"`
	TaskID          uuid.UUID `json:"task_id"`
	Status          string    `json:"status,omitempty"`
	ChunkID         int64     `json:"chunk_id,omitempty"`
}
