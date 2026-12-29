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
	Namespace     string    `json:"namespace"`
	TaskVersionID uuid.UUID `json:"task_version_id"`
	ActionID      string    `json:"action_id"`
	Queue         string    `json:"queue"`
	Priority      int32     `json:"priority"`
	// IsDurable: the task keeps a durable log (the version's is_durable); Slots is what it needs
	// free on its worker, units by slot type (the version's slot request rows, never empty)
	IsDurable bool             `json:"is_durable,omitempty"`
	Slots     map[string]int32 `json:"slots,omitempty"`
	// IsDAG: the run is a DAG's, which the namespace's DAG operator runs; its sticky strategy,
	// desired worker and desired worker labels below are its steps' (dagStepTask), not its own
	IsDAG               bool                    `json:"is_dag,omitempty"`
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
	// Attempt is the attempt the task starts on: zero, or a replay's next one
	Attempt int32 `json:"attempt,omitempty"`
	// LatestNodeID is where a replayed durable task's log goes on from
	LatestNodeID int64 `json:"latest_node_id,omitempty"`
	// BranchedFrom is the node a durable task was reset from: its log is reopened before it, and
	// the run is the next branch of the task
	BranchedFrom int64 `json:"branched_from,omitempty"`
	// InvocationCount is the last invocation of the run a replay goes on from, which its log row is
	// reopened at: its next assignment starts the one after
	InvocationCount int32 `json:"invocation_count,omitempty"`
	// ExecutionTimeout is how long an assignment may run before it is failed, zero for no limit
	ExecutionTimeout time.Duration `json:"execution_timeout,omitempty"`
	// MaxReassignments is how many times the task may be taken off a worker that died, nil for the
	// server's limit
	MaxReassignments *int32 `json:"max_reassignments,omitempty"`
}

// TaskVersionPausedHeader is a TASK_VERSION_PAUSED's header: the versions a pause or a resume of a
// definition changed, its DAG steps' included. A paused version's queued tasks stay queued, and are
// cancelled once queued for QueueTTL since the later of their creation and At; zero keeps them.
type TaskVersionPausedHeader struct {
	Namespace  string        `json:"namespace"`
	Name       string        `json:"name"`
	VersionIDs []uuid.UUID   `json:"version_ids"`
	Paused     bool          `json:"paused"`
	At         time.Time     `json:"at"`
	QueueTTL   time.Duration `json:"queue_ttl,omitempty"`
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
	// StepErrors are a failed DAG run's failed steps' errors, by readable id: v1 reports one failed
	// result per step
	StepErrors map[string]string `json:"step_errors,omitempty"`
}

// SatisfiedWaiter is the durable log entry a final event satisfied; DeliveredBy is the process that
// told the waiting worker, nil when none could and the scheduler routes it.
type SatisfiedWaiter struct {
	Waiter
	DeliveredBy *uuid.UUID `json:"delivered_by,omitempty"`
	// Order is the entry's satisfied order (DurableEntryHeader.Order)
	Order int64 `json:"order,omitempty"`
}

// TaskAssignedHeader is the scheduler's TASK_ASSIGNED.
type TaskAssignedHeader struct {
	WorkerID        uuid.UUID `json:"worker_id"`
	ProcessID       uuid.UUID `json:"process_id"`
	Attempt         int32     `json:"attempt"`
	At              time.Time `json:"at"`
	InvocationCount int32     `json:"invocation_count,omitempty"`
	// TimeoutAt is when the assignment is failed for running too long, nil for no limit
	TimeoutAt *time.Time `json:"timeout_at,omitempty"`
	// the slots held and the units admitted by this assignment (design 2.3)
	ConcurrencyHeld []HeldSlot      `json:"concurrency_held"`
	RateLimits      []AdmittedUnits `json:"rate_limits"`
}

// TimeoutRefreshedHeader moves the attempt's execution deadline on by Increment.
type TimeoutRefreshedHeader struct {
	Attempt   int32         `json:"attempt"`
	Increment time.Duration `json:"increment"`
	At        time.Time     `json:"at"`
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

// RequeueEvicted: an evicted durable task is restored, its log having moved on.
const RequeueEvicted RequeueReason = "evicted"

// TaskEvictedHeader is TASK_EVICTED's: the invocation its worker gave up.
type TaskEvictedHeader struct {
	Attempt         int32     `json:"attempt"`
	InvocationCount int32     `json:"invocation_count"`
	Reason          string    `json:"reason,omitempty"`
	At              time.Time `json:"at"`
	// Restore: nothing it waits on is left to move its log on, so it is restored at once
	Restore bool `json:"restore,omitempty"`
}

// RequeueRetry: the attempt failed and the task has a retry left.
const RequeueRetry RequeueReason = "retry"

// RequeueWorkerDown: the worker running the task died, and the task had a reassignment left.
const RequeueWorkerDown RequeueReason = "worker_down"

// TaskRequeuedHeader is the scheduler's TASK_REQUEUED.
type TaskRequeuedHeader struct {
	AbandonedAttempt int32         `json:"abandoned_attempt"`
	Reason           RequeueReason `json:"reason"`
	At               time.Time     `json:"at"`
	// a retry's: when the next attempt may be assigned (nil for at once), and the error the
	// abandoned attempt failed with
	RetryAt *time.Time `json:"retry_at,omitempty"`
	Error   *string    `json:"error,omitempty"`
	// Requested: the worker asked for the delay (retry_after_ms), rather than the version's backoff
	Requested bool `json:"requested,omitempty"`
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

// WorkerHeader is the header of every WORKER_* event (event-sourced scheduler design, 2.2); each
// kind fills the fields its row says. The events are on the worker's topic (v2_worker.topic_id),
// not its id: WORKER_REGISTERED and WORKER_UP carry the id, so a reader of the log can name the
// worker as everything outside the log does (assignments, the views).
type WorkerHeader struct {
	Namespace        string           `json:"namespace,omitempty"`
	Name             string           `json:"name,omitempty"`
	WorkerID         *uuid.UUID       `json:"worker_id,omitempty"`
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

// UserEventHeader is a USER_EVENT_RECEIVED's header.
type UserEventHeader struct {
	Namespace string `json:"namespace"`
	Key       string `json:"key"`
	Scope     string `json:"scope,omitempty"`
	// Payload is the event's, when a wait has a condition with an expression on its key: the
	// scheduler reads headers only
	Payload json.RawMessage `json:"payload,omitempty"`
}

// The kinds of durable log entry: a spawned run, a wait for sleeps and user events, a memoized value.
const (
	DurableEntryKindRun  = "RUN"
	DurableEntryKindWait = "WAIT"
	DurableEntryKindMemo = "MEMO"
)

// WaitConditionMatchedHeader is a WAIT_CONDITION_MATCHED, on the waiting task's topic: the user
// event that satisfied the condition of the wait at NodeID in OrGroupID with this action, readable
// key and event key.
type WaitConditionMatchedHeader struct {
	NodeID          int64     `json:"node_id"`
	OrGroupID       uuid.UUID `json:"or_group_id"`
	Action          string    `json:"action"`
	ReadableDataKey string    `json:"readable_data_key"`
	EventKey        string    `json:"event_key"`
	ChunkID         int64     `json:"chunk_id"`
	TopicID         uuid.UUID `json:"topic_id"`
	EventID         int64     `json:"event_id"`
}

// DurableEntryHeader is the header of DURABLE_ENTRY_CREATED and DURABLE_ENTRY_SATISFIED. A wait's
// DURABLE_ENTRY_CREATED carries its conditions, which is how the scheduler learns of them; its
// DURABLE_ENTRY_SATISFIED carries the wait's result as its body.
type DurableEntryHeader struct {
	NodeID int64 `json:"node_id"`
	// Order, on DURABLE_ENTRY_SATISFIED, is the entry's place in the order its task's entries were
	// satisfied: its worker gets them in that order, which a replay repeats
	Order           int64     `json:"order,omitempty"`
	InvocationCount int32     `json:"invocation_count,omitempty"`
	Kind            string    `json:"kind,omitempty"`
	TaskID          uuid.UUID `json:"task_id"`
	Status          string    `json:"status,omitempty"`
	ChunkID         int64     `json:"chunk_id,omitempty"`
	// Step is the readable id of a DAG step's entry; Error a DAG step's error once satisfied
	Step string `json:"step,omitempty"`
	// DAG: the entry is a DAG run's step, on both its events; Skipped: the step was created skipped,
	// completed with no output
	DAG     bool `json:"dag,omitempty"`
	Skipped bool `json:"skipped,omitempty"`
	// Kept: a step a replay from another step carried over from the run before, on its
	// DURABLE_ENTRY_CREATED
	Kept  bool    `json:"kept,omitempty"`
	Error *string `json:"error,omitempty"`
	// Conditions are a wait's, on its DURABLE_ENTRY_CREATED
	Conditions []WaitCondition `json:"conditions,omitempty"`
	// Key is the entry's key (RunEntryKey, WaitEntryKey, MemoEntryKey), on its
	// DURABLE_ENTRY_CREATED; SpawnKey a spawn's identity under its parent (SpawnKey), when it named a key or an index
	Key      string `json:"key,omitempty"`
	SpawnKey string `json:"spawn_key,omitempty"`
}

// WaitCondition is one condition of a durable task's wait. Conditions that share an or-group are
// alternatives; the wait is satisfied once each of its or-groups has a satisfied condition.
type WaitCondition struct {
	Kind            sqlcv2.V2WaitKind `json:"kind"`
	ReadableDataKey string            `json:"readable_data_key"`
	// Action is what the condition does once satisfied (CREATE for a durable wait)
	Action     string    `json:"action,omitempty"`
	OrGroupID  uuid.UUID `json:"or_group_id"`
	Expression string    `json:"expression,omitempty"`
	// SleepFor is the duration as the worker wrote it, SleepUntil the instant it ends, fixed when
	// the wait was registered so that a replay sees the same deadline
	SleepFor   string     `json:"sleep_for,omitempty"`
	SleepUntil *time.Time `json:"sleep_until,omitempty"`
	EventKey   string     `json:"event_key,omitempty"`
	// EventScope: only an event pushed with this scope satisfies the condition
	EventScope string `json:"event_scope,omitempty"`
	// Since asks for a lookback: an event on the key pushed since then satisfies the condition
	Since *time.Time `json:"since,omitempty"`
	// Matched is the past event the lookback found when the wait was registered
	Matched *WaitEvent `json:"matched,omitempty"`
}
