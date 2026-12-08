// Package contract is the wire contract between the v2 namespace scheduler and the writers around
// it, carried on v2_outbox_message.
//
// The scheduler consumes Envelopes on its namespace topic and emits Decisions on decision topics.
// It never reads or writes the log or the views: writers apply its decisions to the log and answer
// on the namespace topic in the same transaction.
package contract

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// -----------------------------------------------------------------------------------------------
// Rows
// -----------------------------------------------------------------------------------------------

// Row is one v2_outbox_message row. Payload is an Envelope on a scheduler topic, a Decision on a
// dispatch or decide topic, a HydrateRequest on the hydrate topic.
type Row struct {
	ID         int64     `json:"id"`
	Topic      string    `json:"topic"`
	InsertedAt time.Time `json:"inserted_at"`
	Payload    []byte    `json:"payload"`
}

// WakeUp is what a writer publishes on the engine pub/sub once the row's transaction committed.
// It carries the row so a live consumer never reads the table on the hot path.
type WakeUp struct {
	Topic   string          `json:"topic"`
	ID      int64           `json:"id"`
	Payload json.RawMessage `json:"payload"`
}

// SchedulerTopic is consumed by the namespace's scheduler and written by every writer.
func SchedulerTopic(tenantID uuid.UUID, namespace string) string {
	return fmt.Sprintf("v2_sched.%s.%s", tenantID, namespace)
}

// DispatchTopic carries decisions that end in a send to a stream this process holds (assign,
// resolve_wait for a durable node), so the process that writes the event is the one that sends.
func DispatchTopic(processID uuid.UUID) string {
	return fmt.Sprintf("v2_dispatch.%s", processID)
}

// DecideTopic carries every other decision. Consumed by the writer layer under an exclusive lease,
// because these decisions often exist precisely because some dispatcher is gone.
func DecideTopic(partitionID int16) string {
	return fmt.Sprintf("v2_decide.%d", partitionID)
}

// HydrateTopic is where a scheduler asks for a snapshot of a namespace.
const HydrateTopic = "v2_hydrate"

// -----------------------------------------------------------------------------------------------
// Scheduler topic: Envelope
// -----------------------------------------------------------------------------------------------

type EntityKind string

const (
	EntityTask                EntityKind = "task"
	EntityWorker              EntityKind = "worker"
	EntityProcess             EntityKind = "process"
	EntityConfig              EntityKind = "config"
	EntityConcurrencyStrategy EntityKind = "concurrency_strategy"
	EntityRateLimit           EntityKind = "rate_limit"
	EntityCron                EntityKind = "cron"
	EntitySchedule            EntityKind = "schedule"
	EntityUserEvent           EntityKind = "user_event"
	EntityNamespace           EntityKind = "namespace"
)

type EntityRef struct {
	Kind EntityKind `json:"k"`
	ID   string     `json:"id"`
}

type MessageKind string

const (
	// facts about tasks; Entity task, Version the event id the fact was written with
	MsgTaskCreated        MessageKind = "task_created"
	MsgTaskAssigned       MessageKind = "task_assigned"
	MsgTaskStarted        MessageKind = "task_started"
	MsgTaskAttemptFailed  MessageKind = "task_attempt_failed"
	MsgTaskRequeued       MessageKind = "task_requeued"
	MsgTaskRetryScheduled MessageKind = "task_retry_scheduled"
	MsgTaskQueued         MessageKind = "task_queued"
	MsgTaskHeld           MessageKind = "task_held"
	MsgTaskReleased       MessageKind = "task_released"
	MsgTaskRateLimited    MessageKind = "task_rate_limited"
	MsgTaskFinalized      MessageKind = "task_finalized"
	MsgWaitRegistered     MessageKind = "wait_registered"
	MsgWaitResolved       MessageKind = "wait_resolved"
	MsgDecisionRejected   MessageKind = "decision_rejected"

	MsgUserEvent MessageKind = "user_event"

	MsgWorkerUp    MessageKind = "worker_up"
	MsgWorkerDown  MessageKind = "worker_down"
	MsgProcessGone MessageKind = "process_gone"

	MsgConfigUpsert              MessageKind = "config_upsert"
	MsgConcurrencyStrategyUpsert MessageKind = "concurrency_strategy_upsert"
	MsgRateLimitUpsert           MessageKind = "rate_limit_upsert"
	MsgCronUpsert                MessageKind = "cron_upsert"
	MsgScheduleUpsert            MessageKind = "schedule_upsert"

	MsgSnapshotBegin MessageKind = "snapshot_begin"
	MsgSnapshotItems MessageKind = "snapshot_items"
	MsgSnapshotEnd   MessageKind = "snapshot_end"
)

// Envelope is the payload of every scheduler-topic row.
//
// The core applies a message only if Version is greater than the last it applied for Entity, so
// duplicates and any cross-publisher delivery order converge on the same state. The row id is
// never an ordering key: identity values are taken before commit.
type Envelope struct {
	V       uint16      `json:"v"`
	Kind    MessageKind `json:"kind"`
	Entity  EntityRef   `json:"entity"`
	Version int64       `json:"version"`

	// set when the message answers a decision
	Decision *DecisionID `json:"decision,omitempty"`

	Trace map[string]string `json:"trace,omitempty"`

	Body json.RawMessage `json:"body"`
}

// EventRef locates a log event without a view lookup.
type EventRef struct {
	ChunkID int64 `json:"chunk_id"`
	EventID int64 `json:"event_id"`
}

// DurableNodeRef is the entry of a durable task's log that something resolves.
type DurableNodeRef struct {
	TaskID uuid.UUID `json:"task_id"`
	NodeID int64     `json:"node_id"`
}

type TaskStatus string

const (
	StatusQueued        TaskStatus = "QUEUED"
	StatusHeld          TaskStatus = "HELD"
	StatusRateLimited   TaskStatus = "RATE_LIMITED"
	StatusBackingOff    TaskStatus = "BACKING_OFF"
	StatusWaiting       TaskStatus = "WAITING"
	StatusPaused        TaskStatus = "PAUSED"
	StatusAssigned      TaskStatus = "ASSIGNED"
	StatusRunning       TaskStatus = "RUNNING"
	StatusAttemptFailed TaskStatus = "ATTEMPT_FAILED" // not in v2.sql yet: a failed attempt awaiting retry-or-fail
)

type FinalStatus string

const (
	FinalCompleted FinalStatus = "COMPLETED"
	FinalFailed    FinalStatus = "FAILED"
	FinalCancelled FinalStatus = "CANCELLED"
	FinalSkipped   FinalStatus = "SKIPPED"
)

// --- task facts ---

type TaskCreated struct {
	ConfigID       uuid.UUID  `json:"config_id"`
	ConfigRevision int64      `json:"config_revision"`
	RootTaskID     uuid.UUID  `json:"root_task_id"`
	ParentTaskID   *uuid.UUID `json:"parent_task_id,omitempty"`
	// QUEUED, or WAITING when the task is created with wait conditions (they follow as
	// wait_registered in the same transaction)
	Status   TaskStatus `json:"status"`
	Attempt  int32      `json:"attempt"`
	ActionID string     `json:"action_id"`
	Queue    string     `json:"queue"`
	SlotType string     `json:"slot_type"`
	Priority int32      `json:"priority"`

	Sticky              string             `json:"sticky"`
	DesiredWorkerID     *uuid.UUID         `json:"desired_worker_id,omitempty"`
	DesiredWorkerLabels []LabelRequirement `json:"desired_worker_labels,omitempty"`

	// parallel to the config's concurrency and rate_limits arrays; evaluated once at creation
	ConcurrencyKeys    []string `json:"concurrency_keys,omitempty"`
	ConcurrencyMaxRuns []*int32 `json:"concurrency_max_runs,omitempty"`
	RateLimitKeys      []string `json:"rate_limit_keys,omitempty"`
	RateLimitUnits     []int32  `json:"rate_limit_units,omitempty"`
	BatchKey           *string  `json:"batch_key,omitempty"`

	ScheduleTimeoutAt time.Time `json:"schedule_timeout_at"`
	Created           EventRef  `json:"created"`
}

type LabelRequirement struct {
	Key        string  `json:"key"`
	StrValue   *string `json:"str_value,omitempty"`
	IntValue   *int32  `json:"int_value,omitempty"`
	Required   bool    `json:"required"`
	Comparator string  `json:"comparator"`
	Weight     int32   `json:"weight"`
}

type TaskAssigned struct {
	WorkerID      uuid.UUID `json:"worker_id"`
	WorkerSession uuid.UUID `json:"worker_session"`
	Attempt       int32     `json:"attempt"`
}

type TaskStarted struct {
	Attempt int32 `json:"attempt"`
}

// TaskAttemptFailed is a worker's failure report. Whether it is retried is the scheduler's
// decision (schedule_retry or fail), so the writer only records it.
type TaskAttemptFailed struct {
	Attempt   int32    `json:"attempt"`
	Retryable bool     `json:"retryable"`
	Failure   EventRef `json:"failure"`
}

type TaskRequeued struct {
	Attempt int32 `json:"attempt"` // the new attempt
}

type TaskRetryScheduled struct {
	Attempt    int32     `json:"attempt"` // the new attempt
	RetryAfter time.Time `json:"retry_after"`
}

// TaskQueued: a WAITING or PAUSED task became schedulable.
type TaskQueued struct {
	Attempt int32 `json:"attempt"`
}

type TaskHeld struct {
	StrategyIndex int32 `json:"strategy_index"`
}

type TaskReleased struct {
	StrategyIndex int32 `json:"strategy_index"`
}

type TaskRateLimited struct {
	Key   string    `json:"key"`
	Until time.Time `json:"until"`
}

// TaskFinalized is terminal; the core keeps a tombstone so a late task_created is dropped.
type TaskFinalized struct {
	Status  FinalStatus `json:"status"`
	Attempt int32       `json:"attempt"`
	Final   EventRef    `json:"final"` // holds or references the output; resolves TASK_COMPLETION waits
}

// --- waits ---

type WaitKind string

const (
	WaitUserEvent      WaitKind = "USER_EVENT"
	WaitSleep          WaitKind = "SLEEP"
	WaitTaskCompletion WaitKind = "TASK_COMPLETION"
)

type WaitAction string

const (
	WaitActionQueue  WaitAction = "QUEUE"
	WaitActionCancel WaitAction = "CANCEL"
	WaitActionSkip   WaitAction = "SKIP"
)

type WaitCondition struct {
	ID              int64      `json:"id"` // v2_wait_condition.id
	Kind            WaitKind   `json:"kind"`
	OrGroupID       uuid.UUID  `json:"or_group_id"`
	Action          WaitAction `json:"action"`
	ReadableDataKey string     `json:"readable_data_key"`
	Expression      *string    `json:"expression,omitempty"`
	EventKey        *string    `json:"event_key,omitempty"`
	Scope           *string    `json:"scope,omitempty"` // not in v2.sql yet
	WaitForTaskID   *uuid.UUID `json:"wait_for_task_id,omitempty"`
	SleepUntil      *time.Time `json:"sleep_until,omitempty"`
}

// WaitRegistered: Entity is the waiting task.
type WaitRegistered struct {
	DurableNodeID *int64          `json:"durable_node_id,omitempty"`
	Conditions    []WaitCondition `json:"conditions"`
}

// WaitResolved answers resolve_wait. The task's resulting status change, if any, is part of it.
type WaitResolved struct {
	DurableNodeID *int64       `json:"durable_node_id,omitempty"`
	ConditionIDs  []int64      `json:"condition_ids"`
	Action        WaitAction   `json:"action"`
	Status        *TaskStatus  `json:"status,omitempty"`
	FinalStatus   *FinalStatus `json:"final_status,omitempty"`
	Satisfied     EventRef     `json:"satisfied"`
}

// DecisionRejected: the writer's guard refused a decision. Current is the task as the log has
// it, nil when it is no longer active; Version is its last_event_id.
type DecisionRejected struct {
	Code    string     `json:"code"` // V2T01 not active, V2T02 status, V2T03 attempt
	Current *TaskState `json:"current,omitempty"`
}

type TaskState struct {
	Status   TaskStatus `json:"status"`
	Attempt  int32      `json:"attempt"`
	WorkerID *uuid.UUID `json:"worker_id,omitempty"`
}

// --- user events ---

// UserEvent: Entity is the event's UUIDv7, Version its USER_EVENT_RECEIVED event id. The body is
// inline because CEL is evaluated in the core.
type UserEvent struct {
	Key                string          `json:"key"`
	Scope              *string         `json:"scope,omitempty"`
	Payload            json.RawMessage `json:"payload"`
	AdditionalMetadata json.RawMessage `json:"additional_metadata,omitempty"`
	Received           EventRef        `json:"received"`
}

// --- workers and processes ---

// WorkerUp: Version orders sessions. Sessions are UUIDv7, compared as bytes, so a late
// worker_down from an older session of the same process cannot remove a newer one.
type WorkerUp struct {
	Session          uuid.UUID        `json:"session"`
	ProcessID        uuid.UUID        `json:"process_id"`
	DurableProcessID *uuid.UUID       `json:"durable_process_id,omitempty"`
	Actions          []string         `json:"actions"`
	Slots            map[string]int32 `json:"slots"`
	Labels           []WorkerLabel    `json:"labels,omitempty"`
	Paused           bool             `json:"paused"`
}

type WorkerLabel struct {
	Key      string  `json:"key"`
	StrValue *string `json:"str_value,omitempty"`
	IntValue *int32  `json:"int_value,omitempty"`
}

type WorkerDown struct {
	Session uuid.UUID `json:"session"`
}

// ProcessGone is published by the process sweeper to every namespace with a worker on the
// process: liveness is decided once, there, not by the core.
type ProcessGone struct {
	ProcessID uuid.UUID `json:"process_id"`
}

// --- configuration; Version is the row's revision ---

type ConfigUpsert struct {
	ConfigID           uuid.UUID         `json:"config_id"`
	Revision           int64             `json:"revision"`
	Deleted            bool              `json:"deleted"`
	Retries            int32             `json:"retries"`
	RetryBackoffFactor *float64          `json:"retry_backoff_factor,omitempty"`
	RetryMaxBackoff    *time.Duration    `json:"retry_max_backoff,omitempty"`
	ScheduleTimeout    time.Duration     `json:"schedule_timeout"`
	ExecutionTimeout   time.Duration     `json:"execution_timeout"`
	Concurrency        []ConcurrencySpec `json:"concurrency,omitempty"`
	RateLimits         []RateLimitSpec   `json:"rate_limits,omitempty"`
	SlotRequests       map[string]int32  `json:"slot_requests,omitempty"`
	Paused             bool              `json:"paused"`
	PausedBehavior     *string           `json:"paused_behavior,omitempty"`
}

type ConcurrencySpec struct {
	Strategy string  `json:"strategy"`
	MaxRuns  int32   `json:"max_runs"`
	Shared   *string `json:"shared,omitempty"` // v2_concurrency_strategy.name
}

type RateLimitSpec struct {
	Key      string `json:"key"`
	Units    int32  `json:"units"`
	Limit    int32  `json:"limit"`
	Duration string `json:"duration"`
}

// The three below need a revision column in v2.sql to be versioned.

type ConcurrencyStrategyUpsert struct {
	Name     string `json:"name"`
	Revision int64  `json:"revision"`
	Strategy string `json:"strategy"`
	MaxRuns  int32  `json:"max_runs"`
	Deleted  bool   `json:"deleted"`
}

type RateLimitUpsert struct {
	Key        string        `json:"key"`
	Revision   int64         `json:"revision"`
	Limit      int32         `json:"limit"`
	WindowSize time.Duration `json:"window_size"`
	Deleted    bool          `json:"deleted"`
}

type CronUpsert struct {
	CronID     uuid.UUID `json:"cron_id"`
	Revision   int64     `json:"revision"`
	TaskName   string    `json:"task_name"`
	Cron       string    `json:"cron"`
	Enabled    bool      `json:"enabled"`
	NextFireAt time.Time `json:"next_fire_at"`
	Deleted    bool      `json:"deleted"`
}

// ScheduleUpsert: one-off schedules are immutable, so Version is 1 for the upsert, 2 for deletion.
type ScheduleUpsert struct {
	ScheduleID uuid.UUID `json:"schedule_id"`
	TaskName   string    `json:"task_name"`
	TriggerAt  time.Time `json:"trigger_at"`
	Deleted    bool      `json:"deleted"`
}

// --- snapshot; Entity namespace, Version the epoch ---

type HydrateRequest struct {
	TenantID     uuid.UUID `json:"tenant_id"`
	Namespace    string    `json:"namespace"`
	Epoch        int64     `json:"epoch"`
	Owner        uuid.UUID `json:"owner"`
	AfterRestart bool      `json:"after_restart"`
}

type SnapshotBegin struct {
	Epoch int64     `json:"epoch"`
	Owner uuid.UUID `json:"owner"`
	// an assignment committed asynchronously before a server restart may be lost after its worker
	// received it, so the first assignment of each queued task skips an attempt
	AfterRestart bool `json:"after_restart"`
}

// SnapshotItems is one page of a snapshot. Each item is the Envelope the entity would have produced
// with its version as of the snapshot, so the core applies them with the ordinary rules.
type SnapshotItems struct {
	Epoch int64      `json:"epoch"`
	Items []Envelope `json:"items"`
}

type SnapshotEnd struct {
	Epoch int64 `json:"epoch"`
	Pages int32 `json:"pages"`
}

// -----------------------------------------------------------------------------------------------
// Decision topics: Decision
// -----------------------------------------------------------------------------------------------

type DecisionKind string

const (
	// expect: QUEUED | HELD | RATE_LIMITED | BACKING_OFF. Event: TASK_ASSIGNED. Answer: task_assigned.
	DecAssign DecisionKind = "assign"
	// expect: ASSIGNED. Event: TASK_REQUEUED. Answer: task_requeued.
	DecRequeue DecisionKind = "requeue"
	// expect: ATTEMPT_FAILED. Event: TASK_RETRY_SCHEDULED. Answer: task_retry_scheduled.
	DecScheduleRetry DecisionKind = "schedule_retry"
	// expect: ATTEMPT_FAILED. Event: TASK_FAILED, finalize. Answer: task_finalized.
	DecFail DecisionKind = "fail"
	// expect: ASSIGNED | RUNNING. Event: TASK_TIMED_OUT, then retry or finalize. Answer:
	// task_retry_scheduled or task_finalized.
	DecTimeOut DecisionKind = "time_out"
	// expect: QUEUED | HELD | RATE_LIMITED | BACKING_OFF | WAITING. Event: TASK_SCHEDULE_TIMED_OUT,
	// finalize. Answer: task_finalized.
	DecScheduleTimeOut DecisionKind = "schedule_time_out"
	// expect: QUEUED. Event: TASK_CONCURRENCY_HELD. Answer: task_held.
	DecHold DecisionKind = "hold"
	// expect: HELD. Event: TASK_CONCURRENCY_RELEASED. Answer: task_released.
	DecRelease DecisionKind = "release"
	// expect: QUEUED. Event: TASK_RATE_LIMITED. Answer: task_rate_limited.
	DecRateLimit DecisionKind = "rate_limit"
	// expect: any active. Event: TASK_CANCELLED, finalize. Answer: task_finalized.
	DecCancel DecisionKind = "cancel"
	// expect: WAITING, or the durable log at the node. Events: WAIT_SATISFIED or SLEEP_ELAPSED, plus
	// TASK_QUEUED / CANCELLED / SKIPPED by action, or DURABLE_ENTRY_SATISFIED. Answer: wait_resolved.
	DecResolveWait DecisionKind = "resolve_wait"
	// expect: PAUSED. Event: TASK_QUEUED. Answer: task_queued.
	DecResume DecisionKind = "resume"
	// expect: the cron's revision and next_fire_at. Event: TASK_CREATED; the writer mints the task
	// id. Answer: task_created (Entity the new task) and cron_upsert (advanced next_fire_at).
	DecFireCron DecisionKind = "fire_cron"
	// expect: the schedule row present. Event: TASK_CREATED, row deleted. Answer: task_created and
	// schedule_upsert (deleted).
	DecFireSchedule DecisionKind = "fire_schedule"
)

// DecisionID is deterministic given the recorded input: Owner is fixed by snapshot_begin, Seq and
// Index follow the batch sequence.
type DecisionID struct {
	Owner uuid.UUID `json:"owner"`
	Seq   int64     `json:"seq"`
	Index int32     `json:"i"`
}

// Decision is the payload of every dispatch-topic and decide-topic row the scheduler writes.
//
// ExpectAttempt is the attempt the scheduler reasoned about; the allowed statuses are fixed per
// kind (see the constants). The writer locks the task, applies the decision only if both hold, and
// in the same batch answers on the scheduler topic with the resulting fact or decision_rejected.
// Status plus attempt rather than last_event_id, because unrelated events on the task's topic
// (log lines, durable entries) move last_event_id without invalidating the decision.
type Decision struct {
	V             uint16       `json:"v"`
	Kind          DecisionKind `json:"kind"`
	ID            DecisionID   `json:"id"`
	TenantID      uuid.UUID    `json:"tenant_id"`
	Namespace     string       `json:"namespace"`
	TaskID        uuid.UUID    `json:"task_id,omitempty"` // zero for fire_cron / fire_schedule
	ExpectAttempt int32        `json:"expect_attempt"`

	Trace map[string]string `json:"trace,omitempty"`

	Body json.RawMessage `json:"body"`
}

type Assign struct {
	WorkerID      uuid.UUID `json:"worker_id"`
	WorkerSession uuid.UUID `json:"worker_session"`
	SlotType      string    `json:"slot_type"`
	Units         int32     `json:"units"`
	// one after a server restart, see SnapshotBegin.AfterRestart
	AttemptBump int32 `json:"attempt_bump,omitempty"`
}

type RequeueReason string

const (
	RequeueAckTimeout  RequeueReason = "ack_timeout"
	RequeueWorkerGone  RequeueReason = "worker_gone"
	RequeueProcessGone RequeueReason = "process_gone"
)

type Requeue struct {
	Reason RequeueReason `json:"reason"`
}

type ScheduleRetry struct {
	RetryAfter time.Time `json:"retry_after"`
}

type Fail struct {
	Reason string `json:"reason"` // "retries_exhausted", "not_retryable"
}

type TimeOut struct {
	RetryAfter *time.Time `json:"retry_after,omitempty"` // nil finalizes
}

type ScheduleTimeOut struct{}

type Hold struct {
	StrategyIndex int32  `json:"strategy_index"`
	Key           string `json:"key"`
}

type Release struct {
	StrategyIndex int32 `json:"strategy_index"`
}

type RateLimit struct {
	Key   string    `json:"key"`
	Until time.Time `json:"until"`
}

type Cancel struct {
	Reason string `json:"reason"` // "concurrency_cancel_in_progress", "parent_cancelled", ...
}

type ResolveWait struct {
	DurableNodeID *int64     `json:"durable_node_id,omitempty"`
	ConditionIDs  []int64    `json:"condition_ids"` // every row of the wait, satisfied or not: all are deleted
	Action        WaitAction `json:"action"`
	// readable_data_key -> the data each satisfied condition contributes; becomes the
	// WAIT_SATISFIED / DURABLE_ENTRY_SATISFIED payload
	Data map[string]json.RawMessage `json:"data"`
	// what satisfied it: a user event, a finalized task, or nil for a sleep
	SatisfiedBy *EventRef `json:"satisfied_by,omitempty"`
}

type Resume struct{}

type FireCron struct {
	CronID         uuid.UUID `json:"cron_id"`
	ExpectRevision int64     `json:"expect_revision"`
	FireAt         time.Time `json:"fire_at"`
	NextFireAt     time.Time `json:"next_fire_at"`
}

type FireSchedule struct {
	ScheduleID uuid.UUID `json:"schedule_id"`
}
