package v2

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/hashicorp/golang-lru/v2/expirable"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// The OLAP side of v2 (docs/plans/v2-phase1/05b-olap-core.md). Two tables: v2_olap_run serves the
// run LIST endpoints of the API and v2_olap_event the user events list (olap_events.go); every GET
// reads the core views and the log (olap_read.go, through the ChunkReader of olap_chunks.go). This
// file is the writer: Apply projects one namespace batch of the follower (pkg/scheduling/v2.Follower)
// into the two tables in one pipelined batch, idempotently through the rows' pointers, and the tail
// reader the lists merge with: the namespace's events above the writer's checkpoint, read through the
// cursor index exactly as the follower reads them.

// OLAPRepository is the API's read model of a v2 tenant and the writer that keeps it.
type OLAPRepository interface {
	// Apply projects a namespace's rows, in id order. Idempotent: a row at or below a table row's
	// pointer is a no-op. It is the follower's Apply.
	Apply(ctx context.Context, ns Namespace, rows []EventRow) error
	// Hold is the follower's Hold: the lowest event id of the namespace waiting for its task's
	// TASK_CREATED, zero when none.
	Hold(tenantNamespaceID int64) int64
	// EnsurePartitions creates the OLAP tables' day partitions around today (yesterday through the
	// day after tomorrow) and returns the names of the ones it created.
	EnsurePartitions(ctx context.Context) ([]string, error)
	// MaintainPartitions is the OLAP controller's partition maintenance pass: EnsurePartitions, then
	// the drop of the day partitions of the OLAP tables (run, event and the four aggregates of 5c,
	// a day's together) whose day ended before now minus retention. One pass runs at a time across
	// the controllers; a pass that finds another running returns nothing. It returns what it
	// created and what it dropped.
	MaintainPartitions(ctx context.Context, retention time.Duration) (created, dropped []string, err error)
	// CompactMinuteDeltas folds up to batchSize deltas of each delta table into its aggregate (section
	// 7 of sql/schema/v2.sql; the log lines' of section 8 with them) and returns how many it claimed
	// in all (a caller that compares it with batchSize to go again does so when any queue filled its
	// batch); the OLAP controller's compactor calls it.
	CompactMinuteDeltas(ctx context.Context, batchSize int) (int64, error)
	// SumRunEventMinutes is the status transitions of the tenant's task rows over a window of whole
	// minutes of creation (v2_olap_run_event_minute and its unfolded deltas in one snapshot, without
	// the tail): what the usage metering bills (RunEventCounts.Billable). namespaceIDs nil is every
	// namespace of the tenant; until nil is unbounded.
	SumRunEventMinutes(ctx context.Context, tenantID uuid.UUID, namespaceIDs []int64, since time.Time, until *time.Time) (RunEventCounts, error)
	// SumEventMinutes is the tenant's user events over a window of whole minutes of creation, the same way.
	SumEventMinutes(ctx context.Context, tenantID uuid.UUID, namespaceIDs []int64, since time.Time, until *time.Time) (int64, error)
	// SumStreamBytesMinutes is the tenant's durable stream payload bytes published and delivered over
	// a window of whole minutes (the minutes of the flushes that recorded them).
	SumStreamBytesMinutes(ctx context.Context, tenantID uuid.UUID, namespaceIDs []int64, since time.Time, until *time.Time) (StreamBytes, error)
	// AddStreamBytes adds each tenant's durable stream bytes since the last flush to the current
	// minute of v2_olap_stream_bytes_minute; the stream usage flush calls it.
	AddStreamBytes(ctx context.Context, usage []TenantStreamBytes) error

	// PutLog queues a task's log line for the log writer (section 8 of sql/schema/v2.sql, olap_logs.go):
	// best effort, the line is inserted with the writer's next flush or dropped. ErrNoLogTask when
	// the tenant has no such task.
	PutLog(ctx context.Context, tenantID uuid.UUID, opts PutLogOpts) error
	// ListLogLines is a page of log lines with v1's filters, with the display name of each line's task.
	ListLogLines(ctx context.Context, tenantID uuid.UUID, opts ListLogLinesOpts) ([]*LogLineRow, error)
	// LogPointMetrics is lines per bucket by level over a window.
	LogPointMetrics(ctx context.Context, tenantID uuid.UUID, opts LogPointMetricsOpts) ([]*LogPoint, error)

	// GetRun is a run by id from the core views, nil when there is none. Its input, output and (for a
	// finalized run) additional metadata are read from the log when asked.
	GetRun(ctx context.Context, id uuid.UUID, payloads bool) (*RunRow, error)
	// ReadPayloads fills Input / Output of the rows from the log, by primary key, in one batch.
	ReadPayloads(ctx context.Context, rows []*RunRow, input, output bool) error
	// ListTaskEvents is the task's activity: its topic, replayed over the chunks of its span (one
	// read per chunk, in parallel, through the ChunkReader).
	ListTaskEvents(ctx context.Context, run *RunRow, payloads bool) ([]*TaskEvent, error)
	// ListChildren is the direct children of the parents (a DAG run's tasks, a fan-out's children),
	// oldest first, the tail merged in.
	ListChildren(ctx context.Context, tenantID uuid.UUID, parentIDs []uuid.UUID) ([]*RunRow, error)
	// GetShape is a DAG version's steps and edges.
	GetShape(ctx context.Context, taskVersionID uuid.UUID) ([]*ShapeStep, error)
	// CountChildren is how many children each parent has, from the table (the API's numSpawnedChildren).
	CountChildren(ctx context.Context, tenantID uuid.UUID, parentIDs []uuid.UUID) (map[uuid.UUID]int, error)

	// ListRuns is the runs list with v1's filters: the OLAP rows and the tail merged, newest first,
	// with the total before the page.
	ListRuns(ctx context.Context, tenantID uuid.UUID, opts ListRunsOpts) ([]*RunRow, int64, error)
	// ListRunIDs is the external ids list: every matching root run id, newest first.
	ListRunIDs(ctx context.Context, tenantID uuid.UUID, opts ListRunsOpts) ([]uuid.UUID, error)
	// ListRunsByIDs is the rows of the given ids (the display names endpoint).
	ListRunsByIDs(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]*RunRow, error)
	// StatusCounts is the status metrics over a window.
	StatusCounts(ctx context.Context, tenantID uuid.UUID, opts ListRunsOpts) (map[sqlcv2.V2OlapRunStatus]int64, error)
	// PointMetrics is finished runs per bucket by outcome over a window.
	PointMetrics(ctx context.Context, tenantID uuid.UUID, since, until time.Time, bucket time.Duration) ([]*Point, error)

	// GetEvent is a user event by id (its OLAP row, else the tail), nil when there is none; its
	// header and, when asked, its body come from the log by primary key.
	GetEvent(ctx context.Context, tenantID, id uuid.UUID, payload bool) (*Event, error)
	// ListEvents is the user events list with v1's filters: the event rows and the tail merged,
	// newest first, with the runs each event triggered and the capped total.
	ListEvents(ctx context.Context, tenantID uuid.UUID, opts ListEventsOpts) ([]*Event, int64, error)
	// ListEventKeys is the distinct keys of the tenant's last day of user events.
	ListEventKeys(ctx context.Context, tenantID uuid.UUID) ([]string, error)

	// ListWorkers is the API's worker list from the core worker tables (v2_worker and its children,
	// liveness from v2_process), newest first, with the total before the page.
	ListWorkers(ctx context.Context, tenantID uuid.UUID, opts ListWorkersOpts) ([]*WorkerRow, int64, error)
	// GetWorker is one worker by id alone (the populator learns the tenant from the row), nil when
	// there is none.
	GetWorker(ctx context.Context, id uuid.UUID) (*WorkerRow, error)

	// CreateSpans stores the spans an SDK exported to the engine's OTLP endpoint, and the lookup
	// rows from their runs to the trace (section 9 of sql/schema/v2.sql, olap_traces.go).
	CreateSpans(ctx context.Context, tenantID uuid.UUID, spans []*repository.SpanData) error
	// LookUpTraceID is the trace a run is in: the highest attempt's newest; pgx.ErrNoRows when none.
	LookUpTraceID(ctx context.Context, tenantID, runID uuid.UUID) ([]byte, error)
	// ListSpansByTraceID is a page of a trace's spans by start time, as the API renders them.
	ListSpansByTraceID(ctx context.Context, tenantID uuid.UUID, traceID []byte, offset, limit int64) (*repository.ListSpansResult, error)
	// ListFailedRuns is the runs that are not a DAG's step and ended FAILED in (after, through], newest
	// first, with their display names: the failure alerts.
	ListFailedRuns(ctx context.Context, tenantID uuid.UUID, after, through time.Time, limit int) ([]*RunRow, error)
	// CountQueuedByQueue is how many runs wait in each queue of the tenant (the queue metrics).
	CountQueuedByQueue(ctx context.Context, tenantID uuid.UUID) (map[string]int64, error)
}

// ListWorkersOpts are v1's worker list filters (ListWorkersOpts in pkg/repository).
type ListWorkersOpts struct {
	// Statuses is ACTIVE / INACTIVE / PAUSED as the API spells them; PAUSED matches no v2 worker
	Statuses []string
	// LabelKeys and LabelValues pair up: a worker matches when it carries every pair
	LabelKeys, LabelValues []string
	IncludeOperators       bool
	Limit, Offset          int64
}

// WorkerRow is one worker as the API reads it.
type WorkerRow struct {
	ID         uuid.UUID
	TenantID   uuid.UUID
	Namespace  string
	Name       string
	CreatedAt  time.Time
	UpdatedAt  time.Time
	ProcessID  *uuid.UUID
	OperatorID *uuid.UUID
	// Active is UP on a live dispatcher process (v1's ACTIVE; everything else is INACTIVE)
	Active bool
	// Paused: the worker is assigned nothing more (v2_worker.is_paused; v1's PAUSED while active)
	Paused bool
	SDK    WorkerSDK
	// Actions is the worker's action ids, sorted
	Actions []string
	Labels  []WorkerLabelRow
	// Slots is max_units by slot type; the units in use are the scheduler's in-memory state and are
	// not reported
	Slots map[string]int32
}

// WorkerLabelRow is one v2_worker_label row as the list folds it in.
type WorkerLabelRow struct {
	Key       string    `json:"key"`
	StrValue  *string   `json:"str_value"`
	IntValue  *int32    `json:"int_value"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// RunRow is one run as the API reads it: an OLAP row, a core view row or a tail projection. The
// columns of v2_olap_run come first; the display name, root, attempt and error after them are what a
// listed row shows beyond its columns, joined from the version row and the task's lifecycle headers
// in the log (fill) or carried by the core view row and the tail's TASK_CREATED header.
type RunRow struct {
	ID                uuid.UUID
	TenantID          uuid.UUID
	TenantNamespaceID int64
	TaskVersionID     uuid.UUID
	// IsDAG: a DAG run (the version has a DAG shape); IsDurable: the API's isDurable
	IsDAG     bool
	IsDurable bool
	// IsStep is a DAG's step: a run of a step definition under its DAG run. The metrics count the
	// rows that are not (a DAG of n steps counts 1, as in v1; section 7 of sql/schema/v2.sql)
	IsStep bool
	// IsRoot is a root of the spawn tree (root_task_id = id in the header): what the default run
	// list shows; a DAG's steps are not roots
	IsRoot            bool
	Status            sqlcv2.V2OlapRunStatus
	ParentTaskID      *uuid.UUID
	WorkerID          *uuid.UUID
	TriggeringEventID *uuid.UUID
	IdempotencyKey    *string
	CreatedEventID    int64
	FinalizedEventID  *int64
	LastEventID       int64
	// CreatedChunkID holds the TASK_CREATED event, FinalizedChunkID the final event (nil while the
	// run is live); the run's events lie in the consecutive chunks between the two
	CreatedChunkID   int64
	FinalizedChunkID *int64
	// Chunks is the row's chunk list when it is known: the core view's ranges, the chunks the tail
	// saw, or the retained span resolved for an OLAP row (resolveChunks); nil until then
	Chunks []int64

	AdditionalMetadata []byte
	StartedAt          *time.Time
	FinishedAt         *time.Time

	// Namespace is the core view row's; empty on an OLAP row (the namespace is the tenant_namespace_id's)
	Namespace  string
	RootTaskID uuid.UUID
	// DisplayName is the version's name: the workflow's for a DAG run or a standalone task, the
	// "<dag>/<step>" of a step version. APIDisplayName is what the API shows.
	DisplayName string
	// TaskName is the task's name as the SDKs know it (v1's step readable id): the key of the run's
	// result and of the task's TASK_COMPLETED body; empty for a DAG run
	TaskName string
	// ActionID is the version's action id; empty for a DAG run
	ActionID     string
	RetryCount   int32
	ErrorMessage *string
	// Input and Output are filled by ReadPayloads (nil otherwise)
	Input, Output []byte

	// joined says the fields above came with the row (a core view row, a tail projection) and the
	// log need not be read for them
	joined bool
}

// CreatedAt is the creation time the UUIDv7 carries.
func (r *RunRow) CreatedAt() time.Time { return uuidv7Time(r.ID) }

// setVersion sets what the row shows of its version: the display name, and the task's name and
// action until setAction reads the run's own.
func (r *RunRow) setVersion(v *TaskVersionInfo) {
	r.DisplayName = v.Name
	r.setAction(v.ActionID)
}

// setAction sets the task's name and action from an action id: the run's own (TASK_CREATED, which a
// re-registration of the version cannot change) when the header was read, the version's before. The
// DAG orchestrator's action makes the row a DAG run (the version row can be gone).
func (r *RunRow) setAction(actionID string) {
	if actionID == "" {
		return
	}

	if repository.IsDAGOrchestratorActionId(actionID) {
		r.IsDAG, r.TaskName, r.ActionID = true, "", ""
		return
	}

	r.TaskName, r.ActionID = TaskName(r.DisplayName, actionID), actionID
}

// WorkflowName is the name of the run's workflow: the DAG's for a step (whose version is named
// "<dag>/<step>"), the version's otherwise.
func (r *RunRow) WorkflowName() string {
	if r.TaskName != "" {
		if name, ok := strings.CutSuffix(r.DisplayName, "/"+r.TaskName); ok {
			return name
		}
	}

	return r.DisplayName
}

// APIDisplayName is the display name as v1 shows a run: "<name>-<created at, unix ms>", the name a
// task's (v1's step readable id) or a DAG run's workflow's. The SDKs' test helpers find a task by it.
func (r *RunRow) APIDisplayName() string {
	name := r.TaskName

	if name == "" {
		name = r.DisplayName
	}

	return fmt.Sprintf("%s-%d", name, r.CreatedAt().UnixMilli())
}

// unwrapOutput is a task's output as the worker returned it: the dispatcher stores a TASK_COMPLETED
// body as {name: output} (output.go); a DAG run's body is its result, {step: output} by step, and
// is kept.
func (r *RunRow) unwrapOutput(body []byte) []byte {
	if r.IsDAG {
		return body
	}

	return UnwrapOutput(body, r.TaskName, r.DisplayName)
}

// RollupDAGStatus sets a live DAG run's status as v1 rolls it up from its steps: QUEUED while every
// step created so far is queued and none has run (or none is yet), EVICTED when every step is (v1
// marks the DAG evicted when all its tasks are), RUNNING otherwise (v1 keeps the status it had when
// every task is queued, so steps all waiting on a retry leave it RUNNING). A finalized run keeps its
// final status. The DAG run's own lifecycle (the operator takes and starts the orchestrator at once,
// and may evict it) says nothing of its progress: a DAG whose first step waits on a condition is
// QUEUED, as on v1.
func RollupDAGStatus(run *RunRow, steps []*RunRow) {
	if !run.IsDAG {
		return
	}

	switch run.Status {
	case sqlcv2.V2OlapRunStatusCOMPLETED, sqlcv2.V2OlapRunStatusFAILED, sqlcv2.V2OlapRunStatusCANCELLED:
		return
	case sqlcv2.V2OlapRunStatusQUEUED, sqlcv2.V2OlapRunStatusRUNNING, sqlcv2.V2OlapRunStatusEVICTED:
	}

	run.Status = sqlcv2.V2OlapRunStatusQUEUED
	evicted := len(steps) > 0

	for _, step := range steps {
		evicted = evicted && step.Status == sqlcv2.V2OlapRunStatusEVICTED

		if step.Status != sqlcv2.V2OlapRunStatusQUEUED || step.StartedAt != nil || step.RetryCount > 0 {
			run.Status = sqlcv2.V2OlapRunStatusRUNNING
		}
	}

	if evicted {
		run.Status = sqlcv2.V2OlapRunStatusEVICTED
	}
}

// TaskEvent is one event of a task's activity, from its topic.
type TaskEvent struct {
	ID         int64
	TaskID     uuid.UUID
	Kind       EventKind
	Timestamp  time.Time
	Attempt    *int32
	WorkerID   *uuid.UUID
	Error      *string
	Message    string
	Output     []byte
	ChunkID    int64
	InsertedAt time.Time
	// Retrying: a TASK_REQUEUED that is a retry (RequeueRetry), shown as v1's RETRYING after the
	// attempt's FAILED
	Retrying bool
}

// ShapeStep is one step of a DAG version with the steps it depends on.
type ShapeStep struct {
	TaskVersionID uuid.UUID
	ReadableID    string
	Name          string
	ParentIDs     []uuid.UUID
}

// Point is one bucket of the point metrics.
type Point struct {
	Time      time.Time
	Succeeded int64
	Failed    int64
}

// Event is one user event as the API reads it: an OLAP row (the search columns and the locator of
// its USER_EVENT_RECEIVED row in the log, LogID in ChunkID) or a tail projection; the webhook name
// and the scope are the header's and are read from the log (readEventHeaders).
type Event struct {
	ID                    uuid.UUID
	TenantID              uuid.UUID
	TenantNamespaceID     int64
	Key                   string
	LogID                 int64
	ChunkID               int64
	AdditionalMetadata    []byte
	TriggeringWebhookName *string
	Scope                 *string
	// Payload is the body, filled when asked
	Payload []byte
	// Runs are the runs the event triggered (id and status), from the run table and the tail
	Runs []TriggeredRun

	// header says the header's fields (the webhook name, the scope) are on the event: a tail
	// projection has them, an OLAP row reads them
	header bool
}

func (e *Event) SeenAt() time.Time { return uuidv7Time(e.ID) }

type TriggeredRun struct {
	ID     uuid.UUID
	Status sqlcv2.V2OlapRunStatus
}

// ListRunsOpts are v1's run list filters (pkg/repository.ListWorkflowRunOpts / ListTaskRunOpts).
type ListRunsOpts struct {
	Since time.Time
	Until *time.Time
	// OnlyTasks lists every non-DAG row; otherwise the roots (standalone tasks, spawned children, DAGs)
	OnlyTasks         bool
	Statuses          []sqlcv2.V2OlapRunStatus
	TaskVersionIDs    []uuid.UUID
	WorkerID          *uuid.UUID
	ParentTaskID      *uuid.UUID
	TriggeringEventID *uuid.UUID
	IdempotencyKeys   []string
	// AdditionalMetadata is the key:value pairs; Any makes them an OR (v1's default past one pair)
	AdditionalMetadata    map[string]string
	AdditionalMetadataAny bool
	Limit, Offset         int64
	// IncludeTotal asks for the count of the whole window (the API's include_num_pages): a second,
	// index-only statement, skipped otherwise
	IncludeTotal bool
	// Mechanic is how the tail is merged (05b-olap-core.md): the Go merge unless a caller asks for
	// the rolled-back apply, which the measurements of 2026-12-11 ruled out for the API
	Mechanic ListMechanic
}

// ListMechanic is how a list merges the tail: in Go over the table's rows (B, the default: 3 ms at a
// 1k-event tail over 1M rows, no write) or by applying it in a rolled-back transaction (A: 63 ms at
// the same tail, a dead tuple per event, an xid per read, row locks that deadlocked with the writer
// in the measurement; kept for the record and for a caller that wants to reproduce it).
type ListMechanic int

const (
	ListMechanicMerge ListMechanic = iota
	ListMechanicApply
)

// readApplyMax bounds the tail a list applies when asked to; a deeper tail is merged in Go.
const readApplyMax = 2000

// ListEventsOpts are v1's event list filters (sqlcv1.ListEventsParams).
type ListEventsOpts struct {
	Since    time.Time
	Until    *time.Time
	Keys     []string
	EventIDs []uuid.UUID
	// AdditionalMetadata is the key:value pairs, every one of which must match
	AdditionalMetadata map[string]string
	// RunTaskVersionIDs and RunStatuses keep the events one of whose triggered runs matches the
	// workflow filter and one of whose runs matches the status filter (two independent filters, as v1)
	RunTaskVersionIDs []uuid.UUID
	RunStatuses       []sqlcv2.V2OlapRunStatus
	Limit, Offset     int64
	Payloads          bool
}

const (
	// pendingGrace is how long a lifecycle event of a task without a row waits for its TASK_CREATED:
	// the hole re-read brings a late one within seconds; past the grace the task predates this
	// writer's start and the event is dropped, as v1 drops an event whose task meta is gone
	pendingGrace = 30 * time.Second
	// versionCacheSize bounds the versions remembered for the tasks created under them; an entry is
	// re-read after versionCacheTTL, which bounds how long a registration that rewrote the version row
	// in place (is_durable, the DAG shape) is projected from the row as it was
	versionCacheSize = 10_000
	versionCacheTTL  = time.Minute
	// retainedTTL is how long a batch trusts the run table's first retained day it last read; a
	// day dropped meanwhile fails the batches of that long with 23514 (or of a detach's pending
	// phase, during which the partition is still listed), and the next read sees it
	retainedTTL = 30 * time.Second
	// tailPage is one read of a namespace's tail; a chunk is read page after page to its end. tailMax
	// bounds the whole tail a list folds in: the tail is the writer's lag (wake-ups plus a 1 s
	// backstop, checkpointed every tick), and past this the list is refused rather than served short.
	tailPage = 10_000
	tailMax  = 200_000
)

// pendingTask holds the lifecycle events of a task whose TASK_CREATED has not been projected yet.
type pendingTask struct {
	rows  []EventRow
	since time.Time
}

type olapRepository struct {
	*sharedRepository
	configs    ConfigRepository
	partitions *PartitionCache
	// chunkParallelism is how many chunks a log read fans out to at once (eachChunk)
	chunkParallelism int

	versions *lru.Cache[uuid.UUID, *TaskVersionInfo]

	mu      sync.Mutex
	pending map[int64]map[uuid.UUID]*pendingTask
	// retainedFrom is the first day the run table has a partition for (GetOLAPRunRetainedFrom),
	// re-read after retainedTTL: a batch skips the events of runs created before it (a dropped day)
	retainedFrom   time.Time
	retainedReadAt time.Time
	// the trace tables' first retained days (traceRetained), likewise
	spanRetainedFrom    time.Time
	lookupRetainedFrom  time.Time
	traceRetainedReadAt time.Time

	offloadedOnce sync.Once

	// logs is the log writer and logTargets the tasks it resolved (olap_logs.go)
	logs       *logWriter
	logTargets *expirable.LRU[logTargetKey, logTarget]

	// observers is what Apply reports beyond the tables: the engine spans and the tenant metrics;
	// times is what they remember of the attempts across batches (nil when both are off)
	observers olapObservers
	times     *spanTimes
}

func newOLAPRepository(shared *sharedRepository, configs ConfigRepository, partitions *PartitionCache, chunkParallelism int, observers olapObservers) OLAPRepository {
	versions, _ := lru.New[uuid.UUID, *TaskVersionInfo](versionCacheSize)

	if chunkParallelism <= 0 {
		chunkParallelism = defaultChunkParallelism
	}

	r := &olapRepository{sharedRepository: shared, configs: configs, partitions: partitions, chunkParallelism: chunkParallelism, versions: versions, pending: make(map[int64]map[uuid.UUID]*pendingTask), logTargets: newLogTargets(), observers: observers}
	r.logs = newLogWriter(r)

	if observers.traces || observers.metrics != nil {
		r.times = newSpanTimes()
	}

	return r
}

// Status of each lifecycle kind. An evicted durable task reads EVICTED until its restore's
// TASK_REQUEUED, counted apart from QUEUED and RUNNING as v1 counts it; the API tells its clients
// RUNNING with isEvicted.
var lifecycleStatus = map[EventKind]sqlcv2.V2OlapRunStatus{
	EventKindTaskAssigned:  sqlcv2.V2OlapRunStatusRUNNING,
	EventKindTaskStarted:   sqlcv2.V2OlapRunStatusRUNNING,
	EventKindTaskEvicted:   sqlcv2.V2OlapRunStatusEVICTED,
	EventKindTaskCompleted: sqlcv2.V2OlapRunStatusCOMPLETED,
	EventKindTaskFailed:    sqlcv2.V2OlapRunStatusFAILED,
	EventKindTaskCancelled: sqlcv2.V2OlapRunStatusCANCELLED,
	EventKindTaskSkipped:   sqlcv2.V2OlapRunStatusCOMPLETED,
	EventKindTaskRequeued:  sqlcv2.V2OlapRunStatusQUEUED,
}

// Apply projects one namespace batch: the task creations and the user events as inserts, the
// lifecycle events as guarded updates, all in one pipelined batch (one round trip, one implicit
// transaction). A lifecycle event of a task that has no row and is not created in this batch waits
// in pending.
func (r *olapRepository) Apply(ctx context.Context, ns Namespace, rows []EventRow) error {
	p := NewPipeline()
	sb := r.newSpanBatch(ns)

	if err := r.queueBatch(ctx, r.pool, p, ns, rows, true, sb); err != nil {
		return err
	}

	if err := p.Send(ctx, r.pool); err != nil {
		return err
	}

	if err := p.Close(); err != nil {
		return err
	}

	// the engine spans and the tenant metrics of what was applied, after the batch and outside it
	r.observe(ctx, sb)

	return nil
}

// queueBatch queues the statements that project one namespace batch onto p. With hold, a lifecycle
// event of a task that has no row (looked up through db) waits in pending for its TASK_CREATED, as the
// writer needs; without it (a read applying the tail in its own transaction, 05b-olap-core.md
// mechanic A) such an event is queued anyway and its guarded update matches nothing. sb, when not nil,
// collects what the observers need of the batch (olap_traces.go).
func (r *olapRepository) queueBatch(ctx context.Context, db sqlcv2.DBTX, p *Pipeline, ns Namespace, rows []EventRow, hold bool, sb *spanBatch) error {
	var (
		created   []EventRow
		lifecycle []EventRow
		events    []EventRow
	)

	for _, row := range rows {
		if row.Kind == EventKindTaskCreated {
			created = append(created, row)
		} else if row.Kind == EventKindUserEventReceived {
			events = append(events, row)
		} else if _, ok := lifecycleStatus[row.Kind]; ok {
			lifecycle = append(lifecycle, row)
		}
	}

	// the pending events of this namespace whose task is created in this batch ride along; the
	// expired ones are dropped
	if hold {
		lifecycle = append(r.takePending(ns.ID, created), lifecycle...)
	}

	if len(created) == 0 && len(lifecycle) == 0 && len(events) == 0 {
		return nil
	}

	// the events of runs and user events created before the run table's first retained day are
	// of a day retention dropped (a long outage, a retention cut): skipped, as v1 skips an input
	// past its retention; an insert would find no partition and fail every batch from here on
	retainedFrom, err := r.retained(ctx, db)

	if err != nil {
		return err
	}

	if !retainedFrom.IsZero() {
		expired := func(row EventRow) bool { return uuidv7Time(row.TopicID).Before(retainedFrom) }
		n := len(created) + len(lifecycle) + len(events)
		created = slices.DeleteFunc(created, expired)
		lifecycle = slices.DeleteFunc(lifecycle, expired)
		events = slices.DeleteFunc(events, expired)

		if skipped := n - len(created) - len(lifecycle) - len(events); skipped > 0 {
			r.l.Warn().Int("events", skipped).Time("retained_from", retainedFrom).Int64("tenant_namespace_id", ns.ID).Msg("v2 olap: skipping events of runs created before the OLAP tables' first retained day")
		}
	}

	// the user events: one insert each, the row's key the insert's conflict (a replay)
	for _, row := range events {
		var h UserEventHeader

		if err := json.Unmarshal(row.Header, &h); err != nil {
			return fmt.Errorf("event %d: bad USER_EVENT_RECEIVED header: %w", row.ID, err)
		}

		r.queries.InsertOLAPEvent(ctx, p.DB(), []sqlcv2.InsertOLAPEventParams{{
			TenantID:           ns.TenantID,
			TenantNamespaceID:  ns.ID,
			EventID:            row.ID,
			ChunkID:            row.ChunkID,
			ID:                 row.TopicID,
			Key:                h.Key,
			Scope:              pgtype.Text{String: derefString(h.Scope), Valid: h.Scope != nil},
			AdditionalMetadata: h.AdditionalMetadata,
		}})

		sb.addEvent(row.TopicID, &h)
	}

	headers := make(map[int64]*TaskCreatedHeader, len(created))
	versionIDs := make([]uuid.UUID, 0, len(created))
	inBatch := make(map[uuid.UUID]bool, len(created))

	for _, row := range created {
		var h TaskCreatedHeader

		if err := json.Unmarshal(row.Header, &h); err != nil {
			return fmt.Errorf("event %d: bad TASK_CREATED header: %w", row.ID, err)
		}

		headers[row.ID] = &h
		inBatch[row.TopicID] = true

		if !slices.Contains(versionIDs, h.TaskVersionID) {
			versionIDs = append(versionIDs, h.TaskVersionID)
		}
	}

	versions, err := r.describeVersions(ctx, db, versionIDs)

	if err != nil {
		return err
	}

	// which tasks of the lifecycle events exist already
	var lookup []uuid.UUID

	for _, row := range lifecycle {
		if !inBatch[row.TopicID] && !slices.Contains(lookup, row.TopicID) {
			lookup = append(lookup, row.TopicID)
		}
	}

	known := make(map[uuid.UUID]bool, len(lookup))

	if hold && len(lookup) > 0 {
		ids, err := r.queries.ListExistingOLAPRuns(ctx, db, lookup)

		if err != nil {
			return fmt.Errorf("could not look up the batch's tasks: %w", err)
		}

		for _, id := range ids {
			known[id] = true
		}
	}

	// queueCreated is a TASK_CREATED's insert (or, for a topic that has a row, the restart of a
	// durable replay); queued below in id order with the lifecycle events
	queueCreated := func(row EventRow) {
		h := headers[row.ID]
		v, ok := versions[h.TaskVersionID]

		if !ok {
			// the version row is gone: project what the header says, under the id as the name
			v = &TaskVersionInfo{ID: h.TaskVersionID, Name: h.TaskVersionID.String()}
		}

		var trigger *uuid.UUID

		if h.Trigger != nil {
			trigger = &h.Trigger.EventID
		}

		sb.addCreated(row, h, v)

		r.queries.InsertOLAPRun(ctx, p.DB(), []sqlcv2.InsertOLAPRunParams{{
			TenantID:           ns.TenantID,
			TenantNamespaceID:  ns.ID,
			EventID:            row.ID,
			ChunkID:            row.ChunkID,
			ID:                 row.TopicID,
			TaskVersionID:      h.TaskVersionID,
			IsDag:              v.IsDAG,
			IsStep:             h.isStep(),
			IsDurable:          v.IsDurable,
			IsRoot:             h.RootTaskID == row.TopicID,
			ParentTaskID:       h.ParentTaskID,
			TriggeringEventID:  trigger,
			IdempotencyKey:     nullTextPtr(h.IdempotencyKey),
			AdditionalMetadata: h.AdditionalMetadata,
		}})
	}

	// the held events of tasks whose creation this writer will never see (it predates the writer, or
	// the hole re-read has not brought it within the grace): their rows come from the core views
	var expired []EventRow

	if hold {
		expired = r.takeExpired(ns.ID)
	}

	for _, row := range expired {
		run, err := r.GetRun(ctx, row.TopicID, false)

		if err != nil {
			return err
		}

		if run == nil {
			r.l.Warn().Str("task_id", row.TopicID.String()).Msg("v2 olap: dropping a lifecycle event of a task that is in neither the OLAP table nor the core views")
			continue
		}

		if !retainedFrom.IsZero() && run.CreatedAt().Before(retainedFrom) {
			continue
		}

		if !inBatch[row.TopicID] {
			inBatch[row.TopicID] = true
			r.queries.InsertOLAPRun(ctx, p.DB(), []sqlcv2.InsertOLAPRunParams{{
				TenantID:           run.TenantID,
				TenantNamespaceID:  run.TenantNamespaceID,
				EventID:            run.CreatedEventID,
				ChunkID:            run.CreatedChunkID,
				ID:                 run.ID,
				TaskVersionID:      run.TaskVersionID,
				IsDag:              run.IsDAG,
				IsStep:             run.IsStep,
				IsDurable:          run.IsDurable,
				IsRoot:             run.IsRoot,
				ParentTaskID:       run.ParentTaskID,
				TriggeringEventID:  run.TriggeringEventID,
				IdempotencyKey:     nullTextPtr(run.IdempotencyKey),
				AdditionalMetadata: run.AdditionalMetadata,
			}})
		}

		lifecycle = append(lifecycle, row)
	}

	// in id order, the creations among the lifecycle events: a task's events apply in the order
	// they were written, and a durable replay's second TASK_CREATED on a topic (which restarts the
	// row) after the previous generation's final rather than before it
	ordered := make([]EventRow, 0, len(created)+len(lifecycle))
	ordered = append(append(ordered, created...), lifecycle...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })

	for _, row := range ordered {
		if row.Kind == EventKindTaskCreated {
			queueCreated(row)
			continue
		}

		if hold && !inBatch[row.TopicID] && !known[row.TopicID] {
			r.hold(ns.ID, row)
			continue
		}

		if err := r.queueLifecycle(ctx, p, row, sb); err != nil {
			return err
		}
	}

	return nil
}

// queueLifecycle queues the guarded update one lifecycle event is (an if chain: a switch on the kind
// would have to name every event kind, and only six kinds have an update).
func (r *olapRepository) queueLifecycle(ctx context.Context, p *Pipeline, row EventRow, sb *spanBatch) error {
	if row.Kind == EventKindTaskAssigned {
		var h TaskAssignedHeader

		if err := json.Unmarshal(row.Header, &h); err != nil {
			return fmt.Errorf("event %d: bad TASK_ASSIGNED header: %w", row.ID, err)
		}

		sb.addAssigned(row, &h)

		r.queries.UpdateOLAPRunAssigned(ctx, p.DB(), []sqlcv2.UpdateOLAPRunAssignedParams{{
			WorkerID: h.WorkerID,
			EventID:  row.ID,
			ID:       row.TopicID,
		}})

		return nil
	}

	if row.Kind == EventKindTaskStarted {
		var h ReportHeader

		if err := json.Unmarshal(row.Header, &h); err != nil {
			return fmt.Errorf("event %d: bad TASK_STARTED header: %w", row.ID, err)
		}

		sb.addStarted(row, &h)

		r.queries.UpdateOLAPRunStarted(ctx, p.DB(), []sqlcv2.UpdateOLAPRunStartedParams{{
			EventID: row.ID,
			At:      pgtype.Timestamptz{Time: reportTime(h.At, row.InsertedAt), Valid: true},
			ID:      row.TopicID,
		}})

		return nil
	}

	if row.Kind == EventKindTaskRequeued {
		if sb != nil {
			var h TaskRequeuedHeader

			if err := json.Unmarshal(row.Header, &h); err != nil {
				return fmt.Errorf("event %d: bad TASK_REQUEUED header: %w", row.ID, err)
			}

			sb.addRequeued(row, &h)
		}

		r.queries.UpdateOLAPRunRequeued(ctx, p.DB(), []sqlcv2.UpdateOLAPRunRequeuedParams{{
			EventID: row.ID,
			ID:      row.TopicID,
		}})

		return nil
	}

	if row.Kind == EventKindTaskEvicted {
		r.queries.UpdateOLAPRunEvicted(ctx, p.DB(), []sqlcv2.UpdateOLAPRunEvictedParams{{
			EventID: row.ID,
			ID:      row.TopicID,
		}})

		return nil
	}

	if row.Kind == EventKindTaskCompleted || row.Kind == EventKindTaskFailed || row.Kind == EventKindTaskCancelled || row.Kind == EventKindTaskSkipped {
		var h ReportHeader

		if err := json.Unmarshal(row.Header, &h); err != nil {
			return fmt.Errorf("event %d: bad final header: %w", row.ID, err)
		}

		sb.addFinal(row, &h)

		r.queries.UpdateOLAPRunFinal(ctx, p.DB(), []sqlcv2.UpdateOLAPRunFinalParams{{
			Status:  lifecycleStatus[row.Kind],
			At:      pgtype.Timestamptz{Time: reportTime(h.At, row.InsertedAt), Valid: true},
			EventID: row.ID,
			ChunkID: row.ChunkID,
			ID:      row.TopicID,
		}})
	}

	return nil
}

// hold keeps a lifecycle event whose task has no row yet.
func (r *olapRepository) hold(tenantNamespaceID int64, row EventRow) {
	r.mu.Lock()
	defer r.mu.Unlock()

	byTask, ok := r.pending[tenantNamespaceID]

	if !ok {
		byTask = make(map[uuid.UUID]*pendingTask)
		r.pending[tenantNamespaceID] = byTask
	}

	pt, ok := byTask[row.TopicID]

	if !ok {
		pt = &pendingTask{since: time.Now()}
		byTask[row.TopicID] = pt
	}

	pt.rows = append(pt.rows, row)
}

// takePending returns the held events of the tasks created in this batch and drops the ones past
// the grace.
func (r *olapRepository) takePending(tenantNamespaceID int64, created []EventRow) []EventRow {
	r.mu.Lock()
	defer r.mu.Unlock()

	byTask, ok := r.pending[tenantNamespaceID]

	if !ok {
		return nil
	}

	var out []EventRow

	for _, row := range created {
		if pt, ok := byTask[row.TopicID]; ok {
			out = append(out, pt.rows...)
			delete(byTask, row.TopicID)
		}
	}

	if len(byTask) == 0 {
		delete(r.pending, tenantNamespaceID)
	}

	return out
}

// takeExpired returns the held events whose task's creation has not arrived within the grace: the
// caller projects them from the core views (the row exists there whether the task predates the
// writer or its creation is late).
func (r *olapRepository) takeExpired(tenantNamespaceID int64) []EventRow {
	r.mu.Lock()
	defer r.mu.Unlock()

	var out []EventRow

	for id, pt := range r.pending[tenantNamespaceID] {
		if time.Since(pt.since) > pendingGrace {
			out = append(out, pt.rows...)
			delete(r.pending[tenantNamespaceID], id)
		}
	}

	if len(r.pending[tenantNamespaceID]) == 0 {
		delete(r.pending, tenantNamespaceID)
	}

	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })

	return out
}

// Hold is the lowest held event id of the namespace within the grace. An event past the grace no
// longer holds the checkpoint (a quiet namespace gets no Apply to resolve it through; the next Apply
// projects it from the core views, see takeExpired).
func (r *olapRepository) Hold(tenantNamespaceID int64) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()

	var hold int64

	for _, pt := range r.pending[tenantNamespaceID] {
		if time.Since(pt.since) > pendingGrace {
			continue
		}

		for _, row := range pt.rows {
			if hold == 0 || row.ID < hold {
				hold = row.ID
			}
		}
	}

	return hold
}

// describeVersions is DescribeVersions through the cache, on db (a read inside a list's transaction
// must not take a second pooled connection).
func (r *olapRepository) describeVersions(ctx context.Context, db sqlcv2.DBTX, ids []uuid.UUID) (map[uuid.UUID]*TaskVersionInfo, error) {
	out := make(map[uuid.UUID]*TaskVersionInfo, len(ids))
	var miss []uuid.UUID

	for _, id := range ids {
		if v, ok := r.versions.Get(id); ok && time.Since(v.readAt) < versionCacheTTL {
			out[id] = v
		} else {
			miss = append(miss, id)
		}
	}

	if len(miss) == 0 {
		return out, nil
	}

	rows, err := r.queries.ListTaskVersionsByIDs(ctx, db, miss)

	if err != nil {
		return nil, fmt.Errorf("could not describe task versions: %w", err)
	}

	for _, row := range rows {
		v := taskVersionInfoOf(row)
		v.readAt = time.Now()
		r.versions.Add(v.ID, v)
		out[v.ID] = v
	}

	return out, nil
}

// tailTopic is what the tail says about one task: its creation (when created in the tail) and the
// state its latest lifecycle event leaves it in.
type tailTopic struct {
	created *RunRow
	lastID  int64
	status  *sqlcv2.V2OlapRunStatus
	// worker is the worker the latest assignment or requeue leaves on the task; workerSet says one did
	worker     *uuid.UUID
	workerSet  bool
	attempt    *int32
	started    *time.Time
	finish     *time.Time
	err        *string
	finalID    *int64
	finalChunk *int64
	chunks     []int64
}

// tail is a namespace's events above the OLAP writer's checkpoint, projected in memory: the task
// topics, and the user events as the rows the writer would insert.
type tail struct {
	ns     Namespace
	cursor int64
	// rows is the tail itself, in id order
	rows   []EventRow
	topics map[uuid.UUID]*tailTopic
	events map[uuid.UUID]*Event
}

// ids is every task topic the tail touches.
func (t *tail) ids() []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(t.topics))

	for id := range t.topics {
		ids = append(ids, id)
	}

	return ids
}

// readTail reads the namespace's events above its OLAP cursor inside tx (the same snapshot as the
// OLAP reads that follow) and projects them: the cursor, the chunks that may hold anything above it,
// then one cursor read per chunk, merged by id.
func (r *olapRepository) readTail(ctx context.Context, tx pgx.Tx, ns Namespace) (*tail, error) {
	cursor, err := r.queries.GetOLAPCursor(ctx, tx, sqlcv2.GetOLAPCursorParams{TenantID: ns.TenantID, Namespace: ns.Namespace})

	if err != nil {
		return nil, fmt.Errorf("could not read the OLAP cursor of %s: %w", ns.Namespace, err)
	}

	chunks, err := r.queries.ListRetainedChunksFrom(ctx, tx, sqlcv2.ListRetainedChunksFromParams{PartitionID: ns.PartitionID, AfterID: cursor})

	if err != nil {
		return nil, fmt.Errorf("could not list the chunks of partition %d: %w", ns.PartitionID, err)
	}

	t := &tail{ns: ns, cursor: cursor, topics: make(map[uuid.UUID]*tailTopic), events: make(map[uuid.UUID]*Event)}

	if len(chunks) == 0 {
		return t, nil
	}

	// every chunk is read to its end, a page at a time (a page per chunk per round trip); a tail
	// deeper than tailMax is refused rather than served short (the writer is that far behind)
	after := make(map[int64]int64, len(chunks))
	live := slices.Clone(chunks)
	var rows []EventRow

	for _, c := range chunks {
		after[c] = cursor
	}

	for len(live) > 0 {
		p := NewPipeline()
		results := make([]*sqlcv2.ReadNewNamespaceEventsBatchResults, len(live))

		for i, chunkID := range live {
			results[i] = r.queries.ReadNewNamespaceEvents(ctx, p.Chunk(chunkID), []sqlcv2.ReadNewNamespaceEventsParams{{TenantNamespaceID: ns.ID, AfterID: after[chunkID], Page: tailPage}})
		}

		if err := p.Send(ctx, tx); err != nil {
			return nil, err
		}

		var readErr error
		var next []int64

		for i, res := range results {
			chunkID := live[i]

			res.Query(func(_ int, items []*sqlcv2.ReadNewNamespaceEventsRow, err error) {
				if err != nil {
					if readErr == nil {
						readErr = err
					}

					return
				}

				for _, it := range items {
					rows = append(rows, eventRowOf(it.ID, it.TenantNamespaceID, it.TopicID, it.Kind, it.InsertedAt.Time, it.Header, chunkID))
					after[chunkID] = it.ID
				}

				if len(items) >= tailPage {
					next = append(next, chunkID)
				}
			})
		}

		if err := p.Close(); err != nil {
			return nil, err
		}

		if readErr != nil {
			return nil, readErr
		}

		if len(rows) > tailMax {
			return nil, fmt.Errorf("the OLAP writer is more than %d events behind on namespace %d: the list cannot be served until it catches up", tailMax, ns.ID)
		}

		live = next
	}

	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	t.rows = rows

	if err := r.project(ctx, tx, t, rows); err != nil {
		return nil, err
	}

	return t, nil
}

// project applies the tail's rows to the in-memory projection, in id order.
func (r *olapRepository) project(ctx context.Context, db sqlcv2.DBTX, t *tail, rows []EventRow) error {
	var versionIDs []uuid.UUID
	created := make(map[int64]*TaskCreatedHeader)

	// what the writer skips, the tail leaves out too: the events of runs and user events created
	// before the run table's first retained day (a log reaching back past a dropped day)
	retainedFrom, err := r.retained(ctx, db)

	if err != nil {
		return err
	}

	if !retainedFrom.IsZero() {
		rows = slices.DeleteFunc(slices.Clone(rows), func(row EventRow) bool { return uuidv7Time(row.TopicID).Before(retainedFrom) })
	}

	for _, row := range rows {
		if row.Kind != EventKindTaskCreated {
			continue
		}

		var h TaskCreatedHeader

		if err := json.Unmarshal(row.Header, &h); err != nil {
			return fmt.Errorf("event %d: bad TASK_CREATED header: %w", row.ID, err)
		}

		created[row.ID] = &h

		if !slices.Contains(versionIDs, h.TaskVersionID) {
			versionIDs = append(versionIDs, h.TaskVersionID)
		}
	}

	versions, err := r.describeVersions(ctx, db, versionIDs)

	if err != nil {
		return err
	}

	for _, row := range rows {
		if row.Kind == EventKindUserEventReceived {
			ev, err := tailEventOf(row, t.ns.TenantID)

			if err != nil {
				return err
			}

			t.events[row.TopicID] = ev

			continue
		}

		if row.Kind != EventKindTaskCreated {
			if err := t.topic(row.TopicID).lifecycle(row); err != nil {
				return err
			}

			continue
		}

		{
			h := created[row.ID]
			v, ok := versions[h.TaskVersionID]

			if !ok {
				v = &TaskVersionInfo{ID: h.TaskVersionID, Name: h.TaskVersionID.String()}
			}

			var trigger *uuid.UUID

			if h.Trigger != nil {
				trigger = &h.Trigger.EventID
			}

			tt := t.topic(row.TopicID)

			// a second TASK_CREATED on a topic is a durable replay: the task restarts, and what
			// the first generation's events left on the topic no longer holds (the earliest start
			// does, as in the writer's row)
			if tt.lastID != 0 {
				tt.status, tt.worker, tt.workerSet, tt.attempt = nil, nil, false, nil
				tt.finish, tt.err, tt.finalID, tt.finalChunk = nil, nil, nil, nil
			}

			tt.created = &RunRow{
				ID:                 row.TopicID,
				TenantID:           t.ns.TenantID,
				TenantNamespaceID:  t.ns.ID,
				TaskVersionID:      h.TaskVersionID,
				IsDAG:              v.IsDAG,
				IsStep:             h.isStep(),
				IsDurable:          v.IsDurable,
				IsRoot:             h.RootTaskID == row.TopicID,
				Status:             sqlcv2.V2OlapRunStatusQUEUED,
				ParentTaskID:       h.ParentTaskID,
				TriggeringEventID:  trigger,
				IdempotencyKey:     h.IdempotencyKey,
				CreatedEventID:     row.ID,
				LastEventID:        row.ID,
				CreatedChunkID:     row.ChunkID,
				Chunks:             []int64{row.ChunkID},
				Namespace:          t.ns.Namespace,
				RootTaskID:         h.RootTaskID,
				AdditionalMetadata: h.AdditionalMetadata,
				joined:             true,
			}
			tt.created.setVersion(v)
			tt.created.setAction(h.ActionID)
			tt.lastID = row.ID
		}
	}

	return nil
}

// lifecycle folds one lifecycle event into the topic's state (the tail's projection, and the fill of
// a listed row from its headers). A kind that is not a lifecycle event is ignored.
func (tt *tailTopic) lifecycle(row EventRow) error {
	status, ok := lifecycleStatus[row.Kind]

	if !ok {
		return nil
	}

	tt.lastID = row.ID
	tt.status = &status
	tt.chunks = append(tt.chunks, row.ChunkID)

	// one block per kind, each returning (the repository's linters want a switch on the kind to name
	// every event kind, and only four kinds carry lifecycle state)
	if row.Kind == EventKindTaskAssigned {
		var h TaskAssignedHeader

		if err := json.Unmarshal(row.Header, &h); err != nil {
			return fmt.Errorf("event %d: bad TASK_ASSIGNED header: %w", row.ID, err)
		}

		w, a := h.WorkerID, h.Attempt
		tt.worker, tt.workerSet, tt.attempt = &w, true, &a

		return nil
	}

	if row.Kind == EventKindTaskStarted {
		var h ReportHeader

		if err := json.Unmarshal(row.Header, &h); err != nil {
			return fmt.Errorf("event %d: bad TASK_STARTED header: %w", row.ID, err)
		}

		at := reportTime(h.At, row.InsertedAt)

		if tt.started == nil {
			tt.started = &at
		}

		if h.Attempt != nil {
			tt.attempt = h.Attempt
		}

		return nil
	}

	if row.Kind == EventKindTaskRequeued {
		var h TaskRequeuedHeader

		if err := json.Unmarshal(row.Header, &h); err != nil {
			return fmt.Errorf("event %d: bad TASK_REQUEUED header: %w", row.ID, err)
		}

		a := h.AbandonedAttempt + 1
		tt.attempt, tt.worker, tt.workerSet = &a, nil, true

		return nil
	}

	if row.Kind == EventKindTaskEvicted {
		// not a final event: the task reads EVICTED (set above) and its worker stays until the
		// restore's TASK_REQUEUED
		return nil
	}

	// TASK_COMPLETED, TASK_FAILED, TASK_CANCELLED, TASK_SKIPPED: the final event
	var h ReportHeader

	if err := json.Unmarshal(row.Header, &h); err != nil {
		return fmt.Errorf("event %d: bad final header: %w", row.ID, err)
	}

	at := reportTime(h.At, row.InsertedAt)
	id, chunk := row.ID, row.ChunkID
	tt.finish, tt.err, tt.finalID, tt.finalChunk = &at, h.Error, &id, &chunk

	if h.Attempt != nil {
		tt.attempt = h.Attempt
	}

	return nil
}

func (t *tail) topic(id uuid.UUID) *tailTopic {
	tt, ok := t.topics[id]

	if !ok {
		tt = &tailTopic{}
		t.topics[id] = tt
	}

	return tt
}

// apply lays the tail's state over a row, when the tail is past the row's pointer. It returns the
// row (the created row of the tail when there is no table row).
func (tt *tailTopic) apply(row *RunRow) *RunRow {
	if row == nil {
		row = tt.created
	}

	if row == nil || tt.lastID <= row.LastEventID {
		return row
	}

	out := *row

	// a TASK_CREATED above the row's pointer re-created the task (a durable replay): the row
	// restarts as the writer's InsertOLAPRun restarts it, before the tail's later events apply
	if tt.created != nil && tt.created.CreatedEventID > row.LastEventID {
		out.Status = sqlcv2.V2OlapRunStatusQUEUED
		out.WorkerID, out.FinishedAt, out.ErrorMessage, out.FinalizedEventID, out.FinalizedChunkID = nil, nil, nil, nil, nil
	}

	if tt.status != nil {
		out.Status = *tt.status
	}

	if tt.workerSet {
		out.WorkerID = tt.worker
	}

	if tt.attempt != nil {
		out.RetryCount = *tt.attempt
	}

	if out.StartedAt == nil && tt.started != nil {
		out.StartedAt = tt.started
	}

	if tt.finish != nil {
		out.FinishedAt = tt.finish
		out.ErrorMessage = tt.err
		out.FinalizedEventID = tt.finalID
		out.FinalizedChunkID = tt.finalChunk
	}

	out.LastEventID = tt.lastID

	if out.Chunks != nil {
		out.Chunks = slices.Clone(out.Chunks)

		for _, c := range tt.chunks {
			if !slices.Contains(out.Chunks, c) {
				out.Chunks = append(out.Chunks, c)
			}
		}

		slices.Sort(out.Chunks)
	}

	return &out
}

// merged is the rows the tail contributes to a list over the given table rows: the table rows of
// its topics with the tail laid over, and the rows created in the tail that have no table row.
func (t *tail) merged(table map[uuid.UUID]*RunRow) []*RunRow {
	out := make([]*RunRow, 0, len(t.topics))

	for id, tt := range t.topics {
		if row := tt.apply(table[id]); row != nil {
			out = append(out, row)
		}
	}

	return out
}

// Helpers.

// retained is the run table's first retained day, re-read after retainedTTL; zero when the table has
// no partition yet (nothing is skipped: the batch then fails on the missing partition as before, and
// the partition tick repairs).
func (r *olapRepository) retained(ctx context.Context, db sqlcv2.DBTX) (time.Time, error) {
	r.mu.Lock()
	from, readAt := r.retainedFrom, r.retainedReadAt
	r.mu.Unlock()

	if time.Since(readAt) < retainedTTL {
		return from, nil
	}

	row, err := r.queries.GetOLAPRunRetainedFrom(ctx, db)

	if err != nil {
		return time.Time{}, fmt.Errorf("could not read the OLAP tables' first retained day: %w", err)
	}

	from = time.Time{}

	if row.Valid {
		from = row.Time.UTC()
	}

	r.mu.Lock()
	r.retainedFrom, r.retainedReadAt = from, time.Now()
	r.mu.Unlock()

	return from, nil
}

// rowOf is an OLAP row as read: its columns; the display name, root, attempt and error come with fill.
func rowOf(r *sqlcv2.V2OlapRun) *RunRow {
	return &RunRow{
		ID:                 r.ID,
		TenantID:           r.TenantID,
		TenantNamespaceID:  r.TenantNamespaceID,
		TaskVersionID:      r.TaskVersionID,
		IsDAG:              r.IsDag,
		IsStep:             r.IsStep,
		IsDurable:          r.IsDurable,
		IsRoot:             r.IsRoot,
		Status:             r.Status,
		ParentTaskID:       r.ParentTaskID,
		WorkerID:           r.WorkerID,
		TriggeringEventID:  r.TriggeringEventID,
		IdempotencyKey:     textPtr(r.IdempotencyKey),
		CreatedEventID:     r.CreatedEventID,
		FinalizedEventID:   int8Ptr(r.FinalizedEventID),
		LastEventID:        r.LastEventID,
		CreatedChunkID:     r.CreatedChunkID,
		FinalizedChunkID:   int8Ptr(r.FinalizedChunkID),
		AdditionalMetadata: r.AdditionalMetadata,
		StartedAt:          timePtr(r.StartedAt),
		FinishedAt:         timePtr(r.FinishedAt),
	}
}

func timePtr(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}

	return &t.Time
}

func int8Ptr(i pgtype.Int8) *int64 {
	if !i.Valid {
		return nil
	}

	return &i.Int64
}

// reportTime is a report's own time, else the log's.
func reportTime(at, insertedAt time.Time) time.Time {
	if at.IsZero() {
		return insertedAt
	}

	return at
}

// uuidv7Time is the millisecond timestamp a UUIDv7 carries (v2_uuid7_timestamp).
func uuidv7Time(id uuid.UUID) time.Time {
	ms := int64(id[0])<<40 | int64(id[1])<<32 | int64(id[2])<<24 | int64(id[3])<<16 | int64(id[4])<<8 | int64(id[5])
	return time.UnixMilli(ms).UTC()
}

// uuidv7LowerBound is the smallest UUIDv7 of the millisecond (v2_uuid7_lower_bound).
func uuidv7LowerBound(t time.Time) uuid.UUID {
	var id uuid.UUID
	ms := t.UnixMilli()

	if ms < 0 {
		ms = 0
	}

	id[0], id[1], id[2], id[3], id[4], id[5] = byte(ms>>40), byte(ms>>32), byte(ms>>24), byte(ms>>16), byte(ms>>8), byte(ms)
	id[6] = 0x70
	id[8] = 0x80

	return id
}

// rangeBounds is a range as [lo, hi) over chunk ids.
func rangeBounds(r pgtype.Range[pgtype.Int8]) (int64, int64) {
	lo, hi := r.Lower.Int64, r.Upper.Int64

	if r.LowerType == pgtype.Exclusive {
		lo++
	}

	if r.UpperType == pgtype.Inclusive {
		hi++
	}

	return lo, hi
}

// chunksOf is every chunk id in a core view row's ranges, in order.
func chunksOf(ranges []pgtype.Range[pgtype.Int8]) []int64 {
	var out []int64

	for _, r := range ranges {
		lo, hi := rangeBounds(r)

		for c := lo; c < hi; c++ {
			out = append(out, c)
		}
	}

	return out
}
