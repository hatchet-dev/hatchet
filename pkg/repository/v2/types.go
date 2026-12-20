package v2

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/internal/cel"
	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// The package's types and constants, grouped by the file their behaviour is in. The headers of
// the log's events are in headers.go.

// Cancel (cancel.go).

// CancelReasonUser is the reason on the TASK_CANCELLED of a task cancelled through the API.
const CancelReasonUser = "user"

// Config (config.go).

// DefaultNamespace is the namespace of every task until SDKs send one.
const DefaultNamespace = "default"

const (
	SlotTypeDefault = "default"
	SlotTypeDurable = "durable"
)

// TaskConfig is the part of a v2_task_version row the hot path uses.
type TaskConfig struct {
	ID      uuid.UUID
	Name    string
	Version string
	// ActionID is the worker action the task runs as; a DAG's is its orchestrator's, which the
	// namespace's DAG operator holds (repository.DAGOrchestratorActionId)
	ActionID string
	// Durable: the task keeps a durable log; DAGs are durable. Which slot it takes is Slots.
	Durable         bool
	Priority        int32
	ScheduleTimeout time.Duration
	// ExecutionTimeout is how long an assignment may run
	ExecutionTimeout time.Duration
	Sticky           sqlcv2.V2StickyStrategy
	// Retries is how many times a failed attempt is retried; a retry waits RetryBackoffFactor^n
	// seconds, at most RetryMaxBackoff, when there is a factor, else runs at once
	Retries            int32
	RetryBackoffFactor *float64
	RetryMaxBackoff    *time.Duration
	// MaxReassignments is how many times the task may be taken off a worker that died, nil for
	// the server's limit
	MaxReassignments *int32
	// Idempotency is nil for a version without a key expression.
	Idempotency *IdempotencyOpts
	// Concurrency is in position order, shared strategies resolved
	Concurrency []ConcurrencyConfig
	RateLimits  []RateLimitOpts
	// DesiredLabels are the labels the task wants of its worker, unless its trigger names others
	DesiredLabels []DesiredLabel
	// Conditions are a step's wait_for, skip_if and cancel_if conditions, in position order
	Conditions []WaitConditionOpts

	// DAG only (a version with a v2_dag_version row): the steps in registration order, the
	// on-failure step apart. Each is the step's definition (its own v2_task_version row) with
	// StepReadableID and Parents set from the DAG's v2_dag_step row.
	Steps     []*TaskConfig
	OnFailure *TaskConfig
	// steps only: the step's name within its DAG, and the readable ids of the steps it waits for
	StepReadableID string
	Parents        []string
	// Slots is what the task needs free on its worker to run: units by slot type, the version's
	// v2_task_version_slot_request rows. Never empty for a registered version (DefaultSlots fills
	// it when a client sends none).
	Slots map[string]int32
}

// ConcurrencyConfig is one concurrency strategy of a version as a task is created under it.
type ConcurrencyConfig struct {
	// StrategyID names the strategy whose groups the task's key falls in: ConcurrencyStrategyID
	StrategyID        string
	Strategy          sqlcv2.V2ConcurrencyLimitStrategy
	Expression        string
	MaxRuns           int32
	MaxRunsExpression *string
}

// ConcurrencyOpts is one v2_task_version_concurrency row. SharedStrategyName names a
// v2_concurrency_strategy of the namespace instead of the limit fields.
type ConcurrencyOpts struct {
	Strategy           *sqlcv2.V2ConcurrencyLimitStrategy
	Expression         string
	MaxRuns            *int32
	MaxRunsExpression  *string
	SharedStrategyName *string
}

// SharedConcurrencyStrategyOpts is a v2_concurrency_strategy row, written by the registration that
// declares it.
type SharedConcurrencyStrategyOpts struct {
	Name              string
	Strategy          sqlcv2.V2ConcurrencyLimitStrategy
	Expression        string
	MaxRuns           int32
	MaxRunsExpression *string
}

// RateLimitOpts is one v2_task_version_rate_limit row; the *Expression fields are CEL over the input.
type RateLimitOpts struct {
	Key                string
	KeyExpression      *string
	Units              int32
	UnitsExpression    *string
	LimitValue         *int32
	LimitExpression    *string
	Duration           *string
	DurationExpression *string
}

// DesiredWorkerLabelOpts is one v2_task_version_desired_worker_label row; exactly one of StrValue and
// IntValue is set.
type DesiredWorkerLabelOpts struct {
	Key        string
	StrValue   *string
	IntValue   *int32
	Required   bool
	Comparator sqlcv2.V2WorkerLabelComparator
	Weight     int32
}

// BatchOpts are the batch_* columns of a row; nil means the task is not batched.
type BatchOpts struct {
	MaxSize         int32
	MaxInterval     *time.Duration
	GroupKey        *string
	GroupMaxRuns    *int32
	BroadcastOutput bool
}

// WaitConditionOpts is one v2_task_version_wait_condition row.
type WaitConditionOpts struct {
	Kind             sqlcv2.V2TaskVersionWaitKind
	ReadableDataKey  string
	Action           sqlcv2.V2WaitAction
	OrGroupID        uuid.UUID
	Expression       *string
	SleepDuration    *time.Duration
	EventKey         *string
	ParentReadableID *string
}

// IdempotencyOpts are the idempotency_* columns of a root row.
type IdempotencyOpts struct {
	KeyExpression string
	KeyTTL        *time.Duration
	Method        sqlcv2.V2IdempotencyMethod
}

// TaskConfigOpts are the execution columns of one row and its policy child rows: a single task's, a
// DAG step's, or the defaults a DAG carries. Concurrency and WaitConditions are in position order.
type TaskConfigOpts struct {
	ActionID            string // empty for a DAG, whose action is its orchestrator's
	IsDurable           bool
	ScheduleTimeout     time.Duration
	ExecutionTimeout    time.Duration
	Retries             int32
	MaxReassignments    *int32
	RetryBackoffFactor  *float64
	RetryMaxBackoff     *time.Duration
	Batch               *BatchOpts
	Concurrency         []ConcurrencyOpts
	RateLimits          []RateLimitOpts
	DesiredWorkerLabels []DesiredWorkerLabelOpts
	SlotRequests        map[string]int32 // slot_type -> units
	WaitConditions      []WaitConditionOpts
}

// StepOpts is one step of a DAG; Parents are the readable ids of the steps it waits for. The step
// is registered as a definition of its own, named "<dag>/<readable id>" under the DAG's version.
type StepOpts struct {
	ReadableID string
	Parents    []string
	TaskConfigOpts
}

type PutTaskConfigOpts struct {
	Name string
	// Version, normalized by NormalizeVersion, names the row to write; nil overwrites the latest.
	Version         *string
	Checksum        string
	DefaultPriority int32
	Sticky          sqlcv2.V2StickyStrategy
	EventTriggers   []string
	InputSchema     []byte
	Idempotency     *IdempotencyOpts
	// SharedStrategies are the shared concurrency strategies the registration declares.
	SharedStrategies []SharedConcurrencyStrategyOpts
	TaskConfigOpts
	// Steps and OnFailure make the definition a DAG: they are registered as definitions of their
	// own and the DAG's shape is written for the operator; empty for a single task.
	Steps     []StepOpts
	OnFailure *StepOpts
}

type ConfigRepository interface {
	// PutTaskConfig registers a version of a definition: the row of the named version, or of the
	// latest one when no version is named, is overwritten in place; a version that does not exist
	// yet is inserted and becomes the latest. A DAG's steps are written the same way as
	// definitions named "<dag>/<readable id>", the ones gone from the DAG are tombstoned, and the
	// DAG's shape rows are replaced; the policy rows of every row written are replaced. Nothing is
	// written when the checksum is the row's current one.
	PutTaskConfig(ctx context.Context, tenantID uuid.UUID, namespace string, opts PutTaskConfigOpts) (*TaskConfig, error)
	GetLatest(ctx context.Context, tenantID uuid.UUID, namespace, name string) (*TaskConfig, error)
	Get(ctx context.Context, id uuid.UUID) (*TaskConfig, error)
	// GetRow is a version's row as it is now, uncached; nil when no version has the id.
	GetRow(ctx context.Context, id uuid.UUID) (*sqlcv2.V2TaskVersion, error)
	SetDynamicDAG(ctx context.Context, versionID uuid.UUID, request []byte) error
	DynamicDAG(ctx context.Context, versionID uuid.UUID) ([]byte, error)
	NameTakenByOther(ctx context.Context, tenantID uuid.UUID, namespace, name string) (bool, error)
	ListForEventKey(ctx context.Context, tenantID uuid.UUID, namespace, eventKey string) ([]*TaskConfig, error)
	// DescribeVersions is what the OLAP writer projects of the given versions, by id; a version
	// that does not exist has no entry.
	DescribeVersions(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]*TaskVersionInfo, error)
	// ListLatest is the API's workflow list: the tenant's root definitions as their latest version,
	// newest first, name as a substring search, with the total before the page.
	ListLatest(ctx context.Context, tenantID uuid.UUID, name string, limit, offset int64) ([]*sqlcv2.V2TaskVersion, int64, error)
	// GetVersion is the version row by id alone (the populator learns the tenant from it), nil
	// when there is none.
	GetVersion(ctx context.Context, id uuid.UUID) (*sqlcv2.V2TaskVersion, error)
}

// TaskVersionInfo is the part of a v2_task_version row the OLAP projection needs.
type TaskVersionInfo struct {
	ID   uuid.UUID
	Name string
	// IsDAG: the version has a v2_dag_version row. IsStep: the version is a step definition of a
	// DAG (a v2_dag_step row names it); a run's own step flag is its TASK_CREATED header's
	// (TaskCreatedHeader.isStep), this is the fallback when the header is gone
	IsDAG            bool
	IsStep           bool
	IsDurable        bool
	ActionID         string
	ScheduleTimeout  time.Duration
	ExecutionTimeout time.Duration
	// Steps is how many step versions a DAG has
	Steps int32
	// readAt is when the OLAP writer's cache read the row (olapRepository.describeVersions)
	readAt time.Time
}

// configCacheTTL bounds how stale a cached task version can be on the hot path. A registration
// on this process invalidates the cache at once; one on another process is seen within the TTL,
// as in the prototype (whose note was that a registration message should refresh it instead).
const configCacheTTL = 5 * time.Second

type cachedConfigs struct {
	at      time.Time
	configs []*TaskConfig
}

type configRepository struct {
	*sharedRepository

	// the hot path's reads: the latest version by name (SpawnDurable) and the versions an event
	// key triggers (push), keyed by tenant, namespace and name or key
	mu      sync.RWMutex
	byName  map[string]cachedConfigs
	byEvent map[string]cachedConfigs
	// byID is what a DAG's orchestration reads on every step that ends
	byID map[string]cachedConfigs
}

const defaultVersion = "v0"

// batchColumns are the batch_* columns of a row as the queries take them.
type batchColumns struct {
	MaxSize         pgtype.Int4
	MaxInterval     pgtype.Interval
	GroupKey        pgtype.Text
	GroupMaxRuns    pgtype.Int4
	BroadcastOutput bool
}

// idempotencyColumns are the idempotency_* columns of a root row as the queries take them.
type idempotencyColumns struct {
	KeyExpression pgtype.Text
	KeyTTL        pgtype.Interval
	Method        sqlcv2.NullV2IdempotencyMethod
}

// batchResults is what every :batchexec query returns.
type batchResults interface {
	Exec(func(int, error))
	Close() error
}

// versionColumns are the columns of one v2_task_version row a registration writes: a single
// task's, a DAG's, or a DAG step's (whose triggers, idempotency and schema are empty).
type versionColumns struct {
	Name            string
	Checksum        string
	DefaultPriority int32
	Sticky          sqlcv2.V2StickyStrategy
	EventTriggers   []string
	InputSchema     []byte
	Idempotency     *IdempotencyOpts
	TaskConfigOpts
}

// Dag (dag.go).

// DAGStep is a step the DAG operator triggers, created as the entry NodeID of its run's log: to
// run, or final already when Skipped or Cancelled.
type DAGStep struct {
	ID         uuid.UUID
	ActionID   string
	ChildIndex int32
	NodeID     int64
	Skipped    bool
	Cancelled  bool
}

// dagRun is what spawning steps reads of a DAG run: its TASK_CREATED, its input, and the results of
// its steps, by readable id.
type dagRun struct {
	created TaskCreatedHeader
	input   []byte
	steps   map[string]*DurableLogEntry
	// earlier are the tasks each step last ran as before the run was last replayed, by readable id
	earlier map[string]uuid.UUID
}

// earlierStep is a step's finalized task from before the run was last replayed, and where its
// replay goes on from.
type earlierStep struct {
	id uuid.UUID
	*replayOf
}

// Dispatch push (dispatch_push.go).

// packedPayloadBytes bounds one payload of a packed message (dispatch pushes, wake-ups). pg_notify
// takes 8000 bytes and the payload travels base64 inside two JSON envelopes; a larger one falls
// back to a table the subscriber polls.
const packedPayloadBytes = 4000

// dispatchQueue publishes the scheduler's pushes off the pass: a pass waiting on each notify's
// commit, which Postgres serializes database-wide, caps how fast a namespace can assign. One
// drain at a time keeps each process's messages in the order they were pushed, and what queues
// while a drain publishes goes out packed in the next.
type dispatchQueue struct {
	mu      sync.Mutex
	pending []queuedDispatch
	running bool
}

type queuedDispatch struct {
	processID, tenantID uuid.UUID
	msgs                []*DispatchMessage
}

// Durable streams (durable_streams.go).

// StreamGapError: a producer's sequence skipped past the next one the stream expects from it.
type StreamGapError struct {
	ProducerID      string
	LastSeq, GotSeq int64
}

// StreamAddress is a stream: its name in a namespace of its own, which is no tenant namespace.
type StreamAddress struct {
	Namespace, Topic string
}

// StreamPublish is a producer's next messages to a stream, from FirstSeq on.
type StreamPublish struct {
	StreamAddress
	ProducerID string
	FirstSeq   int64
	Messages   []StreamMessageBody
}

// StreamMessageBody is a message's payload, or the ref of one uploaded on its own, with the
// uploaded payload's size (what the ref stands for; the usage counts it as published).
type StreamMessageBody struct {
	Payload    []byte
	PayloadRef string
	RefSize    int64
}

// StreamMessageHeader is STREAM_MESSAGE's.
type StreamMessageHeader struct {
	Offset      int64     `json:"offset"`
	ProducerID  string    `json:"producer_id"`
	ProducerSeq int64     `json:"producer_seq"`
	PayloadRef  string    `json:"payload_ref,omitempty"`
	At          time.Time `json:"at"`
}

// StreamCursor is where a reader is: after the message at Offset, which is the event EventID of
// the stream's topic. Its string form is opaque to clients.
type StreamCursor struct {
	Offset, EventID int64
}

// StreamEntry is a stored message as a reader gets it.
type StreamEntry struct {
	Cursor     StreamCursor
	Payload    []byte
	PayloadRef string
	CreatedAt  time.Time
}

// StreamState is a stream's row: its topic, and where its messages are.
type StreamState struct {
	TopicID         uuid.UUID
	Chunks          []int64
	LastOffset      int64
	LastEventID     int64
	Start           StreamCursor
	LastPublishedAt time.Time
}

// Frame (frame.go).

// HeaderSQL is the SQL projection of the header only: the framing length, then that many bytes.
// The tail read of a partition's log selects it in place of the payload.
const HeaderSQL = `substring(payload from 5 for (get_byte(payload, 0) << 24) | (get_byte(payload, 1) << 16) | (get_byte(payload, 2) << 8) | get_byte(payload, 3))`

// Guards (guards.go).

// The codes a write is refused with: V2C01 and V2P02 are SQLSTATEs raised in sql/schema/v2.sql,
// the rest are the refusals of the guards in transitions.go.
const (
	codeTaskNotActive    = "V2T01"
	codeTaskOtherStatus  = "V2T02"
	codeTaskOtherAttempt = "V2T03"
	codeTaskNotFinal     = "V2T04"
	codeStaleInvocation  = "V2D01"
	codeDurableLogMoved  = "V2D02"
	codeSealedChunk      = "V2C01"
	codeNotConsumer      = "V2P02"
	// Postgres's own unique_violation, the primary key of a row created twice
	codeUniqueViolation = "23505"
)

// Ingest (ingest.go).

// UserEvent is an event pushed by a client. It is a topic of its own in the log.
type UserEvent struct {
	ID                 uuid.UUID
	Key                string
	Payload            []byte
	AdditionalMetadata []byte
	// TriggeringWebhookName is the incoming webhook that received the event, if one did
	TriggeringWebhookName *string
	// Scope is the event's filter scope, recorded on the event (phase 1 evaluates no filters)
	Scope *string
}

// DurableSpawn is the durable task whose request spawns the children of a SpawnDurable batch.
type DurableSpawn struct {
	TaskID          uuid.UUID
	InvocationCount int32
	// StartedAt is set when the parent's start report has not been written yet (it is being
	// held back, see the dispatcher's start linger): TASK_STARTED is appended to the parent's
	// topic in this batch, which is also the worker's acknowledgement of the assignment.
	StartedAt *time.Time
	// Attempt is the attempt the parent's worker was given; with StartedAt.
	Attempt *int32
	// DAG: the parent is a DAG run and the children are its steps
	DAG bool
}

type CreateTaskOpts struct {
	ID                 uuid.UUID
	Config             *TaskConfig
	Input              []byte
	RootTaskID         uuid.UUID
	ParentTaskID       *uuid.UUID
	ChildIndex         *int32
	ChildKey           *string
	TriggeringEventID  *uuid.UUID
	AdditionalMetadata []byte
	DesiredWorkerID    *uuid.UUID
	// DesiredWorkerLabels is the JSON v1 stores for a run's labels ([]sqlcv1.GetDesiredLabelsRow).
	DesiredWorkerLabels []byte
	// Priority overrides the version's default when the trigger named one (1 to 3, as v1).
	Priority *int32
	// NodeID is the entry of the parent's durable log this task is, EntryKey its key
	// (RunEntryKey); SpawnDurable only.
	NodeID   int64
	EntryKey string
	// ChildSpawnKey is the child's identity under its parent for the trigger RPCs' dedupe
	// (SpawnKey; v1's childSpawnKey): set for a spawn that named an index, nil otherwise.
	// createTasks claims "<parent id>/<spawn key>" through v2_idempotency_key, in the same
	// statement as the version's idempotency key; a task that loses the claim is not created and
	// comes back as an IdempotencyCollision with ChildSpawn set, naming the child the parent has.
	ChildSpawnKey *string
	// idempotencyKey is the version's expression evaluated over the input, set by createTasks.
	idempotencyKey *string
	// childKey is the spawn key's claim key (childClaimKey), set by createTasks.
	childKey *string
	// Final creates the task already final, never queued: a DAG step the DAG operator skipped or
	// cancelled. SpawnDurable only.
	Final *CreatedFinal
	// replay is set when the task is a finalized run being replayed under its own id
	replay *replayOf
}

// CreatedFinal is the final status a task is created with. Skipped: a DAG step that did not run,
// which completes.
type CreatedFinal struct {
	Status  TaskFinalStatus
	Payload []byte
	Error   *string
	Skipped bool
}

// IdempotencyCollision is a task that was not created because another run holds its idempotency
// key (v1's IdempotencyCollision, pkg/repository/idempotency.go).
type IdempotencyCollision struct {
	Key            string
	TaskID         uuid.UUID
	ExistingTaskID uuid.UUID
	// ChildSpawn: the key was the task's spawn key under its parent (CreateTaskOpts.ChildSpawnKey),
	// and ExistingTaskID is the child the parent already has. The trigger RPCs answer with it
	// instead of failing.
	ChildSpawn bool
}

// IdempotencyCollisionError is what SpawnDurable returns when a child's key is held: nothing was
// written.
type IdempotencyCollisionError struct {
	Collisions []IdempotencyCollision
}

type FinalizeTaskOpts struct {
	TaskID       uuid.UUID
	Status       TaskFinalStatus
	Payload      []byte
	ErrorMessage *string
	IsDurable    bool
	// Waiter is the durable log entry waiting on the task, satisfied in the same batch.
	Waiter *Waiter
	// Attempt, when the worker named one, must be the task's current attempt.
	Attempt *int32
	// StartedAt is set when the worker's start report has not been written yet (it arrived just
	// ahead of this one and was held back for it): TASK_STARTED is appended in this batch,
	// ahead of the final event.
	StartedAt *time.Time
	// DeliveredBy is the caller's process when it holds the waiting task's durable stream and
	// delivers the satisfied entry itself; nil hands the delivery to the scheduler to route.
	DeliveredBy *uuid.UUID
	// FromWorker is set for a worker's report, which applies only to a task that is assigned to a
	// worker (workerStatuses). Without it the task is finalized in whatever status it is in.
	FromWorker bool
	// Reason is the final event's; empty for a worker's report
	Reason string
	// RetryAfter is the delay a failed attempt's worker asked for its retry (FailTask), in place of
	// the version's backoff
	RetryAfter *time.Duration
	// StepErrors: a failed DAG run's (ReportHeader)
	StepErrors map[string]string
}

// TaskInfo routes a worker's event for a task, and is what a child spawned through the trigger
// RPCs takes from its parent.
type TaskInfo struct {
	Namespace          string
	RootTaskID         uuid.UUID
	AdditionalMetadata []byte
	Attempt            int32
	IsDurable          bool
	// IsDAG: a DAG run, whose live steps are cancelled with it
	IsDAG       bool
	VersionName string
	// ActionID names the task as the SDKs know it, with VersionName (TaskName)
	ActionID string
	Waiter   *Waiter
	// durable tasks: the current invocation and the last node of its log
	InvocationCount int32
	LatestNodeID    int64
	// WorkerID and WorkerProcessID are the assigned worker and the process holding its stream
	WorkerID        *uuid.UUID
	WorkerProcessID *uuid.UUID
}

// RunLookup is what a run subscription or GetRunDetails learns about a run: where its events are
// (its namespace, hence its partition, and the chunks of its topic) and its state.
type RunLookup struct {
	ID          uuid.UUID
	Namespace   string
	DisplayName string
	// ActionID names the task as the SDKs know it, with DisplayName (TaskName): the active row's
	// snapshot while the run is live, empty once it is final (the finalized row does not copy it;
	// read the TASK_CREATED header)
	ActionID string
	// Status is the row's status as the view spells it (v2_run_active_status while live, v2_run_final_status
	// once final).
	Status string
	// CreatedEventID is the TASK_CREATED event, in the first of Chunks; its header carries the
	// additional metadata and its body the input.
	CreatedEventID int64
	// Chunks are the chunks the run's topic was written to, in order. An event is read from them by
	// primary key (ReadEvent), the ones it may be in tried in turn.
	Chunks []int64
	// RetryCount counts the attempts before the current one, retries and replays alike
	RetryCount int32
	// StartedAt is nil until the run starts, FinishedAt until it is final
	StartedAt, FinishedAt *time.Time
	// FirstStepStartedAt is a live DAG run's: nil until a step starts or ends
	FirstStepStartedAt *time.Time
	// Final is nil while the run is live.
	Final *FinalRun
}

// FinalRun is a finalized run as its row has it. The body of the final event (a completed run's
// output) is not on the row: ReadEvent reads it by primary key, in the last chunk or the one before
// it (its writer may have held the previous chunk across a roll).
type FinalRun struct {
	Status       TaskFinalStatus
	ErrorMessage *string
	EventID      int64
}

const internalIdempotencyKeyPrefix = "hatchet_internal_"

// childSpawnKeyTTL bounds a child's spawn key claim: the lost-response window of a spawn, in which
// an SDK repeats a trigger it got no answer to (v1 found the child on the run tables for as long
// as they kept it). A durable parent that spawns again days later is answered from its own log
// (dispatcher/v2/durable.go), not from the key. Past the TTL a repeated indexed spawn under a
// still-active parent creates a second child, as the run-views review accepted.
const childSpawnKeyTTL = 24 * time.Hour

// entryOf is the task whose durable log a created task is an entry of: a durable parent's spawn,
// a DAG run's step among them.
type entryOf struct {
	TaskID          uuid.UUID
	InvocationCount int32
	DAG             bool
}

// Event kinds.

// EventKind is the kind column of a log event. The canonical list lives here (event-sourced
// scheduler design, 7.9); the schema leaves the kind to the application. Unused numbers: 2 (QUEUED is a row status), 9 (retry scheduled), 11 to 17 (timeouts, rate
// limited, concurrency held and released, paused and resumed: row projections or final-event
// reasons), 23 and 24 (sleeps: WAIT_* entries), 33 and 34 (durable kinds the prototype reserved;
// an invocation starts with TASK_ASSIGNED, which carries the invocation count).
type EventKind int16

const (
	EventKindTaskCreated        EventKind = 1
	EventKindTaskAssigned       EventKind = 3
	EventKindTaskStarted        EventKind = 4
	EventKindTaskCompleted      EventKind = 5
	EventKindTaskFailed         EventKind = 6
	EventKindTaskCancelled      EventKind = 7
	EventKindTaskSkipped        EventKind = 8
	EventKindTaskRequeued       EventKind = 10
	EventKindTaskAssignmentLost EventKind = 18
	// EventKindTaskTimeoutRefreshed moves the current attempt's execution deadline (RefreshTimeout)
	EventKindTaskTimeoutRefreshed EventKind = 19
	// EventKindTaskEvicted: a durable task's worker gave it up while it waits (EvictTask)
	EventKindTaskEvicted EventKind = 20

	EventKindDurableEntryCreated   EventKind = 30
	EventKindDurableEntrySatisfied EventKind = 31
	// EventKindWaitConditionMatched: a user event satisfied a condition of a wait with an or-group
	// still open
	EventKindWaitConditionMatched EventKind = 32

	// EventKindStreamMessage is a durable stream's message (PublishStream)
	EventKindStreamMessage EventKind = 40

	EventKindUserEventReceived EventKind = 50

	EventKindRateLimitPut    EventKind = 60
	EventKindRateLimitPaused EventKind = 61

	// EventKindTaskVersionPaused pauses or resumes a definition's versions (PauseTaskVersions)
	EventKindTaskVersionPaused EventKind = 70

	EventKindWorkerRegistered EventKind = 80
	EventKindWorkerUp         EventKind = 81
	EventKindWorkerDown       EventKind = 82
	EventKindWorkerLabelsPut  EventKind = 83
	EventKindWorkerSlotsPut   EventKind = 84
	EventKindWorkerActionsPut EventKind = 85
	EventKindWorkerDeleted    EventKind = 86
	EventKindWorkerHeartbeat  EventKind = 87
)

// TaskFinalStatus is the status a worker's final report gives a task, as v2_run_final_status
// spells it.
type TaskFinalStatus string

const (
	TaskFinalStatusCompleted TaskFinalStatus = "COMPLETED"
	TaskFinalStatusFailed    TaskFinalStatus = "FAILED"
	TaskFinalStatusCancelled TaskFinalStatus = "CANCELLED"
)

// ProcessKindDispatcher is the process kind the gRPC layer heartbeats as (the ownership
// repository takes the generated type).
const ProcessKindDispatcher = sqlcv2.V2ProcessKindDISPATCHER

// Log (log.go).

// EventLog is the append side of the event log. The ingestion layer's writes go through it, so
// that an implementation that forwards to the scheduler can replace the one that writes Postgres.
type EventLog interface {
	// Append queues the insert of one framed event of the topic onto p, into the chunk of place,
	// keyed by place.TenantNamespaceID (the row has no tenant). The handle reads the row back once the
	// batch is sent; that row is what the wake-up carries. The first append on p makes the batch
	// take its transaction id ahead of the insert (Pipeline.takeTransactionID).
	Append(ctx context.Context, p *Pipeline, place Placement, topicID uuid.UUID, kind EventKind, payload []byte) *AppendedEvent
}

// AppendedEvent is the handle of one queued event insert.
type AppendedEvent struct {
	EventRow
	res *sqlcv2.InsertEventBatchResults
	// guarded reads back an event its statement appends only while its guard holds, and reports
	// whether it was appended
	guarded func(e *AppendedEvent) (bool, error)
	// missing: the guarded statement appended nothing
	missing bool
}

// eventLog appends to the active chunk table of the namespace's partition.
type eventLog struct {
	*sharedRepository
}

// Messages to the dispatchers and the engine.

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

// Operator (operator.go).

// DAGOperatorName is the name of the one DAG operator row of a namespace.
const DAGOperatorName = "default"

// OperatorRepository is what hosting the DAG operator reads: its rows, which every process
// hosts, and the DAGs whose runs it takes.
type OperatorRepository interface {
	GetOperator(ctx context.Context, id uuid.UUID) (*sqlcv2.V2Operator, error)
	ListDAGOperators(ctx context.Context) ([]*sqlcv2.V2Operator, error)
	// ListDAGOrchestrationActions is the action of every DAG of the namespace: a DAG run is a
	// durable task of its DAG's action.
	ListDAGOrchestrationActions(ctx context.Context, tenantID uuid.UUID, namespace string) ([]string, error)
	// CountOperatorActions is the actions held across the operator's workers.
	CountOperatorActions(ctx context.Context, tenantID, operatorID uuid.UUID) (int64, error)
	// ReleaseDeadOperatorWorkers drops the actions of the operator's workers that are down, other
	// than keep's, so they no longer count against the operator's budget.
	ReleaseDeadOperatorWorkers(ctx context.Context, tenantID, operatorID, keep uuid.UUID) (int64, error)
}

type operatorRepository struct {
	*sharedRepository
}

// ActionBudgetError is a delta that would leave the operator holding more actions than its limit.
type ActionBudgetError struct {
	Linked int64
	Limit  int64
}

// Ownership (ownership.go).

// Namespace is one (tenant, namespace) and the partition it is placed on.
type Namespace struct {
	// ID is the namespace's surrogate (v2_tenant_namespace.id), which its events carry
	ID          int64
	TenantID    uuid.UUID
	Namespace   string
	PartitionID int16
}

// RollPolicy is the engine's chunking configuration (not schema, see v2_partition).
type RollPolicy struct {
	// MaxRows rolls a chunk once this many event ids were handed out since it opened.
	MaxRows int64
	// MaxAge rolls a non-empty chunk older than this; zero disables it.
	MaxAge time.Duration
	// SealGrace is how long a rolled chunk stays open to late inserts, counted from the start of the
	// roll's transaction: a roll that waited on a lock leaves writers that much less. An insert
	// after the seal fails with V2C01.
	SealGrace time.Duration
}

// Grant is one claim of a partition: the partition and the generation the claim gave it. Every
// claim of a partition, by any process, bumps its generation, so a process's grant names one
// uninterrupted stretch of its ownership: a process that loses a partition and claims it back holds
// a new grant, and the fence refuses work decided under the old one.
type Grant struct {
	PartitionID int16
	Generation  int64
}

// SchedulerRepository is the scheduling layer's database access to everything about partitions
// (the process heartbeat, partition claims, namespace placement and chunk rolling), to the cursor
// reads of its namespaces' logs and to the events of the scheduler's own decisions (scheduler.go).
// Events that a user or a worker causes are written by the ViewController.
type SchedulerRepository interface {
	// HeartbeatProcess registers the process on its first call and keeps it live for another ttl on
	// each later one. Dispatchers call it; a scheduler's heartbeat is its ClaimPartitions.
	HeartbeatProcess(ctx context.Context, processID uuid.UUID, kind sqlcv2.V2ProcessKind, ttl time.Duration) error
	// DeleteProcess removes the process's row on shutdown. Partitions it still owns become unowned.
	DeleteProcess(ctx context.Context, processID uuid.UUID) error
	// DeleteExpiredProcesses removes the rows of processes whose lease expired before the cutoff
	// (crashed processes; a graceful stop deletes its own row) and returns how many it removed.
	// Partitions they still owned become unowned.
	DeleteExpiredProcesses(ctx context.Context, expiredBefore time.Time) (int, error)

	// ClaimPartitions renews this scheduler's lease for ttl, takes its fair share of unowned
	// partitions and returns everything it owns afterwards, ordered by partition, in one
	// statement. It is a scheduler's only lease renewal: a scheduler counts toward the fair share
	// only while its claims succeed.
	ClaimPartitions(ctx context.Context, processID uuid.UUID, ttl time.Duration) ([]Grant, error)
	// ReleasePartitions hands back every partition the process owns, so that another scheduler can
	// claim them without waiting for the lease to expire.
	ReleasePartitions(ctx context.Context, processID uuid.UUID) error
	// ReleaseSomePartitions hands the given partitions back: the cooperative half of rebalancing.
	ReleaseSomePartitions(ctx context.Context, processID uuid.UUID, partitionIDs []int16) error
	// FairShare is how many partitions one live scheduler should own.
	FairShare(ctx context.Context, partitions int) (int, error)

	// PlaceTenants places the default namespace of every v2 tenant that has none yet.
	PlaceTenants(ctx context.Context) error
	// ListNamespaces returns the namespaces placed on the given partitions.
	ListNamespaces(ctx context.Context, partitionIDs []int16) ([]Namespace, error)
	// ListAllNamespaces is every active namespace on every partition.
	ListAllNamespaces(ctx context.Context) ([]Namespace, error)

	// LoadSnapshot is the owner's start: the horizon, each namespace's predecessor checkpoint and
	// the views of the namespaces, in one repeatable-read transaction. Of the waits on sleeps alone
	// it reads those with a sleep due before waitsUntil.
	LoadSnapshot(ctx context.Context, partitionID int16, namespaces []Namespace, waitsUntil time.Time) (*PartitionSnapshot, error)
	// ListWaitsDue reads every condition of the namespace's waits with a sleep due in [from, until).
	ListWaitsDue(ctx context.Context, ns Namespace, from, until time.Time) ([]*sqlcv2.ListWaitsDueRow, error)
	// PollNamespaces is one poll of the owner's reader on a partition: the cursor reads of every
	// namespace it serves there, in one batch, in the order the safe rule needs.
	PollNamespaces(ctx context.Context, partitionID int16, chunks []int64, cursors []NamespaceCursor, page int32) (*PollResult, error)

	// RegisterConsumer inserts the process's row of the given role for the namespace (the OLAP
	// writer's CONSUMER row; the scheduler's PRIMARY rows go in with its first checkpoint).
	// Checkpoint moves each namespace's PRIMARY row of the process to its own applied position,
	// inserting the rows of the new ones first, in one batch fenced on the grant (ErrNotOwner when
	// the fence or the function refuses); DeleteDeadConsumers removes the PRIMARY and STANDBY rows
	// of expired processes on the partitions, and DeleteConsumers the process's own rows on the
	// partitions it releases.
	RegisterConsumer(ctx context.Context, ns Namespace, processID uuid.UUID, role sqlcv2.V2ConsumerRole) error
	Checkpoint(ctx context.Context, grant Grant, positions []NamespacePosition, processID uuid.UUID) error
	// CheckpointFollower moves a STANDBY or OLAP consumer's rows: plain updates, the process is the
	// only writer of its own rows and owns no partition to fence on.
	CheckpointFollower(ctx context.Context, positions []NamespacePosition, processID uuid.UUID) error
	DeleteDeadConsumers(ctx context.Context, partitionIDs []int16) error
	DeleteConsumers(ctx context.Context, partitionIDs []int16, processID uuid.UUID) error

	// The OLAP writer's side of the consumer model (05-olap.md): ListLiveProcesses is the live
	// processes of a kind in id order, which the writers divide the namespaces by; LoadFollowerStart
	// is the horizon, the oldest retained position and each namespace's OLAP checkpoint on a
	// partition, in one repeatable-read transaction; ListRetainedChunks is the chunks whose Postgres
	// copy may hold an event above a position; DeleteDeadOLAPConsumers removes the CONSUMER rows of
	// expired processes for the namespaces this writer has checkpointed; ReadEventBodies reads the
	// bodies of the given events by primary key, in one batch.
	ListLiveProcesses(ctx context.Context, kind sqlcv2.V2ProcessKind) ([]uuid.UUID, error)
	LoadFollowerStart(ctx context.Context, partitionID int16) (*PartitionSnapshot, error)
	ListRetainedChunks(ctx context.Context, partitionID int16, afterID int64) ([]int64, error)
	DeleteDeadOLAPConsumers(ctx context.Context, tenantNamespaceIDs []int64) error
	ReadEventBodies(ctx context.Context, refs []EventRef) (map[int64][]byte, error)
	// SweepInactiveWorkers deletes one batch (at most batch rows, oldest first) of the partition's
	// worker rows that went down before cutoff, behind the grant's fence, and returns how many it
	// deleted. It never waits on a worker row lock (SKIP LOCKED); only the fence can wait.
	SweepInactiveWorkers(ctx context.Context, grant Grant, processID uuid.UUID, cutoff time.Time, batch int32) (int, error)

	// WriteDecisions writes one pass of a namespace's decisions in one fenced batch and pushes what
	// it wrote to the dispatchers; Push sends dispatch messages whose events are already committed.
	WriteDecisions(ctx context.Context, pass PassContext, d Decisions) (Written, error)
	// WriteDecisionsMany writes the passes of several namespaces of one partition as one fenced
	// write and returns what each wrote, in order; an error means none of them wrote anything.
	WriteDecisionsMany(ctx context.Context, writes []PassWrite) ([]Written, error)
	Push(ctx context.Context, processID, tenantID uuid.UUID, msgs []*DispatchMessage)

	// Fence runs the ownership assertion on db, which fails with ErrNotOwner when the process no
	// longer holds the grant; a batch that acts for a partition runs it first.
	Fence(ctx context.Context, db sqlcv2.DBTX, grant Grant, processID uuid.UUID) error

	// RollChunks applies the roll policy to the partitions this process holds and seals chunks
	// past their grace. Each roll is fenced on the process's grant.
	RollChunks(ctx context.Context, processID uuid.UUID, grants []Grant, policy RollPolicy) (rolled int, err error)
	// OldestClosingChunkAge is how long the oldest CLOSING chunk of any partition has waited for its
	// seal; zero when there is none.
	OldestClosingChunkAge(ctx context.Context) (time.Duration, error)
	// EnsureFinalizedPartitions creates the finalized view's daily partitions around today.
	EnsureFinalizedPartitions(ctx context.Context) error
}

type schedulerRepository struct {
	*sharedRepository
	log EventLog
	// views writes what the pass writes as a worker's report would: cancels, and DAG runs' steps
	views  *viewController
	pubsub msgqueue.PubSub
	// dispatch publishes the scheduler's pushes off the pass, packed (dispatchQueue)
	dispatch dispatchQueue
	// dropped is the set of chunk ids this process has found without a Postgres copy (06-offload.md):
	// an assignment of a task created in one of them is built without the inline input read
	dropped sync.Map
}

// notOwnerErrCode is the ERRCODE v2_assert_partition_owner raises with.
const notOwnerErrCode = "V2P01"

// Partition (partition.go).

// Placement is where a namespace's events go right now.
type Placement struct {
	PartitionID int16
	// TenantNamespaceID is the namespace's surrogate (v2_tenant_namespace.id); every event carries it.
	TenantNamespaceID int64
	ChunkID           int64
	EventSequence     string
}

type namespaceKey struct {
	tenantID  uuid.UUID
	namespace string
}

// namespacePlacement is what the cache keeps per namespace: its partition and its surrogate.
type namespacePlacement struct {
	partitionID       int16
	tenantNamespaceID int64
}

// PartitionCache is a process's read-only copy of namespace placement and of each partition's
// active chunk. Writers never decide placement and never roll a chunk; they only follow what the
// scheduling layer wrote.
type PartitionCache struct {
	shared  *sharedRepository
	tenants TenantRepository
	running atomic.Bool

	mu         sync.RWMutex
	namespaces map[namespaceKey]namespacePlacement
	// byID is the reverse of namespaces: the surrogate a run-side row carries to its key
	byID   map[int64]namespaceKey
	active map[int16]int64

	refreshMu   sync.Mutex
	lastRefresh time.Time
}

// Pass (pass.go).

// MaxInlineInput is the largest task input that rides in the assignment message; a larger one is
// read from the log by the dispatcher.
const MaxInlineInput = 4096

// Assignment is one scheduling decision: the task goes to the worker, through the process that
// holds the worker's stream.
type Assignment struct {
	TaskID    uuid.UUID
	WorkerID  uuid.UUID
	ProcessID uuid.UUID
	// Attempt is the attempt the task is on
	Attempt   int32
	IsDurable bool
	// InvocationCount is the invocation this assignment starts (durable tasks)
	InvocationCount int32
	// the task's TASK_CREATED event, which holds its input
	CreatedChunkID int64
	CreatedEventID int64
	Waiter         *Waiter
	Trace          map[string]string
	// the concurrency slots the assignment holds and the rate-limit units it consumes
	ConcurrencyHeld []HeldSlot
	RateLimits      []AdmittedUnits
	// ExecutionTimeout is how long the assignment may run, zero for no limit
	ExecutionTimeout time.Duration
}

// Fail fails an assignment as a worker's failure would: one that ran past its execution deadline,
// retried while the task has a retry left, or one whose worker died once the task had used up its
// reassignments, not retried. A worker running it is told to stop.
type Fail struct {
	Assignment
	Message   string
	Reason    string
	Retryable bool
}

// Cancel is the scheduler cancelling a task its concurrency strategy turned away: the task is
// finalized CANCELLED on the attempt it was decided on, and a worker running it is told to stop.
type Cancel struct {
	TaskID    uuid.UUID
	Attempt   int32
	IsDurable bool
	Waiter    *Waiter
	Reason    string
	// WorkerID and ProcessID are set when the task is assigned
	WorkerID  uuid.UUID
	ProcessID uuid.UUID
}

// Requeue gives up on a task's assignment: the attempt it abandons and why.
type Requeue struct {
	TaskID  uuid.UUID
	Attempt int32
	Reason  RequeueReason
}

// WorkerDown is the scheduler's liveness verdict on a worker UP on the process.
type WorkerDown struct {
	WorkerID  uuid.UUID
	ProcessID uuid.UUID
	Reason    WorkerDownReason
	// LastHeartbeatAt is set for a heartbeat_timeout verdict
	LastHeartbeatAt time.Time
}

// Decisions is one pass of a namespace's scheduler, in the order it is written.
type Decisions struct {
	Verdicts    []WorkerDown
	Lost        []Assignment
	Requeues    []Requeue
	Waits       []WaitSatisfied
	Matches     []WaitMatched
	Assignments []Assignment
	Cancels     []Cancel
	Fails       []Fail
}

// PassContext is where and for whom a pass writes. Now is the instant its decisions were made for:
// the `at` of every event it appends, so the deadlines the scheduler derives from those events do
// not depend on when the pass ran.
type PassContext struct {
	Placement Placement
	Namespace Namespace
	// ProcessID and Grant are the partition's owner and its claim, which the pass is fenced on
	ProcessID uuid.UUID
	Grant     Grant
	Now       time.Time
}

// Written is what a pass wrote: the events of its decisions that were written, in id order.
type Written struct {
	Events []EventRow
}

// PassWrite is one namespace's pass in a WriteDecisionsMany.
type PassWrite struct {
	Pass      PassContext
	Decisions Decisions
}

// pass is one write being built by WriteDecisions.
type pass struct {
	PassContext
	r  *schedulerRepository
	vc *viewController
	// sends build each applied op's dispatch messages once the write has committed
	sends    []func()
	messages map[uuid.UUID][]*DispatchMessage
}

// Pause (pause.go).

// PauseTaskVersionOpts is a pause or a resume of a definition. QueueTTL is how long a task of a
// paused definition may stay queued before it is cancelled, zero for no limit; the behaviors are
// what a paused definition does with its cron and scheduled runs.
type PauseTaskVersionOpts struct {
	Paused            bool
	QueueTTL          time.Duration
	CronBehavior      sqlcv2.V2PausedQueueBehavior
	ScheduledBehavior sqlcv2.V2PausedQueueBehavior
}

// PausedTaskVersion is a paused version in a scheduler snapshot.
type PausedTaskVersion struct {
	ID       uuid.UUID
	PausedAt time.Time
	QueueTTL time.Duration
}

// Pipeline (pipeline.go).

// Pipeline collects the batches of several generated :batchexec / :batchone / :batchmany queries
// and sends them as ONE pgx batch: one network round trip and, outside an explicit transaction, one
// implicit transaction. Usage:
//
//	p := NewPipeline()
//	r1 := q.InsertEvent(ctx, p.Chunk(chunkID), events)
//	r2 := q.InsertActiveTask(ctx, p.DB(), tasks)
//	if err := p.Send(ctx, db); err != nil { ... }
//	r1.Exec(...); r2.Exec(...)   // results MUST be read in the order the queries were queued
//	err := p.Close()
//
// Reading results is optional: results of statements nobody reads (the plain writes queued
// between two reads) are skipped for the caller, and Close drains whatever is left and returns the
// first error of the whole batch, which is all a write-only caller needs.
type Pipeline struct {
	batch   *pgx.Batch
	results pgx.BatchResults
	sent    bool
	// cursor is how many statements' results have been consumed
	cursor int
	// skipErr is the first error met while skipping results nobody asked for
	skipErr error
	// hasTransactionID is set once takeTransactionID is queued
	hasTransactionID bool
	// genericOn is set while the statements queued last run under plan_cache_mode = auto
	genericOn bool
}

type pipelineDB struct {
	p       *Pipeline
	chunkID int64
	bound   bool
	generic bool
}

type errRow struct{}

// pipelineResults is what a generated batch function holds in place of its own BatchResults. Reads
// are forwarded to the pipeline's single result stream at this query's own position, so result
// sets must be read in the order their queries were queued. Close is a no-op: the pipeline owns
// the stream.
type pipelineResults struct {
	p *Pipeline
	// next is the pipeline index of this query's next unread statement
	next int
}

type seekErrRow struct{ err error }

// Policies (policies.go).

// policyInput is what a task's CEL expressions are evaluated over, decoded once and only when one
// of them needs it.
type policyInput struct {
	t  *CreateTaskOpts
	in cel.Input
}

// Replay (replay.go).

// replayOf is where a replayed run left off: the chunks its topic was written to, its last
// invocation and durable log node, how many of its entries were satisfied, the attempt it goes on
// with, and the point its new generation's log goes on from.
type replayOf struct {
	chunks          []int64
	invocationCount int32
	latestNode      int64
	satisfied       int64
	attempt         int32
	// generation is how many TASK_CREATED the topic holds: the generation being replayed
	generation int32
	point      ReplayPoint
}

// keptStep is a DAG step's entry, as a replay from another step carries it over.
type keptStep struct {
	entry     DurableEntryHeader
	satisfied *DurableEntryHeader
	body      []byte
}

// DurableLogEntry is an entry of a durable task's log as a replaying invocation resolves it.
type DurableLogEntry struct {
	NodeID int64
	Kind   string
	// ChildID is a spawned run's id, Conditions a wait's
	ChildID    uuid.UUID
	Conditions []WaitCondition
	// Key is the entry's key (RunEntryKey, WaitEntryKey, MemoEntryKey), empty for an entry written
	// before entries had one; SpawnKey a spawn's child key; ChildIndex its index among the parent's
	// spawns, when the SDK sent one
	Key, SpawnKey string
	ChildIndex    *int32
	// DAG: a DAG run's step; Step is its readable id, Skipped: it was created skipped
	DAG     bool
	Step    string
	Skipped bool
	// Superseded: the entry is not in the current generation's log (ReplayPoint): it was written
	// under an earlier generation and a replay since discarded it
	Superseded bool
	// InvocationCount is the invocation that wrote the entry, as the log row counted it (0 for one
	// written before entries carried it; a DAG replay's kept re-appends keep their original one)
	InvocationCount int32
	Satisfied       bool
	// SatisfiedSeq orders the satisfied entries as they were satisfied (the id of the
	// DURABLE_ENTRY_SATISFIED event; ties, from settleFinalChildren, go by node): the order the
	// worker saw their results in, which a replay delivers them in again. 0 while unsatisfied.
	SatisfiedSeq int64
	// Status and Payload are a satisfied entry's: the result the worker gets, or its error
	Status  string
	Payload []byte
}

// generationLogs folds the TASK_CREATED and DURABLE_ENTRY_CREATED events of a topic, in order,
// into the log of each generation: a generation's log is the nodes of the log it goes on from
// below its replay point, plus the nodes written under it. A TASK_CREATED without a replay point
// (written before replays carried one) keeps nothing, which is what the reader of that time made
// of it: every entry before the latest TASK_CREATED was superseded.
type generationLogs struct {
	logs []map[int64]bool
}

// durableTopic is a durable task's topic folded by generation (ReplayPoint): its entries by node,
// and for each generation the nodes its invocations replay and extend, in order.
type durableTopic struct {
	entries map[int64]*DurableLogEntry
	// logs[g-1] is generation g's log, sorted by node
	logs [][]int64
	// latestNode is the highest node of any entry on the topic
	latestNode int64
}

// Report batch (report_batch.go).

const (
	// reportWriters is how many report writes run at once; past it, reports queue and the next
	// write takes them together
	reportWriters = 10
	// maxReportBatch is how many reports one write takes at most
	maxReportBatch = 40
)

// reportBatcher writes worker reports in batches: whoever submits a report while a writer slot is
// free becomes a writer and writes everything queued, its own report included, in one transaction.
// Under low load a batch is one report; under load, reports queued behind busy writers share a
// transaction instead of each taking their own. No goroutine of its own runs, so nothing outlives
// the callers.
type reportBatcher struct {
	vc      *viewController
	writers chan struct{}

	mu     sync.Mutex
	queued []*reportRequest
}

type reportRequest struct {
	tenantID uuid.UUID
	place    Placement
	op       *writeOp
	// taken is set once a writer has the request; done is closed once its write has returned
	taken bool
	done  chan struct{}
	err   error
}

// Repository (repository.go).

type Repository interface {
	Tenants() TenantRepository
	Configs() ConfigRepository
	Scheduler() SchedulerRepository
	Partitions() *PartitionCache
	Views() ViewController
	Operators() OperatorRepository
	// OLAP is the API's read model of v2 tenants and the writer that keeps it (05b-olap-core.md).
	OLAP() OLAPRepository
	// Offload is the chunk exporter's side of the log and Chunks the cold read path behind every
	// read of a chunk whose Postgres copy is gone (06-offload.md). SetObjectStore configures the
	// store both use, once, before the services start; without it nothing is exported and every
	// read is served from Postgres.
	Offload() OffloadRepository
	Chunks() ColdChunkReader
	SetObjectStore(store ObjectStore, cacheBytes int64)
}

type sharedRepository struct {
	pool      *pgxpool.Pool
	queries   *sqlcv2.Queries
	l         *zerolog.Logger
	celParser *cel.CELParser
	// configs is the task versions a write may need to read, a DAG's on every step that ends
	configs *configRepository
	// store is the object store the exporter writes and the cold reader reads; nil until set
	store atomic.Pointer[ObjectStore]
	// cold reads a chunk whose Postgres copy is gone from its object (06-offload.md)
	cold *chunkReader
	// traces: the engine keeps traces (WithTraces); the ingest then names the engine's trace in a
	// run's metadata when the caller named none
	traces bool
}

type repositoryImpl struct {
	tenants    TenantRepository
	configs    ConfigRepository
	scheduler  SchedulerRepository
	partitions *PartitionCache
	views      ViewController
	operators  OperatorRepository
	olap       OLAPRepository
	offload    OffloadRepository
	chunks     *chunkReader
	shared     *sharedRepository
	pool       *pgxpool.Pool
}

type repositoryOpts struct {
	olapChunkParallelism int
	observers            olapObservers
}

// RepositoryOpt tunes the repository.
type RepositoryOpt func(*repositoryOpts)

// Run details (run_details.go).

// RunDetails is a run and its tasks as the API shows them.
type RunDetails struct {
	TenantID uuid.UUID
	Run      *RunTask
	// Tasks are a DAG run's steps in the order they were created, or the run itself
	Tasks []*RunTask
}

// RunTask is one task of a run. Status is v1's task status: QUEUED, RUNNING, COMPLETED, FAILED or
// CANCELLED.
type RunTask struct {
	ID       uuid.UUID
	ParentID *uuid.UUID
	// RootID is the run the task belongs to: a DAG step's DAG run, else the task itself
	RootID        uuid.UUID
	TaskVersionID uuid.UUID
	// Name is the task's name as the SDKs know it; empty for a DAG run
	Name string
	// IsEvicted: a durable task its worker evicted while it waits
	IsEvicted bool
	// WorkflowName is the name of the task's version: the DAG's for a DAG run, the task's for a
	// standalone task
	WorkflowName       string
	DisplayName        string
	IsDAG              bool
	Status             string
	Input              []byte
	Output             []byte
	Error              *string
	AdditionalMetadata []byte
	CreatedAt          time.Time
	StartedAt          *time.Time
	FinishedAt         *time.Time
	RetryCount         int32
}

// Scheduler (scheduler.go).

// NamespaceWorker is an UP worker as the scheduler rebuilds it from the views: ID is its public
// handle, TopicID its topic in the log (its events arrive under it).
type NamespaceWorker struct {
	ID               uuid.UUID
	TopicID          uuid.UUID
	ProcessID        uuid.UUID
	DurableProcessID *uuid.UUID
	Actions          []string
	Slots            map[string]int32
	Labels           []WorkerLabel
	LastEventID      int64
	// ProcessLive: the process holding the worker's action stream had a live lease at the snapshot.
	// A worker whose process is gone is stranded UP (nothing wrote its WORKER_DOWN) and the
	// scheduler downs it on its first pass.
	ProcessLive bool
}

// NamespaceSnapshot is everything a namespace's scheduler holds in memory, read from the views.
type NamespaceSnapshot struct {
	Runs    []*sqlcv2.ListActiveRunsByNamespaceRow
	Workers []*NamespaceWorker
	Waits   []*sqlcv2.ListWaitConditionsByNamespaceRow
	// WaitsUntil: every wait with a sleep due before it, or with an event condition, is in Waits
	WaitsUntil time.Time
	// Concurrency holds the runs' concurrency keys, by run then position
	Concurrency []*sqlcv2.ListActiveRunConcurrencyRow
	RateLimits  []*sqlcv2.ListRateLimitsByNamespaceRow
	// PausedVersions are the namespace's paused definitions
	PausedVersions []PausedTaskVersion
}

// PartitionSnapshot is one repeatable-read snapshot of a partition's namespaces, with the positions
// their cursors start from: Horizon is the partition sequence's last_value inside the snapshot, so
// every committed event with id <= Horizon is either in the views or in flight; Starts holds, by
// namespace, the position a predecessor's OWNER row left for it (absent when none: the cursor then
// starts a bounded distance below the horizon).
type PartitionSnapshot struct {
	Horizon int64
	Starts  map[int64]int64
	// Oldest is the position below which the partition's log is no longer in Postgres (the OLAP
	// writer's start for a namespace with no checkpoint); not read by the scheduler
	Oldest int64
	// Namespaces by v2_tenant_namespace.id
	Namespaces map[int64]*NamespaceSnapshot
}

// NamespaceCursor is one namespace's positions going into a poll: Applied and ReadPos bound the
// window (Applied, ReadPos] that is re-read when it is not empty; the new-row read starts at ReadPos.
type NamespaceCursor struct {
	TenantNamespaceID int64
	Applied, ReadPos  int64
}

// NamespaceRows is what one poll returned for one namespace: Range is the re-read of its window,
// New the rows above its read position, one page at most; each merged by id over the chunks read.
type NamespaceRows struct {
	Range, New []EventRow
}

// PollResult is what one poll returned, in the order the statements ran.
type PollResult struct {
	// Xmin of the clearing snapshot, taken before any read
	Xmin uint64
	// Rows by namespace; a namespace that returned nothing has no entry
	Rows map[int64]*NamespaceRows
	// Bound is the reader's own xid, taken after the reads
	Bound uint64
	// Chunks is the list for the next poll
	Chunks []int64
}

// NamespacePosition is a namespace's applied position, what its consumer row is checkpointed to.
// New: the process has no row for the namespace yet.
type NamespacePosition struct {
	Namespace Namespace
	Applied   int64
	New       bool
}

// Stream (stream.go).

// StreamChunk is a chunk a task put on the stream of its run: the run its subscribers know, a DAG
// step's DAG run or the task itself.
type StreamChunk struct {
	RunID     uuid.UUID `json:"run_id"`
	TaskID    uuid.UUID `json:"task_id"`
	Index     *int64    `json:"index,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	Payload   []byte    `json:"payload"`
}

type streamKey struct {
	tenantID, taskID uuid.UUID
}

type streamTarget struct {
	runID       uuid.UUID
	partitionID int16
}

// Tenants (tenants.go).

// tenantRefreshInterval bounds how often the set of v2 tenant ids is read again from the database.
// A database without the v2 schema is asked again only once a minute, so the processes that poll
// through Any do not fill the Postgres log of a v1-only deployment with undefined_table errors.
const (
	tenantRefreshInterval   = 5 * time.Second
	noSchemaRefreshInterval = time.Minute
)

// TenantRepository answers which tenants the v2 engine serves. A tenant is on v2 when it has a
// v2_tenant row; the row is created by OptIn and by nothing else.
type TenantRepository interface {
	// OptIn copies the tenant from the v0 tables into the v2 tables, once: Tenant, its
	// TenantMembers, their Users and its APITokens. It is idempotent.
	OptIn(ctx context.Context, tenantID uuid.UUID) error

	// IsV2 reports whether the tenant has a v2_tenant row. It reads a cached set of ids that is
	// re-read from the database once it is older than tenantRefreshInterval.
	IsV2(ctx context.Context, tenantID uuid.UUID) bool

	// Any reports whether any tenant is on v2, from the same cached set. The v2 process loops
	// (heartbeat, ownership, roller, partition cache) do nothing while it is false: a deployment
	// without v2 tenants, or without the v2 schema, reads nothing but this set and writes no v2 row.
	Any(ctx context.Context) bool
}

type tenantRepository struct {
	*sharedRepository

	queriesV1 *sqlcv1.Queries

	mu          sync.RWMutex
	ids         map[uuid.UUID]struct{}
	loaded      bool
	lastRefresh time.Time
	interval    time.Duration

	refreshMu sync.Mutex
}

// Transitions (transitions.go).

// taskWrite is a write to a task's active row. Which ones are valid in which status, and what each
// leaves the row in, is taskRules: every writer checks it on the locked row (write.go), and nothing
// else decides whether a task's event may be appended.
type taskWrite string

const (
	// the scheduler's decisions
	taskAssign            taskWrite = "assign"
	taskAssignmentLost    taskWrite = "assignment_lost"
	taskRequeueUnacked    taskWrite = "requeue_unacked"
	taskRequeueWorkerDown taskWrite = "requeue_worker_down"
	// a worker's reports
	taskStart          taskWrite = "start"
	taskRefreshTimeout taskWrite = "refresh_timeout"
	taskReport         taskWrite = "report"
	// a failed attempt queued again on its next attempt, by its worker's report or the scheduler's timeout
	taskRetry taskWrite = "retry"
	// a final status that is not a worker's report: a cancel, a timeout, a schedule timeout
	taskFinalize taskWrite = "finalize"
	// a spawn carrying its parent's start report: the parent must still be with its worker, on the
	// attempt; a DAG run, which the operator runs, in whatever status it is in
	taskSpawnFromWorker taskWrite = "spawn_from_worker"
	taskSpawnFrom       taskWrite = "spawn_from"
	// a durable task's worker gives it up while it waits, and it is queued again once restored
	taskEvict   taskWrite = "evict"
	taskRestore taskWrite = "restore"
)

// taskTo is what a write leaves the active row in.
type taskTo int

const (
	toSame taskTo = iota
	toAssigned
	toRunning
	// queued on the next attempt
	toQueuedNext
	// removed from the active rows: finalized
	toFinal
	toEvicted
)

type taskRule struct {
	// from is the statuses the write is valid in; nil is any active status
	from []sqlcv2.V2RunActiveStatus
	to   taskTo
}

// guardError is a write that its guard refused: the row is not in a state the write is valid in.
// The codes are the ones callers tell apart (IsTaskNotActive, IsStaleInvocation, ...).
type guardError struct {
	code string
	msg  string
}

// lockedTask is an active row as the write's first round trip read it, moved on by the ops the
// write has accepted so far.
type lockedTask struct {
	status  sqlcv2.V2RunActiveStatus
	attempt int32
}

// durableWrite is a write to a durable task's log row.
type durableWrite string

const (
	// the current invocation appends the entry after latestNode, the log's end
	durableExtend durableWrite = "extend"
	// the current invocation completes an entry of its log, wherever the log ends
	durableComplete durableWrite = "complete"
	// an assignment starts the task's next invocation
	durableInvoke durableWrite = "invoke"
	// an entry of the log is satisfied; a log that is gone (the task is final) takes nothing
)

// lockedDurable is a durable log row as the write read it, moved on by the ops accepted so far.
type lockedDurable struct {
	invocation int32
	latestNode int64
	// satisfiedOrder is the order of the log's last satisfied entry, moved on by the batch's own
	satisfiedOrder int64
}

// Views (views.go).

// ViewController projects what users and workers do onto the views. Every write is one pipelined
// batch (task writes: one implicit transaction; worker writes: inside one explicit transaction
// that first locks the worker's row) that appends the events through the EventLog and writes the
// view rows, each row's last_event_id and chunk_ranges with them, then publishes the batch's
// events as the partition's wake-up once it has committed. The gRPC services depend on this
// interface only.
type ViewController interface {
	// CreateTasks appends USER_EVENT_RECEIVED for each event and TASK_CREATED for each task, in
	// one batch, and projects the views. A task names the event that triggered it, or none when a
	// trigger RPC created it (a standalone run, or a child of a task that is not durable). A task
	// whose version has an idempotency key expression claims its key first (one transaction with
	// the batch): a task whose key another run holds is not created and comes back as a collision
	// naming that run; the events and the other tasks are written. An expression that does not
	// evaluate over the task's input fails the call with ErrIdempotencyKeyExpression.
	CreateTasks(ctx context.Context, tenantID uuid.UUID, namespace string, events []*UserEvent, tasks []CreateTaskOpts) ([]IdempotencyCollision, error)

	// SpawnDurable appends DURABLE_ENTRY_CREATED on the parent for each child, registers the
	// parent's wait on it, and creates the children as CreateTasks does, in one batch. A child
	// whose idempotency key another run holds fails the spawn whole with an
	// *IdempotencyCollisionError: nothing is written (the parent's log has no entry for a child
	// that was not created).
	SpawnDurable(ctx context.Context, tenantID uuid.UUID, namespace string, parent DurableSpawn, tasks []CreateTaskOpts) error
	// SpawnDAGSteps creates steps the DAG operator triggers for the DAG run parent names, of its
	// version versionID, as the entries that follow its log's end, as SpawnDurable does, and returns
	// the tasks they run as: a step the run ran before it was replayed runs again under its own id.
	SpawnDAGSteps(ctx context.Context, tenantID uuid.UUID, namespace string, parent DurableSpawn, versionID uuid.UUID, steps []DAGStep) ([]uuid.UUID, error)

	// RegisterWait appends DURABLE_ENTRY_CREATED for a durable task's wait on sleeps and user events
	// at nodeID, the end of its log, and inserts the wait's conditions, in one batch. A request from
	// an invocation that is not the current one, or that does not extend the log at its end, returns
	// an error IsStaleInvocation accepts; nothing was written.
	RegisterWait(ctx context.Context, tenantID uuid.UUID, namespace string, parent DurableSpawn, nodeID int64, conditions []WaitCondition, at time.Time) error
	// RearmWait registers again, at nodeID, a wait a replaying invocation found unsatisfied in the
	// task's log, whose last node is latestNode; the log does not move.
	// CreateMemo appends a memo entry at nodeID, the next node of the task's log; payload, when
	// the worker already has the value, satisfies it.
	CreateMemo(ctx context.Context, tenantID uuid.UUID, namespace string, parent DurableSpawn, nodeID int64, key, payload []byte) error
	// CompleteMemo records the value the worker computed for a memo entry of its current invocation.
	CompleteMemo(ctx context.Context, tenantID uuid.UUID, namespace string, taskID uuid.UUID, invocation int32, nodeID int64, payload []byte) error
	RearmWait(ctx context.Context, tenantID uuid.UUID, namespace string, parent DurableSpawn, nodeID, latestNode int64, conditions []WaitCondition, at time.Time) error
	// ReadDurableLog reads a durable task's log, by node, for a replaying invocation.
	// ReadRunInput reads the input a run was created with.
	ReadRunInput(ctx context.Context, tenantID, runID uuid.UUID) ([]byte, error)
	ReadDurableLog(ctx context.Context, tenantID, taskID uuid.UUID) (map[int64]*DurableLogEntry, error)

	// StartTask appends TASK_STARTED, unless the task has one already. attempt, when the worker
	// named one, must be the task's current attempt. A report the task's state refuses (already
	// final, not assigned to a worker, another attempt) returns an error IsTaskNotActive accepts;
	// nothing was written.
	StartTask(ctx context.Context, tenantID uuid.UUID, namespace string, taskID uuid.UUID, attempt *int32) error

	// FinalizeTask appends the final lifecycle event, moves the task to the finalized view and
	// satisfies the durable log entry waiting on it (DURABLE_ENTRY_SATISFIED on the waiter's
	// topic, in the same batch). It returns the satisfied entry when the caller delivers it. A
	// report the task's state refuses returns an error IsTaskNotActive accepts; nothing was written.
	// FailTask ends a worker's failed attempt (attempt): queued again on the next attempt while
	// the task has a retry left and the worker did not rule one out, else finalized as FAILED.
	FailTask(ctx context.Context, tenantID uuid.UUID, namespace string, opts FinalizeTaskOpts, attempt int32, retryable bool) (*SatisfiedEntry, bool, error)
	FinalizeTask(ctx context.Context, tenantID uuid.UUID, namespace string, opts FinalizeTaskOpts) (*SatisfiedEntry, error)
	// RefreshTimeout moves the running attempt's execution deadline on by increment and returns
	// the new one; ErrNoTimeout when the attempt has none.
	RefreshTimeout(ctx context.Context, tenantID uuid.UUID, namespace string, taskID uuid.UUID, attempt int32, increment time.Duration) (time.Time, error)

	// PutStream publishes a chunk a live task put on its run's stream to the run's subscribers.
	PutStream(ctx context.Context, tenantID, taskID uuid.UUID, index *int64, createdAt time.Time, payload []byte) error

	// GetTaskInfo reads what routes a worker's event for a task this process did not deliver, and
	// what a child spawned through the trigger RPCs takes from its parent. A task of another tenant
	// is not found.
	GetTaskInfo(ctx context.Context, tenantID, taskID uuid.UUID) (*TaskInfo, error)

	// FindChild reads the child a parent spawned under spawnKey (SpawnKey), from the spawn key its
	// creation claimed, in namespace (the parent's; empty resolves it from the parent's own row):
	// the trigger RPCs return it instead of spawning again.
	FindChild(ctx context.Context, tenantID, parentID uuid.UUID, spawnKey, namespace string) (uuid.UUID, bool, error)

	// ReadInput reads a task's input from the log, for an assignment whose message did not carry
	// it: the TASK_CREATED event by primary key, (tenant_namespace_id, task id, created_event_id), in the
	// chunk the message names.
	ReadInput(ctx context.Context, msg *DispatchMessage) ([]byte, error)

	// ReadSatisfiedEntries reads, in one round trip, the output of each task that satisfied an
	// entry this process has to deliver. The entries' events are already in the log.
	ReadSatisfiedEntries(ctx context.Context, msgs []*DispatchMessage) ([]*SatisfiedEntry, error)

	// LookupRuns reads the runs of the tenant among ids, live or finalized, in one round trip: what a
	// run subscription needs to find a run's partition and to answer for a run that is already
	// final, and what GetRunDetails reports. An id that is no run of the tenant is absent.
	LookupRuns(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]*RunLookup, error)

	// ReadEvent reads one event by primary key, (tenant_namespace_id, topic_id, id), in the first of
	// chunkIDs that has it, and returns its header and its body.
	ReadEvent(ctx context.Context, tenantNamespaceID int64, chunkIDs []int64, topicID uuid.UUID, eventID int64) ([]byte, []byte, error)

	// GetRunDetails reads a run, live or finalized, and its tasks: a DAG run's steps, or the run
	// itself. A run that does not exist is (nil, nil).
	GetRunDetails(ctx context.Context, runID uuid.UUID) (*RunDetails, error)

	// ListRuns lists the tenant's runs matching opts from the core views: the bulk cancel and replay RPCs'
	// filter (the API's lists read the OLAP, 05b-olap-core.md).
	ListRuns(ctx context.Context, tenantID uuid.UUID, opts ListRunsOpts) ([]*RunTask, error)

	// CancelRuns cancels the tenant's live runs among ids, and returns those it cancelled.
	CancelRuns(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error)
	// ReplayRuns runs the tenant's finalized runs among ids again under their own ids, and returns
	// those it replayed.
	ReplayRuns(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error)
	// BranchDurableTask replays a finalized durable task from the entry at position (counted from
	// 1) of generation's log (0: the current generation): the entries before it are kept, it and
	// those after it are done again. It returns the new generation. A live task comes back as an
	// error IsTaskNotFinal accepts; a run that is no durable task as ErrNotDurableTask; a position
	// or generation the log has not as ErrNoSuchBranch.
	BranchDurableTask(ctx context.Context, tenantID, taskID uuid.UUID, generation int32, position int64) (int32, error)
	EvictTask(ctx context.Context, tenantID, taskID uuid.UUID, invocation int32, reason string) (bool, error)
	RestoreTask(ctx context.Context, tenantID, taskID uuid.UUID) (bool, error)
	// PublishStream stores a producer's messages and returns the payload bytes it stored (a retried
	// message it skipped is not counted).
	PublishStream(ctx context.Context, tenantID uuid.UUID, pub StreamPublish) (int64, error)
	GetStream(ctx context.Context, tenantID uuid.UUID, addr StreamAddress) (*StreamState, error)
	ReadStream(ctx context.Context, tenantID uuid.UUID, st *StreamState, after StreamCursor, limit int) ([]StreamEntry, error)
	ResetStream(ctx context.Context, tenantID uuid.UUID, addr StreamAddress, at *StreamCursor) error

	// RegisterWorker appends WORKER_REGISTERED and creates the worker with its actions, slots
	// and labels.
	RegisterWorker(ctx context.Context, tenantID uuid.UUID, namespace string, opts CreateWorkerOpts) (uuid.UUID, error)
	// ImportWorker is the cutover's copy of a live v1 worker under its v1 id: the row, down and
	// without a process, with its actions, slots and labels, and WORKER_REGISTERED on a topic
	// minted here, which it returns. ErrWorkerExists when the id has a row.
	ImportWorker(ctx context.Context, tenantID uuid.UUID, namespace string, opts ImportWorkerOpts) (uuid.UUID, error)
	GetWorker(ctx context.Context, tenantID, workerID uuid.UUID) (*Worker, error)

	// ListenerConnected appends WORKER_UP: the process holds the worker's action stream.
	ListenerConnected(ctx context.Context, tenantID uuid.UUID, namespace string, workerID, processID uuid.UUID) error
	// DurableListenerConnected appends WORKER_UP: the process holds the worker's durable task stream.
	DurableListenerConnected(ctx context.Context, tenantID uuid.UUID, namespace string, workerID, processID uuid.UUID) error
	// ListenerDisconnected appends WORKER_DOWN, unless the worker's stream has since moved to
	// another process.
	ListenerDisconnected(ctx context.Context, tenantID uuid.UUID, namespace string, workerID, processID uuid.UUID, reason WorkerDownReason) error
	// Heartbeat appends WORKER_HEARTBEAT, on whichever process receives it; never coalesced.
	Heartbeat(ctx context.Context, tenantID uuid.UUID, namespace string, workerID uuid.UUID) error
	// UpsertWorkerLabels appends WORKER_LABELS_PUT and rewrites the worker's labels.
	UpsertWorkerLabels(ctx context.Context, tenantID uuid.UUID, namespace string, workerID uuid.UUID, labels []WorkerLabel) error
	// PutWorkerActions changes an operator worker's actions and appends WORKER_ACTIONS_PUT; it
	// reports how many it added and removed. A change past maxActions across the worker's operator
	// returns an *ActionBudgetError; negative is no bound.
	PutWorkerActions(ctx context.Context, tenantID uuid.UUID, namespace string, workerID uuid.UUID, add, remove []string, maxActions int64) (int, int, error)
	// PauseWorker stops the scheduler assigning to a worker, or lets it assign again.
	PauseWorker(ctx context.Context, tenantID uuid.UUID, namespace string, workerID uuid.UUID, paused bool) error
	// PauseTaskVersions pauses or resumes a definition: its tasks stay queued while it is paused.
	PauseTaskVersions(ctx context.Context, tenantID uuid.UUID, namespace, name string, opts PauseTaskVersionOpts) error

	// PutRateLimit appends RATE_LIMIT_PUT and sets the key's limit and window.
	PutRateLimit(ctx context.Context, tenantID uuid.UUID, namespace, key string, limit int32, window time.Duration) error
	// PauseRateLimit appends RATE_LIMIT_PAUSED and returns the time the key is paused until. A key
	// that does not exist returns ErrRateLimitNotFound.
	PauseRateLimit(ctx context.Context, tenantID uuid.UUID, namespace, key string, until time.Time) (time.Time, error)
}

// viewController is the Postgres implementation: the prototype's ingest (tasks, ingest.go) and
// worker (worker.go) repositories behind one interface.
type viewController struct {
	*sharedRepository
	log        EventLog
	partitions *PartitionCache
	pubsub     msgqueue.PubSub
	wakes      *wakeQueue
	// reports batches the workers' start and final reports
	reports *reportBatcher
}

// Waits (waits.go).

// lookbackCandidates bounds the past events read for a condition with an expression, each of whose
// payloads is read to evaluate it.
const lookbackCandidates = 100

// WaitSatisfied is the scheduler satisfying a durable task's wait on sleeps and user events: Result
// is the body of its DURABLE_ENTRY_SATISFIED, what the worker gets.
type WaitSatisfied struct {
	TaskID uuid.UUID
	NodeID int64
	Result []byte
	// Events are the user events that satisfied conditions, whose payloads the result gets
	Events []WaitEvent
}

// WaitMatched is the scheduler recording that a user event satisfied a condition of a wait that
// stays open, so a scheduler taking over has the condition's or-group satisfied.
type WaitMatched struct {
	TaskID    uuid.UUID
	NodeID    int64
	OrGroupID uuid.UUID
	// Action, ReadableDataKey and EventKey are the condition's, which the row is found by
	Action          string
	ReadableDataKey string
	EventKey        string
	Event           WaitEvent
}

// WaitEvent is a user event that satisfied a wait's condition.
type WaitEvent struct {
	Action          string
	ReadableDataKey string
	ChunkID         int64
	TopicID         uuid.UUID
	EventID         int64
}

// Wake queue (wake_queue.go).

// wakeQueue publishes the process's wake-ups with what queued while the last publish ran packed
// into one message per partition. On Postgres every notify commits under a database-wide lock and
// holds a pool connection, so a notify per write batch, one per pushed event at ingest rates,
// slows every transaction of the engine and holds back the scheduler's read of the log.
type wakeQueue struct {
	pubsub msgqueue.PubSub
	l      *zerolog.Logger

	mu      sync.Mutex
	pending map[wakeKey][]EventRow
	running bool
}

type wakeKey struct {
	partitionID int16
	// tenantID is for the message envelope only
	tenantID uuid.UUID
}

// Wakeup (wakeup.go).

// EventRow is an event as a cursor read of the log returns it: the row without its body. The
// wake-up a writer publishes after its batch commits carries the batch's rows in this shape, and
// the scheduler applies them exactly as it applies rows it read from the log itself, routing each
// by its TenantNamespaceID. There is no tenant on the row: the tenant is the namespace's. ChunkID
// is the chunk the row was written to: a reader that wants the body (the run subscriptions, for a
// completed run's output) reads it there by primary key, with no lookup of the chunk.
type EventRow struct {
	ID                int64           `json:"id"`
	TenantNamespaceID int64           `json:"tenant_namespace_id"`
	TopicID           uuid.UUID       `json:"topic_id"`
	Kind              EventKind       `json:"kind"`
	InsertedAt        time.Time       `json:"inserted_at"`
	Header            json.RawMessage `json:"header"`
	ChunkID           int64           `json:"chunk_id"`
}

// wakeup is the message one write batch publishes once it has committed: the events the batch
// appended, on the subject of the partition they were written to. A batch is one namespace, so
// one partition. Delivery is best effort and nothing here retries: a lost wake-up is recovered by
// the scheduler's tail of the partition's log.
type wakeup struct {
	// tenantID is the namespace's tenant, for the message envelope only; the rows do not carry it
	tenantID uuid.UUID
	place    Placement
	events   []*AppendedEvent
	// queue publishes it packed with the process's other wake-ups; nil publishes nothing
	queue *wakeQueue
}

// Worker (worker.go).

type CreateWorkerOpts struct {
	Name      string
	ProcessID uuid.UUID
	Actions   []string
	Slots     map[string]int32
	Labels    []WorkerLabel
	SDK       *WorkerSDK
	// OperatorID is the operator whose host registered the worker; in-process operator workers are
	// exempt from the tenant's limits
	OperatorID       *uuid.UUID
	ExemptFromLimits bool
}

// ImportWorkerOpts is a v1 worker row the cutover copies into v2: its id (the v4 its SDK reconnects
// with), what it registered with, and what the row carried that a registration does not set. The
// row is created down, with no process: the reconnecting stream's WORKER_UP brings it up.
type ImportWorkerOpts struct {
	CreateWorkerOpts
	ID        uuid.UUID
	CreatedAt time.Time
	Paused    bool
}

// WorkerLabel is one v2_worker_label row: exactly one of the values is set.
type WorkerLabel struct {
	Key      string  `json:"key"`
	StrValue *string `json:"str_value,omitempty"`
	IntValue *int32  `json:"int_value,omitempty"`
}

// DesiredLabel is a label a task wants of its worker, in the JSON v1 stores for a run's labels
// (sqlcv1.GetDesiredLabelsRow). Comparator is a v2_worker_label_comparator.
type DesiredLabel struct {
	Key        string  `json:"key"`
	StrValue   *string `json:"strValue"`
	IntValue   *int32  `json:"intValue"`
	Required   bool    `json:"required"`
	Weight     int32   `json:"weight"`
	Comparator string  `json:"comparator"`
}

// WorkerSDK is what the worker's SDK says about itself at registration.
type WorkerSDK struct {
	Language        string `json:"language,omitempty"`
	LanguageVersion string `json:"language_version,omitempty"`
	Version         string `json:"version,omitempty"`
	OS              string `json:"os,omitempty"`
}

type Worker struct {
	ID uuid.UUID
	// TopicID is the worker's topic in the log, distinct from its id (the public handle)
	TopicID          uuid.UUID
	Namespace        string
	Name             string
	ProcessID        *uuid.UUID
	DurableProcessID *uuid.UUID
	OperatorID       *uuid.UUID
	Paused           bool
}

// Write (write.go).

// waitNode is a durable task's wait, by the node of its log entry.
type waitNode struct {
	taskID uuid.UUID
	nodeID int64
}

// locks is the rows an op needs locked, and read, before its guard runs.
type locks struct {
	workers []uuid.UUID
	tasks   []uuid.UUID
	// dagSteps are DAG steps whose start may write their run's row
	dagSteps []uuid.UUID
	finals   []uuid.UUID
	durables []uuid.UUID
	waits    []waitNode
}

// lockedRows is what the first round trip read, as the ops accepted so far left it.
type lockedRows struct {
	workers  map[uuid.UUID]*sqlcv2.LockWorkersForWriteRow
	tasks    map[uuid.UUID]*lockedTask
	finals   map[uuid.UUID]bool
	durables map[uuid.UUID]*lockedDurable
	waits    map[waitNode]bool
}

// writeOp is one write of a batch.
type writeOp struct {
	locks locks
	// prepare runs after the locks and before any guard, inside the transaction, for an op that has
	// to read or claim more before it can decide (a round trip of its own). An error fails the write.
	// What it writes commits with the batch even if the op's guard then refuses it, so an op that
	// claims here is written on its own.
	prepare func(ctx context.Context, db sqlcv2.DBTX, s *lockedRows) error
	// guard checks the op against the locked rows and moves them on (transitions.go); an error
	// refuses the op, which then queues nothing. nil always holds.
	guard func(s *lockedRows) error
	// queue queues the op's statements and events; it may read the locked rows
	queue func(s *lockedRows, p *Pipeline, w *wakeup) error
	// read reads the op's own results once the batch has run. Its statements must come after the
	// op's last event: the events are read first.
	read func() error
	// quiet leaves the op's events out of the wake-up: the scheduler's own decisions, which it
	// applies from the write's result, and which no run subscription waits on
	quiet bool

	// err is the guard's verdict, once write has run
	err    error
	events []*AppendedEvent
}

// writeFence is the partition claim a scheduler's write is fenced on.
type writeFence struct {
	grant     Grant
	processID uuid.UUID
}

// writeGroup is the ops of one namespace in a write: they share its tenant, its placement and the
// wake-up it publishes.
type writeGroup struct {
	tenantID uuid.UUID
	place    Placement
	ops      []*writeOp

	locked *lockedRows
}
