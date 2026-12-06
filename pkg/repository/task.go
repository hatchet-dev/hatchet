package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"

	"github.com/hatchet-dev/hatchet/internal/cel"
	"github.com/hatchet-dev/hatchet/internal/enumerables"
	"github.com/hatchet-dev/hatchet/internal/statusutils"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/integrations/metrics/prometheus"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

var ErrPartitionLockConflict = errors.New("partition DDL could not acquire lock due to concurrent table operation")

func isLockNotAvailable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgerrcode.LockNotAvailable
}

func isDeadlockDetected(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgerrcode.DeadlockDetected
}

// isPartitionLockConflict reports whether partition maintenance gave up because other queries
// were using the same tables. That happens in two ways: we waited longer than lock_timeout
// (55P03), or Postgres saw two transactions each waiting for a lock the other holds and
// cancelled ours to break the tie (40P01, a deadlock). Neither means anything is broken, so
// callers retry on the next scheduled run.
func isPartitionLockConflict(err error) bool {
	return isLockNotAvailable(err) || isDeadlockDetected(err)
}

func isPendingDetach(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgerrcode.ObjectNotInPrerequisiteState && strings.Contains(pgErr.Message, "already pending detach")
}

type CreateTaskOpts struct {
	// (required) the external id
	ExternalId uuid.UUID `validate:"required"`

	// (required) the workflow run id. note this may be the same as the external id if this is a
	// single-task workflow, otherwise it represents the external id of the DAG.
	WorkflowRunId uuid.UUID `validate:"required"`

	// (required) the step id
	StepId uuid.UUID `validate:"required"`

	// (required) the input bytes to the task
	Input *TaskInput

	FilterPayload []byte

	// (required) the step index for the task
	StepIndex int

	// (optional) the additional metadata for the task
	AdditionalMetadata []byte

	// (optional) the desired worker id
	DesiredWorkerId *uuid.UUID

	// (optional) the DAG id for the task
	DagId *int64

	// (optional) the DAG inserted at for the task
	DagInsertedAt pgtype.Timestamptz

	// (required) the initial state for the task
	InitialState sqlcv1.V1TaskInitialState

	// (optional) why the task starts in its initial state; becomes the error message of a task that starts FAILED
	InitialStateReason *string

	// (optional) the parent task external id
	ParentTaskExternalId *uuid.UUID

	// (optional) the parent task id
	ParentTaskId *int64

	// (optional) the parent task inserted at
	ParentTaskInsertedAt *time.Time

	// (optional) The priority of a task, between 1 and 3
	Priority *int32

	// (optional) the child index for the task
	ChildIndex *int64

	// (optional) the child key for the task
	ChildKey *string

	// (optional) overrides for desired worker labels for the task, used for routing a task to a specific worker (or worker pool)
	DesiredWorkerLabels []*sqlcv1.GetDesiredLabelsRow

	// (optional) the external id of the event that triggered the workflow run, if there was one
	TriggeringEventExternalId *uuid.UUID

	// (optional) the key of the event that triggered the workflow run, if there was one
	TriggeringEventKey *string

	// (optional) the idempotency key that was claimed before triggering this task
	IdempotencyKey *string

	// (optional) for operator runs: the shared TASK_INPUT row's reference id. The orchestrator
	// owns the row and its children point at it instead of storing a copy.
	PayloadReferenceId *uuid.UUID
}

type ReplayTasksResult struct {
	ReplayedTasks []TaskIdInsertedAtRetryCount

	UpsertedTasks []*V1TaskWithPayload

	InternalEventResults *EventMatchResults
}

type ReplayTaskOpts struct {
	// (required) the task id
	TaskId int64

	// (required) the inserted at time
	InsertedAt pgtype.Timestamptz

	// (required) the external id
	ExternalId uuid.UUID

	// (required) the step id
	StepId uuid.UUID

	// (optional) the input bytes to the task, uses the existing input if not set
	Input *TaskInput

	// (required) the initial state for the task
	InitialState sqlcv1.V1TaskInitialState

	// (optional) the additional metadata for the task
	AdditionalMetadata []byte

	// (optional) the desired worker label for the task
	DesiredWorkerLabel []byte

	// (optional) the external id of the event that triggered this workflow run
	TriggeringEventExternalId *uuid.UUID

	// (optional) the key of the event that triggered this workflow run
	TriggeringEventKey *string
}

type TaskIdInsertedAtRetryCount struct {
	// (required) the id
	Id int64 `validate:"required"`

	// (required) the inserted at time
	InsertedAt pgtype.Timestamptz

	// (required) the retry count
	RetryCount int32
}

type TaskIdInsertedAtSignalKey struct {
	// (required) the external id
	Id int64 `validate:"required"`

	// (required) the inserted at time
	InsertedAt pgtype.Timestamptz

	// (required) the signal key for the event
	SignalKey string
}

type CompleteTaskOpts struct {
	*TaskIdInsertedAtRetryCount

	// (required) the output bytes for the task
	Output []byte

	// (optional) when set, the completion event payload is stored under this id so the OLAP
	// event row for the same completion can read it instead of keeping its own copy
	PayloadReferenceId *uuid.UUID
}

type FailTaskOpts struct {
	*TaskIdInsertedAtRetryCount

	// (required) whether this is an application-level error or an internal error on the Hatchet side
	IsAppError bool

	// (optional) the error message for the task
	ErrorMessage string

	// (optional) A boolean flag to indicate whether the error is non-retryable, meaning it should _not_ be retried. Defaults to false.
	IsNonRetryable bool

	// (optional) the delay before the next attempt. Ignored when IsNonRetryable is set.
	RetryAfter *time.Duration
}

type TaskIdEventKeyTuple struct {
	Id int64 `validate:"required"`

	EventKey string `validate:"required"`
}

// InternalTaskEvent resembles sqlcv1.V1TaskEvent, but doesn't include the id field as we
// use COPY FROM to write the events to the database.
type InternalTaskEvent struct {
	TenantID       uuid.UUID              `json:"tenant_id"`
	TaskID         int64                  `json:"task_id"`
	TaskExternalID uuid.UUID              `json:"task_external_id"`
	RetryCount     int32                  `json:"retry_count"`
	EventType      sqlcv1.V1TaskEventType `json:"event_type"`
	EventKey       string                 `json:"event_key"`
	Data           []byte                 `json:"data"`
}

type FinalizedTaskResponse struct {
	ReleasedTasks []*sqlcv1.ReleaseTasksRow

	InternalEvents []InternalTaskEvent

	// Durable RUN entries of DAG orchestrators whose step children were finalized here. Operator
	// step children satisfy their entries directly instead of through internal event matches.
	SatisfiedDurableEventLogEntries []SatisfiedEntry
}

type RetriedTask struct {
	*TaskIdInsertedAtRetryCount

	IsAppError bool

	AppRetryCount int32

	RetryBackoffFactor pgtype.Float8

	RetryMaxBackoff pgtype.Int4

	// set when the task requested a delayed retry
	RetryAfter *time.Time
}

type FailTasksResponse struct {
	*FinalizedTaskResponse

	RetriedTasks []RetriedTask

	ReassignmentReasonByTaskId map[int64]string
}

type TimeoutTasksResponse struct {
	*FailTasksResponse

	TimeoutTasks []*sqlcv1.ListTasksToTimeoutRow
}

type ListFinalizedWorkflowRunsResponse struct {
	WorkflowRunId uuid.UUID

	OutputEvents []*TaskOutputEvent
}

type RefreshTimeoutBy struct {
	TaskExternalId uuid.UUID `validate:"required"`

	IncrementTimeoutBy string `validate:"required,duration"`
}

type WasEvicted bool

type EvictTaskResult struct {
	WasEvicted bool

	// need to track this because if a task is evicted with no unsatisfied entries, it'll never get
	// requeued (because nothing would wake it up) and it'll hang forever until it times out and replays
	HasUnsatisfiedEntries bool
}

type TaskRepository interface {
	EnsureTablePartitionsExist(ctx context.Context) (bool, error)
	UpdateTablePartitions(ctx context.Context) error

	// GetTaskByExternalId is a heavily cached method to return task metadata by its external id
	GetTaskByExternalId(ctx context.Context, tenantId, taskExternalId uuid.UUID, skipCache bool) (*sqlcv1.FlattenExternalIdsRow, error)

	// FlattenExternalIds is a non-cached method to look up all tasks in a workflow run by their external ids.
	// This is non-cacheable because tasks can be added to a workflow run as it executes.
	FlattenExternalIds(ctx context.Context, tenantId uuid.UUID, externalIds []uuid.UUID) ([]*sqlcv1.FlattenExternalIdsRow, error)

	// ResolveTaskExternalIds is a heavily cached method to map task external ids to the tasks' primary keys.
	// External ids which do not belong to a task (including those of DAGs) are left out of the result.
	// A key in the result does not prove the task row still exists, because v1_lookup_table rows and
	// cache entries outlive the v1_task partition the task was stored in.
	ResolveTaskExternalIds(ctx context.Context, tenantId uuid.UUID, externalIds []uuid.UUID) (map[uuid.UUID]IdInsertedAt, error)

	ListDurableOrchestratorChildExternalIds(ctx context.Context, tenantId, orchestratorExternalId uuid.UUID) ([]uuid.UUID, error)

	ListUnfinishedDurableOrchestratorChildren(ctx context.Context, tenantId uuid.UUID, orchestratorExternalIds []uuid.UUID) ([]TaskIdInsertedAtRetryCount, error)

	CompleteTasks(ctx context.Context, tenantId uuid.UUID, tasks []CompleteTaskOpts) (*FinalizedTaskResponse, error)

	FailTasks(ctx context.Context, tenantId uuid.UUID, tasks []FailTaskOpts) (*FailTasksResponse, error)

	CancelTasks(ctx context.Context, tenantId uuid.UUID, tasks []TaskIdInsertedAtRetryCount) (*FinalizedTaskResponse, error)

	ListTasks(ctx context.Context, tenantId uuid.UUID, tasks []int64) ([]*sqlcv1.V1Task, error)

	// ListTasksForDispatch leaves out tasks without a runtime row for their current retry.
	ListTasksForDispatch(ctx context.Context, tenantId uuid.UUID, tasks []int64) (*TasksForDispatch, error)

	ListTaskMetas(ctx context.Context, tenantId uuid.UUID, tasks []int64) ([]*sqlcv1.ListTaskMetasRow, error)

	ListFinalizedWorkflowRuns(ctx context.Context, tenantId uuid.UUID, rootExternalIds []uuid.UUID) ([]*ListFinalizedWorkflowRunsResponse, error)

	// ListDurableOrchestratorChildOutputEvents returns the terminal output events of the child tasks spawned by a DAG orchestrator.
	ListDurableOrchestratorChildOutputEvents(ctx context.Context, tenantId, orchestratorExternalId uuid.UUID) ([]*TaskOutputEvent, error)

	// ListTaskParentOutputs is a method to return the output of a task's parent and grandparent tasks. This is for v0 compatibility
	// with the v1 engine, and shouldn't be called from new v1 endpoints.
	ListTaskParentOutputs(ctx context.Context, tenantId uuid.UUID, tasks []*sqlcv1.V1Task) (map[int64][]*TaskOutputEvent, error)

	// GetDagParentOutputs looks up completed output data for tasks identified by their workflow run external IDs,
	// keyed by each parent's own external ID. Used for durable DAG orchestration where parent outputs are
	// resolved at dispatch time.
	GetDagParentOutputs(ctx context.Context, tenantId uuid.UUID, parentExternalIds []uuid.UUID) (map[uuid.UUID]*TaskOutputEvent, error)

	DefaultTaskActivityGauge(ctx context.Context, tenantId string) (int, error)

	ProcessTaskTimeouts(ctx context.Context, tenantId uuid.UUID) (*TimeoutTasksResponse, bool, error)

	ProcessTaskReassignments(ctx context.Context, tenantId uuid.UUID) (*FailTasksResponse, bool, error)

	MarkTaskRuntimesAcked(ctx context.Context, tenantId uuid.UUID, tasks []TaskIdInsertedAtRetryCount) error

	ProcessTaskRetryQueueItems(ctx context.Context, tenantId uuid.UUID) ([]*sqlcv1.V1RetryQueueItem, bool, error)

	ProcessDurableSleeps(ctx context.Context, tenantId uuid.UUID) (*EventMatchResults, bool, error)

	GetQueueCounts(ctx context.Context, tenantId uuid.UUID) (map[string]interface{}, error)

	GetQueueSizes(ctx context.Context, tenantId uuid.UUID) ([]*sqlcv1.GetQueueSizesRow, error)

	GetQueueSizesByMetadata(ctx context.Context, tenantId uuid.UUID) ([]*sqlcv1.GetQueueSizesByMetadataRow, error)

	ReplayTasks(ctx context.Context, tenantId uuid.UUID, tasks []TaskIdInsertedAtRetryCount) (*ReplayTasksResult, error)

	RefreshTimeoutBy(ctx context.Context, tenantId uuid.UUID, opt RefreshTimeoutBy) (*sqlcv1.V1TaskRuntime, error)

	ReleaseSlot(ctx context.Context, tenantId, externalId uuid.UUID) (*sqlcv1.V1TaskRuntime, error)

	EvictTask(ctx context.Context, tenantId uuid.UUID, task TaskIdInsertedAtRetryCount) (*EvictTaskResult, error)

	RestoreEvictedTasks(ctx context.Context, tenantId uuid.UUID, tasks []TaskIdInsertedAtRetryCount) ([]*sqlcv1.RestoreEvictedTasksRow, error)

	ListEvictedTaskRuntimeWindow(ctx context.Context, tenantId uuid.UUID, after EvictedTaskRuntimeCursor, grace time.Duration, windowSize int32) ([]*sqlcv1.ListEvictedTaskRuntimeWindowRow, error)

	ListSignalCompletedEvents(ctx context.Context, tenantId uuid.UUID, tasks []TaskIdInsertedAtSignalKey) ([]*V1TaskEventWithPayload, error)

	CountActiveTaskBatchRuns(ctx context.Context, tenantId, stepId, batchKey string) (int, error)
	DeleteTaskBatchRun(ctx context.Context, tenantId, batchId string) error

	// AnalyzeTaskTables runs ANALYZE on the task tables
	AnalyzeTaskTables(ctx context.Context) error

	// Cleanup makes sure to get rid of invalid old entries
	// Returns (shouldContinue, error) where shouldContinue indicates if there's more work
	Cleanup(ctx context.Context) (bool, error)

	ExpirePausedWorkflowQueueItems(ctx context.Context, tenantId uuid.UUID) (*FinalizedTaskResponse, bool, error)

	GetTaskStats(ctx context.Context, tenantId uuid.UUID) (map[string]TaskStat, error)

	FindOldestRunningTaskInsertedAt(ctx context.Context) (*time.Time, error)

	FindOldestTaskInsertedAt(ctx context.Context) (*time.Time, error)

	// run "details" getter, used for retrieving payloads and status of a run for external consumption without going through the REST API
	GetWorkflowRunResultDetails(ctx context.Context, tenantId uuid.UUID, externalId uuid.UUID) (*WorkflowRunDetails, error)

	FilterValidTasks(ctx context.Context, tenantId uuid.UUID, opts []TaskIdInsertedAtRetryCount) (map[int64]struct{}, error)
}

type TaskRepositoryImpl struct {
	*sharedRepository

	taskRetentionPeriod   time.Duration
	maxInternalRetryCount int32
	timeoutLimit          int
	reassignLimit         int
	retryQueueLimit       int
	durableSleepLimit     int
}

func newTaskRepository(s *sharedRepository, taskRetentionPeriod time.Duration, maxInternalRetryCount int32, timeoutLimit, reassignLimit, retryQueueLimit, durableSleepLimit int) TaskRepository {
	return &TaskRepositoryImpl{
		sharedRepository:      s,
		taskRetentionPeriod:   taskRetentionPeriod,
		maxInternalRetryCount: maxInternalRetryCount,
		timeoutLimit:          timeoutLimit,
		reassignLimit:         reassignLimit,
		retryQueueLimit:       retryQueueLimit,
		durableSleepLimit:     durableSleepLimit,
	}
}

func (r *TaskRepositoryImpl) EnsureTablePartitionsExist(ctx context.Context) (bool, error) {
	return r.queries.EnsureTablePartitionsExist(ctx, r.pool.ForShared())
}

func createExternalIdUniqueConstraintsOnDailyPartitions(ctx context.Context, db sqlcv1.DBTX, parentTableName string, partitionDates ...time.Time) error {
	partitionTableNames := enumerables.Map(partitionDates, func(partitionDate time.Time) string {
		return fmt.Sprintf("%s_%s", parentTableName, partitionDate.UTC().Format("20060102"))
	})

	return createExternalIdUniqueConstraintsOnPartitions(ctx, db, partitionTableNames...)
}

func createExternalIdUniqueConstraintsOnMonthlyPartitions(ctx context.Context, db sqlcv1.DBTX, parentTableName string, partitionDates ...time.Time) error {
	partitionTableNames := enumerables.Map(partitionDates, func(partitionDate time.Time) string {
		return fmt.Sprintf("%s_%s01", parentTableName, partitionDate.UTC().Format("200601"))
	})

	return createExternalIdUniqueConstraintsOnPartitions(ctx, db, partitionTableNames...)
}

func createExternalIdUniqueConstraintsOnPartitions(ctx context.Context, db sqlcv1.DBTX, partitionTableNames ...string) error {
	for _, partitionTableName := range partitionTableNames {
		constraintName := fmt.Sprintf("%s_external_id_uq", partitionTableName)

		_, err := db.Exec(ctx, fmt.Sprintf("ALTER TABLE %s ADD CONSTRAINT %s UNIQUE (external_id);", partitionTableName, constraintName))

		if err != nil {
			return fmt.Errorf("failed to create unique constraint %s: %w", constraintName, err)
		}
	}

	return nil
}

// reattachIndicesToParents repairs parent indexes that Postgres still marks invalid even though
// every partition now has a valid copy of the index. Postgres only re-checks a parent when a
// child is attached, so re-running ATTACH PARTITION on a child that is already attached makes
// it re-check and mark the parent valid.
//
// Two things to know before touching this:
//   - Each ATTACH locks the child index so nothing else can read or write through it until
//     the transaction commits. Don't attach more than needed.
//   - Older Postgres versions don't have the re-check (see reattachValidatesParent). There the
//     statement leaves the parent invalid but still takes the lock, so we skip it entirely.
func reattachIndicesToParents(ctx context.Context, queries *sqlcv1.Queries, db sqlcv1.DBTX, isOlap bool) error {
	var serverVersionNum int
	if err := db.QueryRow(ctx, "SELECT current_setting('server_version_num')::int").Scan(&serverVersionNum); err != nil {
		return fmt.Errorf("failed to read server_version_num: %w", err)
	}

	if !reattachValidatesParent(serverVersionNum) {
		return nil
	}

	invalidIndexes, err := queries.FindInvalidIndexes(ctx, db, isOlap)
	if err != nil {
		return fmt.Errorf("failed to list invalid partitioned indexes: %w", err)
	}

	for _, index := range invalidIndexes {
		_, err := db.Exec(ctx, fmt.Sprintf("ALTER INDEX %s ATTACH PARTITION %s;", index.ParentIndexName, index.ExampleChildIndexName))

		if err != nil {
			return fmt.Errorf("failed to attach index %s to invalid parent index %s on %s: %w", index.ExampleChildIndexName, index.ParentIndexName, index.ParentTableName, err)
		}
	}

	return nil
}

// reattachValidatesParentSinceMinor is the first minor release, per major version, in which
// ALTER INDEX ... ATTACH PARTITION re-checks the parent when the child is already attached.
// Every release from 19 on has it.
var reattachValidatesParentSinceMinor = map[int]int{
	14: 23,
	15: 18,
	16: 14,
	17: 10,
	18: 4,
}

// reattachValidatesParent takes server_version_num (for example 180003 for 18.3) and reports
// whether re-attaching an already attached child index can mark its parent valid.
func reattachValidatesParent(serverVersionNum int) bool {
	major, minor := serverVersionNum/10000, serverVersionNum%10000

	if major >= 19 {
		return true
	}

	sinceMinor, ok := reattachValidatesParentSinceMinor[major]

	return ok && minor >= sinceMinor
}

func (r *TaskRepositoryImpl) UpdateTablePartitions(ctx context.Context) error {
	const leaseKey = "v1_task_partitions"

	leases, err := r.acquirePartitionLease(ctx, r.ddlPool, leaseKey)
	if err != nil {
		return fmt.Errorf("failed to acquire partition lease: %w", err)
	}

	if len(leases) == 0 {
		r.l.Debug().Ctx(ctx).Msg("partition operations already running on another controller instance, skipping")
		return nil
	}

	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if releaseErr := r.releasePartitionLease(releaseCtx, r.ddlPool, leases); releaseErr != nil {
			r.l.Warn().Ctx(ctx).Err(releaseErr).Msg("failed to release partition lease")
		}
	}()

	today := time.Now().UTC()
	tomorrow := today.AddDate(0, 0, 1)
	removeBefore := today.Add(-1 * r.taskRetentionPeriod)

	// important: uses the ddlPool because these operations are critical (shouldn't be blocked by the main app pool)
	// and not all can run inside of a transaction (e.g. DETACH PARTITION CONCURRENTLY),
	// so they cannot go through pgbouncer when it's configured.
	ddlConn, release, err := sqlchelpers.AcquireConnectionWithStatementTimeout(ctx, r.ddlPool, r.l, 30*60*1000) // nolint:govet
	if err != nil {
		return fmt.Errorf("failed to acquire connection from ddlPool: %w", err)
	}

	createPartitionsTx, err := ddlConn.Begin(ctx)
	if err != nil {
		release()
		return fmt.Errorf("failed to begin partition creation transaction: %w", err)
	}

	releaseCreateConn := func() {
		resetCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		defer release()
		_ = createPartitionsTx.Rollback(resetCtx)
		if _, resetErr := ddlConn.Exec(resetCtx, "SET lock_timeout = 0"); resetErr != nil {
			r.l.Error().Err(resetErr).Msg("failed to reset lock_timeout on DDL connection")
		}
	}

	if _, err = ddlConn.Exec(ctx, "SET lock_timeout = '1min'"); err != nil {
		releaseCreateConn()
		return fmt.Errorf("failed to set lock_timeout: %w", err)
	}

	todayCreations, err := r.queries.CreatePartitions(ctx, createPartitionsTx, pgtype.Date{
		Time:  today,
		Valid: true,
	})

	if err != nil {
		releaseCreateConn()
		if isLockNotAvailable(err) {
			return ErrPartitionLockConflict
		}
		return err
	}

	tomorrowCreations, err := r.queries.CreatePartitions(ctx, createPartitionsTx, pgtype.Date{
		Time:  tomorrow,
		Valid: true,
	})

	if err != nil {
		releaseCreateConn()
		if isLockNotAvailable(err) {
			return ErrPartitionLockConflict
		}
		return err
	}

	var payloadDatesToCreateUniqueConstraints []time.Time

	if todayCreations.V1Payload > 0 {
		payloadDatesToCreateUniqueConstraints = append(payloadDatesToCreateUniqueConstraints, today)
	}

	if tomorrowCreations.V1Payload > 0 {
		payloadDatesToCreateUniqueConstraints = append(payloadDatesToCreateUniqueConstraints, tomorrow)
	}

	if err = createExternalIdUniqueConstraintsOnDailyPartitions(ctx, createPartitionsTx, "v1_payload", payloadDatesToCreateUniqueConstraints...); err != nil {
		releaseCreateConn()
		if isLockNotAvailable(err) {
			return ErrPartitionLockConflict
		}
		return err
	}

	var lookupTableDatesToCreateUniqueConstraints []time.Time

	if todayCreations.V1LookupTable > 0 {
		lookupTableDatesToCreateUniqueConstraints = append(lookupTableDatesToCreateUniqueConstraints, today)
	}

	if tomorrowCreations.V1LookupTable > 0 {
		lookupTableDatesToCreateUniqueConstraints = append(lookupTableDatesToCreateUniqueConstraints, tomorrow)
	}

	if err = createExternalIdUniqueConstraintsOnMonthlyPartitions(ctx, createPartitionsTx, "v1_lookup_table", lookupTableDatesToCreateUniqueConstraints...); err != nil {
		releaseCreateConn()
		if isLockNotAvailable(err) {
			return ErrPartitionLockConflict
		}
		return err
	}

	if err = reattachIndicesToParents(ctx, r.queries, createPartitionsTx, false); err != nil {
		releaseCreateConn()
		if isLockNotAvailable(err) {
			return ErrPartitionLockConflict
		}
		return err
	}

	if err = createPartitionsTx.Commit(ctx); err != nil {
		releaseCreateConn()
		return fmt.Errorf("failed to commit partition creation transaction: %w", err)
	}

	releaseCreateConn()

	partitions, err := r.queries.ListPartitionsBeforeDate(ctx, r.ddlPool, pgtype.Date{
		Time:  removeBefore,
		Valid: true,
	})

	if err != nil {
		return err
	}

	cursorPartitions, err := r.queries.ListStreamProducerCursorPartitionsBeforeDate(ctx, r.ddlPool, streamProducerCursorMinBucket(today))

	if err != nil {
		return err
	}

	for _, p := range cursorPartitions {
		partitions = append(partitions, &sqlcv1.ListPartitionsBeforeDateRow{ParentTable: p.ParentTable, PartitionName: p.PartitionName})
	}

	if len(partitions) > 0 {
		r.l.Warn().Ctx(ctx).Msgf("removing partitions before %s using retention period of %s", removeBefore.Format(time.RFC3339), r.taskRetentionPeriod)
	}

	for _, partition := range partitions {
		if err := r.detachAndDropPartition(ctx, partition.ParentTable, partition.PartitionName); err != nil {
			return err
		}
	}

	if err = r.queries.DeleteOldPayloadOffloadedBlockIndexRows(ctx, r.ddlPool, pgtype.Date{
		Time:  removeBefore,
		Valid: true,
	}); err != nil {
		return fmt.Errorf("failed to delete old payload offloaded block index rows: %w", err)
	}

	if err = r.deleteIdleStreamTopics(ctx); err != nil {
		return fmt.Errorf("failed to delete idle stream topics: %w", err)
	}

	if err = r.updateStreamMessagePartitions(ctx); err != nil {
		return fmt.Errorf("failed to update stream message partitions: %w", err)
	}

	// Runs last, in its own transaction, so that if it gives up on a lock, partition creation
	// and cleanup above have already been committed.
	return runPartitionDDLWithLockTimeout(ctx, r.ddlPool, r.l, func(tx pgx.Tx) error {
		return reattachIndicesToParents(ctx, r.queries, tx, false)
	})
}

func (r *sharedRepository) GetTaskByExternalId(ctx context.Context, tenantId, taskExternalId uuid.UUID, skipCache bool) (*sqlcv1.FlattenExternalIdsRow, error) {
	db := r.pool.ForTenant(tenantId)

	ctx, span := telemetry.NewSpan(ctx, "TaskRepositoryImpl.GetTaskByExternalId")
	defer span.End()

	if !skipCache {
		// check the cache first
		key := taskExternalIdTenantIdTuple{
			externalId: taskExternalId,
			tenantId:   tenantId,
		}

		if val, ok := r.taskLookupCache.Get(key); ok {
			span.SetAttributes(attribute.Bool("cache_hit", true))
			return val, nil
		}
	}

	span.SetAttributes(attribute.Bool("cache_hit", false))

	// lookup the task
	res, err := r.queries.GetTaskByExternalId(ctx, db, sqlcv1.GetTaskByExternalIdParams{
		Tenantid:   tenantId,
		Externalid: taskExternalId,
	})

	if err != nil {
		return nil, err
	}

	additionalMetadata := res.AdditionalMetadata

	if res.AdditionalMetadataPayload != nil {
		additionalMetadata = res.AdditionalMetadataPayload
	} else if res.AdditionalMetadataPayloadReferenceID != nil {
		ref := TaskAdditionalMetadataPayloadRef(tenantId, res.ID, res.InsertedAt, res.AdditionalMetadataPayloadReferenceID)
		offloadedPayloads, err := r.payloadStore.TaskAdditionalMetadata().Retrieve(ctx, db, ref)

		if err != nil {
			return nil, fmt.Errorf("failed to retrieve offloaded task additional metadata: %w", err)
		}

		additionalMetadata = RetrievePayloadOrFallback(offloadedPayloads, ref, res.AdditionalMetadata).Bytes()
	}

	key := taskExternalIdTenantIdTuple{
		externalId: taskExternalId,
		tenantId:   tenantId,
	}

	row := sqlcv1.FlattenExternalIdsRow{
		ID:                                   res.ID,
		InsertedAt:                           res.InsertedAt,
		RetryCount:                           res.RetryCount,
		ExternalID:                           res.ExternalID,
		WorkflowRunID:                        res.WorkflowRunID,
		AdditionalMetadata:                   additionalMetadata,
		AdditionalMetadataPayloadReferenceID: res.AdditionalMetadataPayloadReferenceID,
		DagID:                                res.DagID,
		DagInsertedAt:                        res.DagInsertedAt,
		ParentTaskID:                         res.ParentTaskID,
		ChildIndex:                           res.ChildIndex,
		ChildKey:                             res.ChildKey,
		StepReadableID:                       res.StepReadableID,
		WorkflowRunExternalID:                res.WorkflowRunID,
		WorkflowID:                           res.WorkflowID,
		StepID:                               res.StepID,
		IsDurable:                            res.IsDurable,
		IsDagOrchestrator:                    res.IsDagOrchestrator,
		ParentTaskExternalID:                 res.ParentTaskExternalID,
		WorkflowVersionID:                    res.WorkflowVersionID,
		PayloadReferenceID:                   res.PayloadReferenceID,
		Priority:                             res.Priority,
		DesiredWorkerID:                      res.DesiredWorkerID,
		TriggeringEventExternalID:            res.TriggeringEventExternalID,
		TriggeringEventKey:                   res.TriggeringEventKey,
	}

	r.taskLookupCache.Add(key, &row)

	return &row, nil
}

func (r *TaskRepositoryImpl) FlattenExternalIds(ctx context.Context, tenantId uuid.UUID, externalIds []uuid.UUID) ([]*sqlcv1.FlattenExternalIdsRow, error) {
	db := r.pool.ForTenant(tenantId)

	return r.lookupExternalIds(ctx, db, tenantId, externalIds)
}

// ResolveTaskExternalIds maps task external ids to the tasks' primary keys, reading only the cache and
// v1_lookup_table. A returned key does not prove the task row still exists.
func (r *sharedRepository) ResolveTaskExternalIds(ctx context.Context, tenantId uuid.UUID, externalIds []uuid.UUID) (map[uuid.UUID]IdInsertedAt, error) {
	res := make(map[uuid.UUID]IdInsertedAt, len(externalIds))
	uncached := make(map[uuid.UUID]struct{})

	for _, externalId := range externalIds {
		key := taskExternalIdTenantIdTuple{
			externalId: externalId,
			tenantId:   tenantId,
		}

		if val, ok := r.taskKeyCache.Get(key); ok {
			res[externalId] = val
			continue
		}

		uncached[externalId] = struct{}{}
	}

	if len(uncached) == 0 {
		return res, nil
	}

	externalIdsToLookup := make([]uuid.UUID, 0, len(uncached))

	for externalId := range uncached {
		externalIdsToLookup = append(externalIdsToLookup, externalId)
	}

	// NOTE: the lookup table row carries the task's primary key, so this never has to read v1_task
	lookups, err := r.queries.LookupExternalIds(ctx, r.pool.ForTenant(tenantId), sqlcv1.LookupExternalIdsParams{
		Tenantid:    tenantId,
		Externalids: externalIdsToLookup,
	})

	if err != nil {
		return nil, err
	}

	for _, lookup := range lookups {
		if !lookup.TaskID.Valid {
			continue
		}

		val := IdInsertedAt{
			ID:                   lookup.TaskID.Int64,
			InsertedAtUnixMicros: lookup.InsertedAt.Time.UnixMicro(),
		}

		r.taskKeyCache.Add(taskExternalIdTenantIdTuple{
			externalId: lookup.ExternalID,
			tenantId:   tenantId,
		}, val)

		res[lookup.ExternalID] = val
	}

	return res, nil
}

func (r *sharedRepository) lookupExternalIds(ctx context.Context, tx sqlcv1.DBTX, tenantId uuid.UUID, externalIds []uuid.UUID) ([]*sqlcv1.FlattenExternalIdsRow, error) {
	externalIdsToLookup := make([]uuid.UUID, 0, len(externalIds))
	res := make([]*sqlcv1.FlattenExternalIdsRow, 0, len(externalIds))

	for _, externalId := range externalIds {
		if externalId == uuid.Nil {
			r.l.Error().Ctx(ctx).Msgf("passed in empty external id")
			continue
		}

		externalIdsToLookup = append(externalIdsToLookup, externalId)
	}

	// lookup the task
	dbTasks, err := r.queries.FlattenExternalIds(ctx, tx, sqlcv1.FlattenExternalIdsParams{
		Tenantid:    tenantId,
		Externalids: externalIdsToLookup,
	})

	if err != nil {
		return nil, err
	}

	// set the cache
	groupedExternalIds := enumerables.GroupBy(dbTasks, func(task *sqlcv1.FlattenExternalIdsRow) string {
		return task.WorkflowRunExternalID.String()
	})

	for _, tasks := range groupedExternalIds {
		res = append(res, tasks...)
	}

	return res, nil
}

func (r *TaskRepositoryImpl) verifyAllTasksFinalized(ctx context.Context, tx sqlcv1.DBTX, tenantId uuid.UUID, flattenedTasks []*sqlcv1.FlattenExternalIdsRow) ([]uuid.UUID, map[uuid.UUID]int64, error) {
	taskIdsToCheck := make([]int64, len(flattenedTasks))
	taskInsertedAtsToCheck := make([]pgtype.Timestamptz, len(flattenedTasks))
	taskIdsToTasks := make(map[int64]*sqlcv1.FlattenExternalIdsRow)
	minInsertedAt := sqlchelpers.TimestamptzFromTime(time.Now()) // current time as a placeholder - will be overwritten

	for i, task := range flattenedTasks {
		taskIdsToCheck[i] = task.ID
		taskInsertedAtsToCheck[i] = task.InsertedAt
		taskIdsToTasks[task.ID] = task

		if task.InsertedAt.Time.Before(minInsertedAt.Time) {
			minInsertedAt = task.InsertedAt
		}
	}

	// run preflight check on tasks
	notFinalized, err := r.queries.PreflightCheckTasksForReplay(ctx, tx, sqlcv1.PreflightCheckTasksForReplayParams{
		Tenantid:        tenantId,
		Taskids:         taskIdsToCheck,
		Taskinsertedats: taskInsertedAtsToCheck,
		Mininsertedat:   minInsertedAt,
	})

	if err != nil {
		return nil, nil, err
	}

	notFinalizedMap := enumerables.ToSet(notFinalized, func(task *sqlcv1.PreflightCheckTasksForReplayRow) int64 { return task.ID })

	dagIdsToCheck := make([]int64, 0)
	dagInsertedAtsToCheck := make([]pgtype.Timestamptz, 0)
	dagsToTasks := make(map[int64][]*sqlcv1.FlattenExternalIdsRow)

	for _, task := range flattenedTasks {
		if !enumerables.HasKey(notFinalizedMap, task.ID) && task.DagID.Valid {
			dagIdsToCheck = append(dagIdsToCheck, task.DagID.Int64)
			dagInsertedAtsToCheck = append(dagInsertedAtsToCheck, task.DagInsertedAt)
			dagsToTasks[task.DagID.Int64] = append(dagsToTasks[task.DagID.Int64], task)
		}
	}

	// check DAGs
	notFinalizedDags, err := r.queries.PreflightCheckDAGsForReplay(ctx, tx, sqlcv1.PreflightCheckDAGsForReplayParams{
		Dagids:           dagIdsToCheck,
		Daginsertedats:   dagInsertedAtsToCheck,
		Mindaginsertedat: sqlchelpers.MinTimestamptz(dagInsertedAtsToCheck),
		Tenantid:         tenantId,
	})

	if err != nil {
		return nil, nil, err
	}

	notFinalizedDAGsMap := make(map[int64]bool)
	finalizedDAGToStepCount := make(map[uuid.UUID]int64)

	for _, dag := range notFinalizedDags {
		if dag.StepCount != dag.TaskCount {
			notFinalizedDAGsMap[dag.ID] = true
		} else {
			rootId := dag.ExternalID
			finalizedDAGToStepCount[rootId] = dag.StepCount
		}
	}

	candidateFinalizedRootExternalIds := make(map[uuid.UUID]bool, 0)

	for _, task := range flattenedTasks {
		candidateFinalizedRootExternalIds[task.WorkflowRunExternalID] = true
	}

	// iterate through tasks one last time
	for _, task := range flattenedTasks {
		rootId := task.WorkflowRunExternalID

		// if root is already non-finalized, skip
		if !candidateFinalizedRootExternalIds[rootId] {
			continue
		}

		if enumerables.HasKey(notFinalizedMap, task.ID) {
			candidateFinalizedRootExternalIds[rootId] = false
			continue
		}

		if task.DagID.Valid && notFinalizedDAGsMap[task.DagID.Int64] {
			candidateFinalizedRootExternalIds[rootId] = false
			continue
		}
	}

	finalizedRootExternalIds := make([]uuid.UUID, 0)

	for rootId, finalized := range candidateFinalizedRootExternalIds {
		if finalized {
			finalizedRootExternalIds = append(finalizedRootExternalIds, rootId)
		}
	}

	return finalizedRootExternalIds, finalizedDAGToStepCount, nil
}

func createTaskUniqueKey(t TaskIdInsertedAtRetryCount) string {
	return fmt.Sprintf("%d:%d", t.Id, t.RetryCount)
}

func createCompletionReportUniqueKey(report CompleteTaskOpts) string {
	if report.PayloadReferenceId == nil {
		return createTaskUniqueKey(*report.TaskIdInsertedAtRetryCount)
	}

	return fmt.Sprintf("%s:%s", createTaskUniqueKey(*report.TaskIdInsertedAtRetryCount), report.PayloadReferenceId)
}

func (r *TaskRepositoryImpl) CompleteTasks(ctx context.Context, tenantId uuid.UUID, tasks []CompleteTaskOpts) (*FinalizedTaskResponse, error) {
	ctx, span := telemetry.NewSpan(ctx, "TaskRepositoryImpl.CompleteTasks")
	defer span.End()

	// TODO: ADD BACK VALIDATION
	// if err := r.v.Validate(tasks); err != nil {
	// 	fmt.Println("FAILED VALIDATION HERE!!!")

	// 	return err
	// }

	taskIdRetryCounts := enumerables.Map(tasks, func(task CompleteTaskOpts) TaskIdInsertedAtRetryCount { return *task.TaskIdInsertedAtRetryCount })

	uniqueTaskIdRetryCounts := enumerables.UniqBy(taskIdRetryCounts, createTaskUniqueKey)

	conn, rollbackOpenTransactionAndRelease, err := r.acquireConnForBatchedTransaction(ctx, r.pool.ForTenant(tenantId))

	if err != nil {
		err = fmt.Errorf("failed to prepare tx: %w", err)
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to prepare tx")
		return nil, err
	}

	defer rollbackOpenTransactionAndRelease()

	pendingWrites := newWriteBatch()

	// release queue items
	releasedTasks, err := r.beginAndReleaseTasks(ctx, conn, pendingWrites, tenantId, uniqueTaskIdRetryCounts)

	if err != nil {
		err = fmt.Errorf("failed to release tasks: %w", err)
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to release tasks")
		return nil, err
	}

	if len(uniqueTaskIdRetryCounts) != len(releasedTasks) {
		return nil, fmt.Errorf("failed to release all tasks")
	}

	releasedTasksByKey := make(map[string]*sqlcv1.ReleaseTasksRow, len(releasedTasks))

	for i, releasedTask := range releasedTasks {
		releasedTasksByKey[createTaskUniqueKey(uniqueTaskIdRetryCounts[i])] = releasedTask
	}

	// the SDKs retry failed completion sends, so one attempt can be reported more than once, and the
	// dispatcher gives each report a new payload reference. OLAP may keep any of those references, so
	// every report with a distinct reference gets its own completion event and stored payload
	uniqueReports := enumerables.UniqBy(tasks, createCompletionReportUniqueKey)

	reportTaskIdRetryCounts := make([]TaskIdInsertedAtRetryCount, len(uniqueReports))
	releasedTaskPerReport := make([]*sqlcv1.ReleaseTasksRow, len(uniqueReports))
	outputs := make([][]byte, len(uniqueReports))
	payloadReferenceIds := make([]*uuid.UUID, len(uniqueReports))

	for i, report := range uniqueReports {
		releasedTask := releasedTasksByKey[createTaskUniqueKey(*report.TaskIdInsertedAtRetryCount)]

		reportTaskIdRetryCounts[i] = *report.TaskIdInsertedAtRetryCount
		releasedTaskPerReport[i] = releasedTask
		outputs[i] = NewCompletedTaskOutputEvent(releasedTask, report.Output).Bytes()
		payloadReferenceIds[i] = report.PayloadReferenceId
	}

	internalEvents, satisfiedEntries, err := r.createTaskEventsAfterRelease(
		ctx,
		conn,
		pendingWrites,
		tenantId,
		reportTaskIdRetryCounts,
		outputs,
		payloadReferenceIds,
		releasedTaskPerReport,
		sqlcv1.V1TaskEventTypeCOMPLETED,
	)

	if err != nil {
		err = fmt.Errorf("failed to create task events after release: %w", err)
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to create task events after release")
		return nil, err
	}

	// commit the transaction
	if err := pendingWrites.sendWithCommit(ctx, conn); err != nil {
		err = fmt.Errorf("failed to commit transaction: %w", err)
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to commit transaction")
		return nil, err
	}

	return &FinalizedTaskResponse{
		ReleasedTasks:                   releasedTasks,
		InternalEvents:                  internalEvents,
		SatisfiedDurableEventLogEntries: satisfiedEntries,
	}, nil
}

func (r *TaskRepositoryImpl) FailTasks(ctx context.Context, tenantId uuid.UUID, failureOpts []FailTaskOpts) (*FailTasksResponse, error) {
	db := r.pool.ForTenant(tenantId)

	ctx, span := telemetry.NewSpan(ctx, "TaskRepositoryImpl.FailTasks")
	defer span.End()

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, db, r.l)

	if err != nil {
		err = fmt.Errorf("failed to prepare tx: %w", err)
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to prepare tx")
		return nil, err
	}

	defer rollback()

	res, err := r.failTasksTx(ctx, tx, tenantId, failureOpts)

	if err != nil {
		err = fmt.Errorf("failed to fail tasks: %w", err)
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to fail tasks")
		return nil, err
	}

	// commit the transaction
	if err := commit(ctx); err != nil {
		err = fmt.Errorf("failed to commit transaction: %w", err)
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to commit transaction")
		return nil, err
	}

	return res, nil
}

func (r *TaskRepositoryImpl) failTasksTx(ctx context.Context, tx sqlcv1.DBTX, tenantId uuid.UUID, failureOpts []FailTaskOpts) (*FailTasksResponse, error) {
	// TODO: ADD BACK VALIDATION
	// if err := r.v.Validate(tasks); err != nil {
	// 	fmt.Println("FAILED VALIDATION HERE!!!")

	// 	return err
	// }

	ctx, span := telemetry.NewSpan(ctx, "tasks_repository_impl.fail_tasks_tx")
	defer span.End()

	tasks := make([]TaskIdInsertedAtRetryCount, len(failureOpts))
	errorMessageByTaskKey := make(map[string]string, len(failureOpts))
	appFailureTaskIds := make([]int64, 0)
	appFailureTaskInsertedAts := make([]pgtype.Timestamptz, 0)
	appFailureTaskRetryCounts := make([]int32, 0)
	appFailureIsNonRetryableStatuses := make([]bool, 0)

	retryAfterTaskIds := make([]int64, 0)
	retryAfterTaskInsertedAts := make([]pgtype.Timestamptz, 0)
	retryAfterTaskRetryCounts := make([]int32, 0)
	retryAfterMs := make([]int64, 0)

	internalFailureTaskIds := make([]int64, 0)
	internalFailureInsertedAts := make([]pgtype.Timestamptz, 0)
	internalFailureTaskRetryCounts := make([]int32, 0)

	for i, failureOpt := range failureOpts {
		tasks[i] = *failureOpt.TaskIdInsertedAtRetryCount
		errorMessageByTaskKey[fmt.Sprintf("%d:%d", failureOpt.Id, failureOpt.RetryCount)] = failureOpt.ErrorMessage

		switch {
		case failureOpt.IsAppError && !failureOpt.IsNonRetryable && failureOpt.RetryAfter != nil:
			retryAfterTaskIds = append(retryAfterTaskIds, failureOpt.Id)
			retryAfterTaskInsertedAts = append(retryAfterTaskInsertedAts, failureOpt.InsertedAt)
			retryAfterTaskRetryCounts = append(retryAfterTaskRetryCounts, failureOpt.RetryCount)
			retryAfterMs = append(retryAfterMs, failureOpt.RetryAfter.Milliseconds())
		case failureOpt.IsAppError:
			appFailureTaskIds = append(appFailureTaskIds, failureOpt.Id)
			appFailureTaskInsertedAts = append(appFailureTaskInsertedAts, failureOpt.InsertedAt)
			appFailureTaskRetryCounts = append(appFailureTaskRetryCounts, failureOpt.RetryCount)
			appFailureIsNonRetryableStatuses = append(appFailureIsNonRetryableStatuses, failureOpt.IsNonRetryable)
		default:
			internalFailureTaskIds = append(internalFailureTaskIds, failureOpt.Id)
			internalFailureInsertedAts = append(internalFailureInsertedAts, failureOpt.InsertedAt)
			internalFailureTaskRetryCounts = append(internalFailureTaskRetryCounts, failureOpt.RetryCount)
		}
	}

	tasks = enumerables.UniqBy(tasks, createTaskUniqueKey)

	retriedTasks := make([]RetriedTask, 0)

	// write app failures
	if len(appFailureTaskIds) > 0 {
		span.SetAttributes(
			attribute.KeyValue{
				Key:   "tasks_repository_impl.fail_tasks_tx.fail_task_app_failure.batch_size",
				Value: attribute.IntValue(len(appFailureTaskIds)),
			},
		)
		appFailureTaskInsertedAtBounds := sqlchelpers.PartitionPruningTimeBounds(appFailureTaskInsertedAts)

		appFailureRetries, err := r.queries.FailTaskAppFailure(ctx, tx, sqlcv1.FailTaskAppFailureParams{
			Tenantid:          tenantId,
			Taskids:           appFailureTaskIds,
			Taskinsertedats:   appFailureTaskInsertedAts,
			Mintaskinsertedat: appFailureTaskInsertedAtBounds.Min,
			Maxtaskinsertedat: appFailureTaskInsertedAtBounds.Max,
			Taskretrycounts:   appFailureTaskRetryCounts,
			Isnonretryables:   appFailureIsNonRetryableStatuses,
		})

		if err != nil {
			return nil, err
		}

		for _, task := range appFailureRetries {
			retriedTasks = append(retriedTasks, RetriedTask{
				TaskIdInsertedAtRetryCount: &TaskIdInsertedAtRetryCount{
					Id:         task.ID,
					InsertedAt: task.InsertedAt,
					RetryCount: task.RetryCount,
				},
				IsAppError:         true,
				AppRetryCount:      task.AppRetryCount,
				RetryBackoffFactor: task.RetryBackoffFactor,
				RetryMaxBackoff:    task.RetryMaxBackoff,
			},
			)
		}
	}

	// write retry-after failures
	if len(retryAfterTaskIds) > 0 {
		span.SetAttributes(
			attribute.KeyValue{
				Key:   "tasks_repository_impl.fail_tasks_tx.fail_task_retry_after.batch_size",
				Value: attribute.IntValue(len(retryAfterTaskIds)),
			},
		)
		retryAfterTaskInsertedAtBounds := sqlchelpers.PartitionPruningTimeBounds(retryAfterTaskInsertedAts)

		retryAfterRetries, err := r.queries.FailTaskRetryAfter(ctx, tx, sqlcv1.FailTaskRetryAfterParams{
			Tenantid:          tenantId,
			Taskids:           retryAfterTaskIds,
			Taskinsertedats:   retryAfterTaskInsertedAts,
			Mintaskinsertedat: retryAfterTaskInsertedAtBounds.Min,
			Maxtaskinsertedat: retryAfterTaskInsertedAtBounds.Max,
			Taskretrycounts:   retryAfterTaskRetryCounts,
			Retryafterms:      retryAfterMs,
		})

		if err != nil {
			return nil, err
		}

		for _, task := range retryAfterRetries {
			retryAfter := task.RetryAfter.Time

			retriedTasks = append(retriedTasks, RetriedTask{
				TaskIdInsertedAtRetryCount: &TaskIdInsertedAtRetryCount{
					Id:         task.ID,
					InsertedAt: task.InsertedAt,
					RetryCount: task.RetryCount,
				},
				IsAppError:    true,
				AppRetryCount: task.AppRetryCount,
				RetryAfter:    &retryAfter,
			})
		}
	}

	// write internal failures
	if len(internalFailureTaskIds) > 0 {
		span.SetAttributes(
			attribute.KeyValue{
				Key:   "tasks_repository_impl.fail_tasks_tx.fail_task_internal_failure.batch_size",
				Value: attribute.IntValue(len(internalFailureTaskIds)),
			},
		)
		internalFailureTaskInsertedAtBounds := sqlchelpers.PartitionPruningTimeBounds(internalFailureInsertedAts)

		internalFailureRetries, err := r.queries.FailTaskInternalFailure(ctx, tx, sqlcv1.FailTaskInternalFailureParams{
			Tenantid:           tenantId,
			Taskids:            internalFailureTaskIds,
			Taskinsertedats:    internalFailureInsertedAts,
			Mintaskinsertedat:  internalFailureTaskInsertedAtBounds.Min,
			Maxtaskinsertedat:  internalFailureTaskInsertedAtBounds.Max,
			Taskretrycounts:    internalFailureTaskRetryCounts,
			Maxinternalretries: r.maxInternalRetryCount,
		})

		if err != nil {
			return nil, err
		}

		for _, task := range internalFailureRetries {
			retriedTasks = append(retriedTasks, RetriedTask{
				TaskIdInsertedAtRetryCount: &TaskIdInsertedAtRetryCount{
					Id:         task.ID,
					InsertedAt: task.InsertedAt,
					RetryCount: task.RetryCount,
				},
			})
		}
	}

	// release queue items
	// NOTE: it's important that we do this after we've written the retries, as some of the triggers for concurrency
	// slots case on the retry queue item's existence.
	releasedTasks, err := r.releaseTasks(ctx, tx, tenantId, tasks)

	if err != nil {
		return nil, err
	}

	outputs := make([][]byte, len(releasedTasks))

	for i, releasedTask := range releasedTasks {
		errMsg := errorMessageByTaskKey[fmt.Sprintf("%d:%d", releasedTask.ID, releasedTask.RetryCount)]
		out := NewFailedTaskOutputEvent(releasedTask, errMsg).Bytes()

		outputs[i] = out
	}

	pendingWrites := newWriteBatch()

	internalEvents, satisfiedEntries, err := r.createTaskEventsAfterRelease(
		ctx,
		tx,
		pendingWrites,
		tenantId,
		tasks,
		outputs,
		nil,
		releasedTasks,
		sqlcv1.V1TaskEventTypeFAILED,
	)

	if err != nil {
		return nil, err
	}

	if err := pendingWrites.send(ctx, tx); err != nil {
		return nil, err
	}

	return &FailTasksResponse{
		FinalizedTaskResponse: &FinalizedTaskResponse{
			ReleasedTasks:                   releasedTasks,
			InternalEvents:                  internalEvents,
			SatisfiedDurableEventLogEntries: satisfiedEntries,
		},
		RetriedTasks: retriedTasks,
	}, nil
}

func (r *TaskRepositoryImpl) ListFinalizedWorkflowRuns(ctx context.Context, tenantId uuid.UUID, rootExternalIds []uuid.UUID) ([]*ListFinalizedWorkflowRunsResponse, error) {
	db := r.pool.ForTenant(tenantId)

	start := time.Now()
	checkpoint := time.Now()

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, db, r.l)

	if err != nil {
		return nil, err
	}

	defer rollback()

	externalIdsToEvents := make(map[uuid.UUID][]*TaskOutputEvent)

	tasks, err := r.lookupExternalIds(ctx, tx, tenantId, rootExternalIds)

	if err != nil {
		return nil, err
	}

	durLookup := time.Since(checkpoint)
	checkpoint = time.Now()

	finalizedRootIds, rootIdToStepCounts, err := r.verifyAllTasksFinalized(ctx, tx, tenantId, tasks)

	if err != nil {
		return nil, err
	}

	durVerify := time.Since(checkpoint)
	checkpoint = time.Now()

	finalizedRootIdsSet := make(map[uuid.UUID]bool)
	for _, rootId := range finalizedRootIds {
		finalizedRootIdsSet[rootId] = true
	}

	taskExternalIds := make([]uuid.UUID, 0, len(tasks))
	taskExternalIdsToRootIds := make(map[uuid.UUID]uuid.UUID)

	for _, task := range tasks {
		rootId := task.WorkflowRunExternalID
		taskExternalId := task.ExternalID

		if finalizedRootIdsSet[rootId] {
			taskExternalIds = append(taskExternalIds, taskExternalId)
			taskExternalIdsToRootIds[taskExternalId] = rootId
		}
	}

	if len(taskExternalIds) == 0 {
		if commitErr := commit(ctx); commitErr != nil {
			return nil, commitErr
		}
		return []*ListFinalizedWorkflowRunsResponse{}, nil
	}

	outputEvents, err := r.listTaskOutputEvents(ctx, tx, tenantId, taskExternalIds)

	if err != nil {
		return nil, err
	}

	durOutputEvents := time.Since(checkpoint)

	if err := commit(ctx); err != nil {
		return nil, err
	}

	taskExternalIdsHasOutputEvent := make(map[uuid.UUID]bool)

	// group the output events by their parent id
	for _, outputEvent := range outputEvents {
		rootId, ok := taskExternalIdsToRootIds[outputEvent.TaskExternalId]

		if !ok {
			r.l.Warn().Ctx(ctx).Msgf("could not find root id for task %s", outputEvent.TaskExternalId)
			continue
		}

		externalIdsToEvents[rootId] = append(externalIdsToEvents[rootId], outputEvent)
		taskExternalIdsHasOutputEvent[outputEvent.TaskExternalId] = true
	}

	// if tasks that we read originally don't have a TaskOutputEvent, they're not finalized, so set their root
	// ids in finalizedRootIdsSet to false (safety check for race conditions)
	for _, taskExternalId := range taskExternalIds {
		if !taskExternalIdsHasOutputEvent[taskExternalId] {
			rootId, ok := taskExternalIdsToRootIds[taskExternalId]

			if !ok {
				r.l.Warn().Ctx(ctx).Msgf("could not find root id for task %s", taskExternalId)
				continue
			}

			finalizedRootIdsSet[rootId] = false
		}
	}

	// look for finalized events...
	eventsForFinalizedRootIds := make(map[uuid.UUID][]*TaskOutputEvent)

	for _, rootId := range finalizedRootIds {
		if !finalizedRootIdsSet[rootId] {
			continue
		}

		events := externalIdsToEvents[rootId]

		// if the length of the rootId -> stepCount is less than the number of events, it's not finalized
		if _, ok := rootIdToStepCounts[rootId]; ok && rootIdToStepCounts[rootId] > int64(len(events)) {
			continue
		}

		eventsForFinalizedRootIds[rootId] = events
	}

	// put together response
	res := make([]*ListFinalizedWorkflowRunsResponse, 0, len(eventsForFinalizedRootIds))

	for rootId, events := range eventsForFinalizedRootIds {
		res = append(res, &ListFinalizedWorkflowRunsResponse{
			WorkflowRunId: rootId,
			OutputEvents:  events,
		})
	}

	if time.Since(start) > 100*time.Millisecond {
		r.l.Warn().Ctx(ctx).Dur(
			"lookup_duration",
			durLookup,
		).Dur(
			"verify_duration",
			durVerify,
		).Dur(
			"output_events_duration",
			durOutputEvents,
		).Dur("total_duration", time.Since(start)).Msgf("slow finalized workflow runs lookup")
	}

	return res, nil
}

func (r *TaskRepositoryImpl) CancelTasks(ctx context.Context, tenantId uuid.UUID, tasks []TaskIdInsertedAtRetryCount) (*FinalizedTaskResponse, error) {
	db := r.pool.ForTenant(tenantId)

	ctx, span := telemetry.NewSpan(ctx, "TaskRepositoryImpl.CancelTasks")
	defer span.End()

	// TODO: ADD BACK VALIDATION
	// if err := r.v.Validate(tasks); err != nil {
	// 	fmt.Println("FAILED VALIDATION HERE!!!")

	// 	return err
	// }

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, db, r.l)

	if err != nil {
		err = fmt.Errorf("failed to prepare tx: %w", err)
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to prepare tx")
		return nil, err
	}

	defer rollback()

	// release queue items
	res, err := r.cancelTasks(ctx, tx, tenantId, tasks)

	if err != nil {
		err = fmt.Errorf("failed to cancel tasks: %w", err)
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to cancel tasks")
		return nil, err
	}

	// commit the transaction
	if err := commit(ctx); err != nil {
		err = fmt.Errorf("failed to commit transaction: %w", err)
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to commit transaction")
		return nil, err
	}

	return res, nil
}

func (r *sharedRepository) cancelTasks(ctx context.Context, dbtx sqlcv1.DBTX, tenantId uuid.UUID, tasks []TaskIdInsertedAtRetryCount) (*FinalizedTaskResponse, error) {
	// get a unique set of task ids and retry counts
	tasks = enumerables.UniqBy(tasks, createTaskUniqueKey)

	// release queue items
	releasedTasks, err := r.releaseTasks(ctx, dbtx, tenantId, tasks)

	if err != nil {
		return nil, err
	}

	outputs := make([][]byte, len(releasedTasks))

	for i, releasedTask := range releasedTasks {
		out := NewCancelledTaskOutputEvent(releasedTask).Bytes()

		outputs[i] = out
	}

	pendingWrites := newWriteBatch()

	internalEvents, satisfiedEntries, err := r.createTaskEventsAfterRelease(
		ctx,
		dbtx,
		pendingWrites,
		tenantId,
		tasks,
		outputs,
		nil,
		releasedTasks,
		sqlcv1.V1TaskEventTypeCANCELLED,
	)

	if err != nil {
		return nil, err
	}

	if err := pendingWrites.send(ctx, dbtx); err != nil {
		return nil, err
	}

	return &FinalizedTaskResponse{
		ReleasedTasks:                   releasedTasks,
		InternalEvents:                  internalEvents,
		SatisfiedDurableEventLogEntries: satisfiedEntries,
	}, nil
}

func (r *TaskRepositoryImpl) ListTasks(ctx context.Context, tenantId uuid.UUID, tasks []int64) ([]*sqlcv1.V1Task, error) {
	db := r.pool.ForTenant(tenantId)

	return r.listTasks(ctx, db, tenantId, tasks)
}

func (r *sharedRepository) listTasks(ctx context.Context, dbtx sqlcv1.DBTX, tenantId uuid.UUID, tasks []int64) ([]*sqlcv1.V1Task, error) {
	rows, err := r.queries.ListTasks(ctx, dbtx, sqlcv1.ListTasksParams{
		TenantID: tenantId,
		Ids:      tasks,
	})
	if err != nil {
		return nil, err
	}

	result := make([]*sqlcv1.V1Task, 0, len(rows))

	for _, row := range rows {
		if row == nil {
			continue
		}

		result = append(result, row)
	}

	return result, nil
}

type TasksForDispatch struct {
	Tasks       []*sqlcv1.V1Task
	Runtimes    map[int64]*sqlcv1.V1TaskRuntime
	PayloadRows []*sqlcv1.V1Payload
}

func (r *TaskRepositoryImpl) ListTasksForDispatch(ctx context.Context, tenantId uuid.UUID, tasks []int64) (*TasksForDispatch, error) {
	rows, err := r.queries.ListTasksForDispatch(ctx, r.pool.ForTenant(tenantId), tenantId, enumerables.Uniq(tasks))

	if err != nil {
		return nil, err
	}

	return tasksForDispatchFromRows(rows), nil
}

// tasksForDispatchFromRows dedupes payload rows because tasks sharing a payload_reference_id each get
// their own copy of the row, and Resolve would map every referrer once per copy.
func tasksForDispatchFromRows(rows []*sqlcv1.ListTasksForDispatchRow) *TasksForDispatch {
	res := &TasksForDispatch{
		Tasks:       make([]*sqlcv1.V1Task, 0, len(rows)),
		Runtimes:    make(map[int64]*sqlcv1.V1TaskRuntime, len(rows)),
		PayloadRows: make([]*sqlcv1.V1Payload, 0, len(rows)),
	}

	seenTasks := make(map[int64]struct{}, len(rows))
	seenPayloadRows := make(map[PayloadUniqueKey]struct{}, len(rows))

	for _, row := range rows {
		task := &row.V1Task

		if row.V1Payload != nil {
			key := payloadUniqueKeyFromRow(row.V1Payload)

			if _, seen := seenPayloadRows[key]; !seen {
				seenPayloadRows[key] = struct{}{}
				res.PayloadRows = append(res.PayloadRows, row.V1Payload)
			}
		}

		if _, seen := seenTasks[task.ID]; seen {
			continue
		}

		seenTasks[task.ID] = struct{}{}
		res.Tasks = append(res.Tasks, task)
		res.Runtimes[task.ID] = &row.V1TaskRuntime
	}

	return res
}

func (r *TaskRepositoryImpl) ListDurableOrchestratorChildOutputEvents(ctx context.Context, tenantId, orchestratorExternalId uuid.UUID) ([]*TaskOutputEvent, error) {
	db := r.pool.ForTenant(tenantId)

	childExternalIds, err := r.queries.ListDurableOrchestratorChildTaskExternalIds(ctx, db, []uuid.UUID{orchestratorExternalId})

	if err != nil {
		return nil, fmt.Errorf("failed to list durable orchestrator child task external ids: %w", err)
	}

	if len(childExternalIds) == 0 {
		return nil, nil
	}

	return r.listTaskOutputEvents(ctx, db, tenantId, childExternalIds)
}

func (r *TaskRepositoryImpl) ListDurableOrchestratorChildExternalIds(ctx context.Context, tenantId, orchestratorExternalId uuid.UUID) ([]uuid.UUID, error) {
	db := r.pool.ForTenant(tenantId)

	return r.queries.ListDurableOrchestratorChildTaskExternalIds(ctx, db, []uuid.UUID{orchestratorExternalId})
}

func (r *TaskRepositoryImpl) ListUnfinishedDurableOrchestratorChildren(ctx context.Context, tenantId uuid.UUID, orchestratorExternalIds []uuid.UUID) ([]TaskIdInsertedAtRetryCount, error) {
	db := r.pool.ForTenant(tenantId)

	rows, err := r.queries.ListUnfinishedDurableOrchestratorChildren(ctx, db, sqlcv1.ListUnfinishedDurableOrchestratorChildrenParams{
		Tenantid:                tenantId,
		Orchestratorexternalids: orchestratorExternalIds,
	})

	if err != nil {
		return nil, err
	}

	children := make([]TaskIdInsertedAtRetryCount, len(rows))

	for i, row := range rows {
		children[i] = TaskIdInsertedAtRetryCount{
			Id:         row.ID,
			InsertedAt: row.InsertedAt,
			RetryCount: row.RetryCount,
		}
	}

	return children, nil
}

func (r *TaskRepositoryImpl) listTaskOutputEvents(ctx context.Context, tx sqlcv1.DBTX, tenantId uuid.UUID, taskExternalIds []uuid.UUID) ([]*TaskOutputEvent, error) {
	eventTypes := make([][]string, 0)

	for range taskExternalIds {
		eventTypes = append(eventTypes, []string{
			string(sqlcv1.V1TaskEventTypeCOMPLETED),
			string(sqlcv1.V1TaskEventTypeFAILED),
			string(sqlcv1.V1TaskEventTypeCANCELLED),
		})
	}

	matchedEvents, err := r.queries.ListMatchingTaskEvents(ctx, tx, sqlcv1.ListMatchingTaskEventsParams{
		Tenantid:        tenantId,
		Taskexternalids: taskExternalIds,
		Eventtypes:      eventTypes,
	})

	if err != nil {
		return nil, err
	}

	retrieveOpts := make([]PayloadRef[TaskCompletionEventShape], len(matchedEvents))
	retrieveOptsToEventData := make(map[PayloadRef[TaskCompletionEventShape]][]byte)
	matchedEventToRetrieveOpts := make(map[*sqlcv1.ListMatchingTaskEventsRow]PayloadRef[TaskCompletionEventShape])

	for i, event := range matchedEvents {
		opt := PayloadRef[TaskCompletionEventShape]{
			Id:                 event.ID,
			InsertedAt:         event.InsertedAt,
			TenantId:           tenantId,
			ExternalId:         event.ExternalID,
			PayloadReferenceId: event.PayloadReferenceID,
		}

		retrieveOpts[i] = opt
		retrieveOptsToEventData[opt] = event.Data
		matchedEventToRetrieveOpts[event] = opt
	}

	payloads, err := r.payloadStore.TaskCompletionEvents().Retrieve(ctx, tx, retrieveOpts...)

	if err != nil {
		return nil, err
	}

	res := make([]*TaskOutputEvent, 0, len(matchedEvents))

	for _, event := range matchedEvents {
		retrieveOpts := matchedEventToRetrieveOpts[event]
		payload := RetrievePayloadOrFallback(payloads, retrieveOpts, retrieveOptsToEventData[retrieveOpts])

		o, err := DecodeTaskCompletionEventPayload(payload)

		if err != nil {
			return nil, err
		}

		res = append(res, o)
	}

	return res, nil
}

func (r *TaskRepositoryImpl) ListTaskMetas(ctx context.Context, tenantId uuid.UUID, tasks []int64) ([]*sqlcv1.ListTaskMetasRow, error) {
	db := r.pool.ForTenant(tenantId)

	return r.queries.ListTaskMetas(ctx, db, sqlcv1.ListTaskMetasParams{
		TenantID: tenantId,
		Ids:      tasks,
	})
}

// DefaultTaskActivityGauge returns 1 if any of the tenant's queues has been active within the task retention
// period, and 0 otherwise. It queries the database on every call; callers that poll it from several places
// should share the result (see operation.NewSharedGauge).
func (r *TaskRepositoryImpl) DefaultTaskActivityGauge(ctx context.Context, tenantId string) (int, error) {
	today := time.Now().UTC()
	notBefore := today.Add(-1 * r.taskRetentionPeriod)
	tenantIdUuid, err := uuid.Parse(tenantId)
	if err != nil {
		return 0, err
	}

	hasActivity, err := r.queries.DefaultTaskActivityGauge(ctx, r.pool.ForTenant(tenantIdUuid), sqlcv1.DefaultTaskActivityGaugeParams{
		Tenantid:    tenantIdUuid,
		Activesince: sqlchelpers.TimestamptzFromTime(notBefore),
	})

	if err != nil {
		return 0, err
	}

	if hasActivity {
		return 1, nil
	}

	return 0, nil
}

func (r *TaskRepositoryImpl) ProcessTaskTimeouts(ctx context.Context, tenantId uuid.UUID) (*TimeoutTasksResponse, bool, error) {
	db := r.pool.ForTenant(tenantId)

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, db, r.l)

	if err != nil {
		return nil, false, err
	}

	defer rollback()

	limit := r.timeoutLimit

	// get task timeouts
	toTimeout, err := r.queries.ListTasksToTimeout(ctx, tx, sqlcv1.ListTasksToTimeoutParams{
		Tenantid: tenantId,
		Limit: pgtype.Int4{
			Int32: int32(limit), // #nosec G115 -- internal engine-configured limit, not attacker-controlled
			Valid: true,
		},
	})

	if err != nil {
		return nil, false, err
	}

	if len(toTimeout) == 0 {
		return &TimeoutTasksResponse{
			FailTasksResponse: &FailTasksResponse{
				FinalizedTaskResponse: &FinalizedTaskResponse{
					ReleasedTasks:  make([]*sqlcv1.ReleaseTasksRow, 0),
					InternalEvents: make([]InternalTaskEvent, 0),
				},
				RetriedTasks: make([]RetriedTask, 0),
			},
			TimeoutTasks: make([]*sqlcv1.ListTasksToTimeoutRow, 0),
		}, false, nil
	}

	// Check for batched tasks and collect all tasks in affected batches
	batchIdsToFail := make(map[uuid.UUID]bool)
	taskIdsToFail := make(map[string]bool) // key is "taskId:retryCount"

	for _, task := range toTimeout {
		taskKey := fmt.Sprintf("%d:%d", task.ID, task.RetryCount)
		taskIdsToFail[taskKey] = true

		// If this task is part of a batch, we need to fail the entire batch
		if task.BatchID != nil {
			batchId := task.BatchID
			if batchId != nil {
				batchIdsToFail[*batchId] = true
			}
		}
	}

	// For each batch that has a timed-out task, get all tasks in that batch and add them to the fail list
	for batchId := range batchIdsToFail {
		batchTasks, err := r.queries.ListTasksInBatch(ctx, tx, sqlcv1.ListTasksInBatchParams{
			Tenantid: tenantId,
			Batchid:  batchId,
		})

		if err != nil {
			return nil, false, fmt.Errorf("failed to list tasks in batch %s: %w", batchId, err)
		}

		// Add all tasks in the batch to the timeout list if not already present
		for _, batchTask := range batchTasks {
			taskKey := fmt.Sprintf("%d:%d", batchTask.ID, batchTask.RetryCount)
			if !taskIdsToFail[taskKey] {
				taskIdsToFail[taskKey] = true

				// Add to toTimeout list for cancellation signals
				toTimeout = append(toTimeout, &sqlcv1.ListTasksToTimeoutRow{
					ID:            batchTask.ID,
					InsertedAt:    batchTask.InsertedAt,
					RetryCount:    batchTask.RetryCount,
					ExternalID:    batchTask.ExternalID,
					WorkflowRunID: batchTask.WorkflowRunID,
					WorkerID:      batchTask.WorkerID,
					StepTimeout:   "batch timeout",
				})
			}
		}
	}

	// parse into FailTaskOpts
	failOpts := make([]FailTaskOpts, 0, len(toTimeout))

	for _, task := range toTimeout {
		errorMsg := fmt.Sprintf("Task exceeded timeout of %s", task.StepTimeout)
		if task.BatchID != nil {
			errorMsg = fmt.Sprintf("Task failed due to batch timeout, exceeded timeout of %s", task.StepTimeout)
		}

		failOpts = append(failOpts, FailTaskOpts{
			TaskIdInsertedAtRetryCount: &TaskIdInsertedAtRetryCount{
				Id:         task.ID,
				InsertedAt: task.InsertedAt,
				RetryCount: task.RetryCount,
			},
			IsAppError:     true,
			ErrorMessage:   errorMsg,
			IsNonRetryable: false,
		})
	}

	// fail the tasks
	failResp, err := r.failTasksTx(ctx, tx, tenantId, failOpts)

	if err != nil {
		return nil, false, err
	}

	// commit the transaction
	if err := commit(ctx); err != nil {
		return nil, false, err
	}

	return &TimeoutTasksResponse{
		FailTasksResponse: failResp,
		TimeoutTasks:      toTimeout,
	}, len(toTimeout) == limit, nil
}

const ReachedMaxReassignmentsErrorMessage = "Task reached its maximum reassignment count"

// reassignmentsPausedLogSampler keeps the paused line to one per minute per process; the poll
// that emits it runs every second for every tenant.
var reassignmentsPausedLogSampler = &zerolog.BurstSampler{Burst: 1, Period: time.Minute}

func (r *TaskRepositoryImpl) ProcessTaskReassignments(ctx context.Context, tenantId uuid.UUID) (*FailTasksResponse, bool, error) {
	db := r.pool.ForTenant(tenantId)

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, db, r.l)

	if err != nil {
		return nil, false, err
	}

	defer rollback()

	// Reassignment reads worker heartbeats as proof of life, which only holds while the engine
	// could record them. After a database outage every healthy worker's heartbeat is stale, and
	// reassigning then would run their tasks a second time.
	recording, err := r.queries.HasDispatcherHeartbeatingThroughout(ctx, tx)

	if err != nil {
		return nil, false, err
	}

	if !recording {
		prometheus.ReassignmentsPaused.Inc()

		pl := r.l.Sample(reassignmentsPausedLogSampler)
		pl.Warn().Ctx(ctx).Msg("task reassignment is paused: no dispatcher has recorded heartbeats without a gap for the last minute")

		return &FailTasksResponse{
			FinalizedTaskResponse: &FinalizedTaskResponse{
				ReleasedTasks:  make([]*sqlcv1.ReleaseTasksRow, 0),
				InternalEvents: make([]InternalTaskEvent, 0),
			},
			RetriedTasks: make([]RetriedTask, 0),
		}, false, nil
	}

	limit := r.reassignLimit

	toReassign, err := r.queries.ListTasksToReassign(ctx, tx, sqlcv1.ListTasksToReassignParams{
		Tenantid: tenantId,
		Limit: pgtype.Int4{
			Int32: int32(limit), // #nosec G115 -- internal engine-configured limit, not attacker-controlled
			Valid: true,
		},
	})

	if err != nil {
		return nil, false, err
	}

	if len(toReassign) == 0 {
		return &FailTasksResponse{
			FinalizedTaskResponse: &FinalizedTaskResponse{
				ReleasedTasks:  make([]*sqlcv1.ReleaseTasksRow, 0),
				InternalEvents: make([]InternalTaskEvent, 0),
			},
			RetriedTasks: make([]RetriedTask, 0),
		}, false, nil
	}

	// parse into FailTaskOpts
	failOpts := make([]FailTaskOpts, 0, len(toReassign))
	reasonByTaskId := make(map[int64]string, len(toReassign))

	for _, task := range toReassign {
		failOpts = append(failOpts, FailTaskOpts{
			TaskIdInsertedAtRetryCount: &TaskIdInsertedAtRetryCount{
				Id:         task.ID,
				InsertedAt: task.InsertedAt,
				RetryCount: task.RetryCount,
			},
			IsAppError:     false,
			IsNonRetryable: false,
			ErrorMessage:   ReachedMaxReassignmentsErrorMessage,
		})

		reasonByTaskId[task.ID] = task.Reason
	}

	// fail the tasks
	res, err := r.failTasksTx(ctx, tx, tenantId, failOpts)

	if err != nil {
		return nil, false, err
	}

	// commit the transaction
	if err := commit(ctx); err != nil {
		return nil, false, err
	}

	res.ReassignmentReasonByTaskId = reasonByTaskId

	return res, len(toReassign) >= limit, nil
}

func (r *TaskRepositoryImpl) MarkTaskRuntimesAcked(ctx context.Context, tenantId uuid.UUID, tasks []TaskIdInsertedAtRetryCount) error {
	if len(tasks) == 0 {
		return nil
	}

	taskIds := make([]int64, len(tasks))
	taskInsertedAts := make([]pgtype.Timestamptz, len(tasks))
	retryCounts := make([]int32, len(tasks))

	for i, task := range tasks {
		taskIds[i] = task.Id
		taskInsertedAts[i] = task.InsertedAt
		retryCounts[i] = task.RetryCount
	}

	return r.queries.MarkTaskRuntimesAcked(ctx, r.pool.ForTenant(tenantId), sqlcv1.MarkTaskRuntimesAckedParams{
		Tenantid:        tenantId,
		Taskids:         taskIds,
		Taskinsertedats: taskInsertedAts,
		Retrycounts:     retryCounts,
	})
}

func (r *TaskRepositoryImpl) ExpirePausedWorkflowQueueItems(ctx context.Context, tenantId uuid.UUID) (*FinalizedTaskResponse, bool, error) {
	db := r.pool.ForTenant(tenantId)

	const batchSize = 1000

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, db, r.l)

	if err != nil {
		return nil, false, err
	}

	defer rollback()

	expiredItems, err := r.queries.ListExpiredPausedWorkflowQueueItems(ctx, tx, sqlcv1.ListExpiredPausedWorkflowQueueItemsParams{
		Tenantid:  tenantId,
		Batchsize: batchSize,
	})

	if err != nil {
		return nil, false, fmt.Errorf("error listing expired v1_paused_workflow_queue_items: %w", err)
	}

	if len(expiredItems) == 0 {
		return &FinalizedTaskResponse{
			ReleasedTasks:  make([]*sqlcv1.ReleaseTasksRow, 0),
			InternalEvents: make([]InternalTaskEvent, 0),
		}, false, nil
	}

	tasks := make([]TaskIdInsertedAtRetryCount, 0, len(expiredItems))

	for _, item := range expiredItems {
		tasks = append(tasks, TaskIdInsertedAtRetryCount{
			Id:         item.TaskID,
			InsertedAt: item.TaskInsertedAt,
			RetryCount: item.RetryCount,
		})
	}

	res, err := r.cancelTasks(ctx, tx, tenantId, tasks)

	if err != nil {
		return nil, false, fmt.Errorf("error cancelling expired paused workflow queue items: %w", err)
	}

	if err := commit(ctx); err != nil {
		return nil, false, err
	}

	return res, len(expiredItems) == batchSize, nil
}

func (r *TaskRepositoryImpl) ProcessTaskRetryQueueItems(ctx context.Context, tenantId uuid.UUID) ([]*sqlcv1.V1RetryQueueItem, bool, error) {
	db := r.pool.ForTenant(tenantId)

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, db, r.l)

	if err != nil {
		return nil, false, err
	}

	defer rollback()

	limit := r.retryQueueLimit

	// get task reassignments
	res, err := r.queries.ProcessRetryQueueItems(ctx, tx, sqlcv1.ProcessRetryQueueItemsParams{
		Tenantid: tenantId,
		Limit: pgtype.Int4{
			Int32: int32(limit), // #nosec G115 -- internal engine-configured limit, not attacker-controlled
			Valid: true,
		},
	})

	if err != nil {
		return nil, false, err
	}

	// commit the transaction
	if err := commit(ctx); err != nil {
		return nil, false, err
	}

	return res, len(res) == limit, nil
}

type durableSleepEventData struct {
	SleepDuration string `json:"sleep_duration"`
}

func (r *TaskRepositoryImpl) ProcessDurableSleeps(ctx context.Context, tenantId uuid.UUID) (*EventMatchResults, bool, error) {
	db := r.pool.ForTenant(tenantId)

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, db, r.l)

	if err != nil {
		return nil, false, err
	}

	defer rollback()

	limit := r.durableSleepLimit

	emitted, err := r.queries.PopDurableSleep(ctx, tx, sqlcv1.PopDurableSleepParams{
		TenantID: tenantId,
		Limit:    pgtype.Int4{Int32: int32(limit), Valid: true}, // #nosec G115 -- internal engine-configured limit, not attacker-controlled
	})

	if err != nil {
		return nil, false, err
	}

	// each emitted item becomes a candidate event match for internal events
	events := make([]CandidateEventMatch, 0, len(emitted))

	for _, sleep := range emitted {
		data, err := json.Marshal(durableSleepEventData{
			SleepDuration: sleep.SleepDuration,
		})

		if err != nil {
			return nil, false, err
		}

		events = append(events, CandidateEventMatch{
			ID:             uuid.New(),
			EventTimestamp: time.Now(),
			Key:            getDurableSleepEventKey(sleep.ID),
			Data:           data,
		})
	}

	results, err := r.processEventMatches(ctx, tx, tenantId, events, sqlcv1.V1EventTypeINTERNAL)

	if err != nil {
		return nil, false, err
	}

	storePayloadOpts := createdTaskStorePayloadOpts(results.CreatedTasks)

	if len(storePayloadOpts) > 0 {
		err = r.payloadStore.Store(ctx, tx, storePayloadOpts...)

		if err != nil {
			return nil, false, fmt.Errorf("failed to store payloads for created tasks for durable sleep matches: %w", err)
		}
	}

	if err := commit(ctx); err != nil {
		return nil, false, err
	}

	return results, len(emitted) == limit, nil
}

func (r *TaskRepositoryImpl) GetQueueCounts(ctx context.Context, tenantId uuid.UUID) (map[string]interface{}, error) {
	counts, err := r.getFIFOQueuedCounts(ctx, tenantId)

	if err != nil {
		return nil, err
	}

	concurrencyCounts, err := r.getConcurrencyQueuedCounts(ctx, tenantId)

	if err != nil {
		return nil, err
	}

	res := make(map[string]interface{})

	for k, v := range counts {
		res[k] = v
	}

	for k, v := range concurrencyCounts {
		res[k] = v
	}

	return res, nil
}

func (r *TaskRepositoryImpl) GetQueueSizes(ctx context.Context, tenantId uuid.UUID) ([]*sqlcv1.GetQueueSizesRow, error) {
	db := r.pool.ForTenant(tenantId)

	return r.queries.GetQueueSizes(ctx, db, tenantId)
}

// PrometheusMetadataKeyPrefix is the additional metadata key prefix which opts a key into
// the metadata queue size gauge. Unprefixed keys are unbounded in practice (per-run ids
// and the like) and blow up series cardinality, so only explicitly prefixed keys are
// exported.
const PrometheusMetadataKeyPrefix = "prom_"

// additionalMetadataKeysReadFromTaskColumn returns the prom_ keys of a task's additional metadata, the only keys
// read straight from v1_task.additional_metadata (GetQueueSizesByMetadata aggregates them in SQL), and whether
// the metadata has any other key. Every triggered task carries a traceparent, so nearly every task has one.
func additionalMetadataKeysReadFromTaskColumn(additionalMetadata []byte) (promKeys []byte, hasOtherKeys bool) {
	if len(additionalMetadata) == 0 {
		return nil, false
	}

	keys := make(map[string]json.RawMessage)

	if err := json.Unmarshal(additionalMetadata, &keys); err != nil {
		return nil, true
	}

	for key := range keys {
		if !strings.HasPrefix(key, PrometheusMetadataKeyPrefix) {
			hasOtherKeys = true
			delete(keys, key)
		}
	}

	if !hasOtherKeys {
		return additionalMetadata, false
	}

	if len(keys) == 0 {
		return nil, true
	}

	promKeys, err := json.Marshal(keys)

	if err != nil {
		return nil, true
	}

	return promKeys, true
}

func (r *TaskRepositoryImpl) GetQueueSizesByMetadata(ctx context.Context, tenantId uuid.UUID) ([]*sqlcv1.GetQueueSizesByMetadataRow, error) {
	db := r.pool.ForTenant(tenantId)

	return r.queries.GetQueueSizesByMetadata(ctx, db, sqlcv1.GetQueueSizesByMetadataParams{
		Tenantid:  tenantId,
		Keyprefix: PrometheusMetadataKeyPrefix,
	})
}

func (r *TaskRepositoryImpl) getFIFOQueuedCounts(ctx context.Context, tenantId uuid.UUID) (map[string]interface{}, error) {
	db := r.pool.ForTenant(tenantId)

	counts, err := r.queries.GetQueuedCounts(ctx, db, tenantId)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return map[string]interface{}{}, nil
		}

		return nil, err
	}

	return enumerables.ToMap(
		counts,
		func(count *sqlcv1.GetQueuedCountsRow) string { return count.Queue },
		func(count *sqlcv1.GetQueuedCountsRow) interface{} { return int(count.Count) },
	), nil
}

func (r *TaskRepositoryImpl) getConcurrencyQueuedCounts(ctx context.Context, tenantId uuid.UUID) (map[string]interface{}, error) {
	db := r.pool.ForTenant(tenantId)

	concurrencyCounts, err := r.queries.GetWorkflowConcurrencyQueueCounts(ctx, db, tenantId)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return map[string]interface{}{}, nil
		}

		return nil, err
	}

	res := make(map[string]interface{})

	for _, count := range concurrencyCounts {
		if _, ok := res[count.WorkflowName]; !ok {
			res[count.WorkflowName] = map[string]int{}
		}

		v := res[count.WorkflowName].(map[string]int)

		v[count.Key] = int(count.Count)

		res[count.WorkflowName] = v
	}

	return res, nil
}

func (r *TaskRepositoryImpl) RefreshTimeoutBy(ctx context.Context, tenantId uuid.UUID, opt RefreshTimeoutBy) (*sqlcv1.V1TaskRuntime, error) {
	db := r.pool.ForTenant(tenantId)

	if err := r.v.Validate(opt); err != nil {
		return nil, err
	}

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, db, r.l)

	if err != nil {
		return nil, err
	}

	defer rollback()

	res, err := r.queries.RefreshTimeoutBy(ctx, tx, sqlcv1.RefreshTimeoutByParams{
		Tenantid:           tenantId,
		Externalid:         opt.TaskExternalId,
		IncrementTimeoutBy: sqlchelpers.TextFromStr(opt.IncrementTimeoutBy),
	})

	if err != nil {
		return nil, err
	}

	if err := commit(ctx); err != nil {
		return nil, err
	}

	return res, nil
}

func (r *TaskRepositoryImpl) ReleaseSlot(ctx context.Context, tenantId, externalId uuid.UUID) (*sqlcv1.V1TaskRuntime, error) {
	db := r.pool.ForTenant(tenantId)

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, db, r.l)

	if err != nil {
		return nil, err
	}

	defer rollback()

	resp, err := r.queries.ManualSlotRelease(
		ctx,
		tx,
		sqlcv1.ManualSlotReleaseParams{
			Tenantid:   tenantId,
			Externalid: externalId,
		},
	)

	if err != nil {
		return nil, err
	}

	if err := commit(ctx); err != nil {
		return nil, err
	}

	return resp, nil
}

func (r *TaskRepositoryImpl) EvictTask(ctx context.Context, tenantId uuid.UUID, task TaskIdInsertedAtRetryCount) (*EvictTaskResult, error) {
	db := r.pool.ForTenant(tenantId)

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, db, r.l)

	if err != nil {
		return nil, err
	}

	defer rollback()

	_, err = r.queries.GetAndLockLogFilesWithBranchPoints(ctx, tx, sqlcv1.GetAndLockLogFilesWithBranchPointsParams{
		Durabletaskids:           []int64{task.Id},
		Durabletaskinsertedats:   []pgtype.Timestamptz{task.InsertedAt},
		Tenantids:                []uuid.UUID{tenantId},
		Mindurabletaskinsertedat: task.InsertedAt,
		Maxdurabletaskinsertedat: task.InsertedAt,
	})

	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	evicted, err := r.queries.EvictTask(ctx, tx, sqlcv1.EvictTaskParams{
		Tenantid:       tenantId,
		Taskid:         task.Id,
		Taskinsertedat: task.InsertedAt,
		Retrycount:     task.RetryCount,
	})

	if err != nil {
		return nil, err
	}

	if err := commit(ctx); err != nil {
		return nil, err
	}

	return &EvictTaskResult{
		WasEvicted:            evicted.Evicted > 0,
		HasUnsatisfiedEntries: evicted.HasUnsatisfiedDurableEvents,
	}, nil
}

func (r *TaskRepositoryImpl) RestoreEvictedTasks(ctx context.Context, tenantId uuid.UUID, tasks []TaskIdInsertedAtRetryCount) ([]*sqlcv1.RestoreEvictedTasksRow, error) {
	db := r.pool.ForTenant(tenantId)

	taskIds := make([]int64, len(tasks))
	taskInsertedAts := make([]pgtype.Timestamptz, len(tasks))
	retryCounts := make([]int32, len(tasks))

	for i, t := range tasks {
		taskIds[i] = t.Id
		taskInsertedAts[i] = t.InsertedAt
		retryCounts[i] = t.RetryCount
	}

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, db, r.l)
	if err != nil {
		return nil, err
	}

	defer rollback()

	rows, err := r.queries.RestoreEvictedTasks(ctx, tx, sqlcv1.RestoreEvictedTasksParams{
		Tenantid:        tenantId,
		Taskids:         taskIds,
		Taskinsertedats: taskInsertedAts,
		Retrycounts:     retryCounts,
	})
	if err != nil {
		return nil, err
	}

	if err := commit(ctx); err != nil {
		return nil, err
	}

	return rows, nil
}

type EvictedTaskRuntimeCursor struct {
	EvictedAt      time.Time
	TaskID         int64
	TaskInsertedAt time.Time
	RetryCount     int32
}

func EvictedTaskRuntimeCursorFromRow(row *sqlcv1.ListEvictedTaskRuntimeWindowRow) EvictedTaskRuntimeCursor {
	return EvictedTaskRuntimeCursor{
		EvictedAt:      row.EvictedAt.Time,
		TaskID:         row.TaskID,
		TaskInsertedAt: row.TaskInsertedAt.Time,
		RetryCount:     row.RetryCount,
	}
}

func (r *TaskRepositoryImpl) ListEvictedTaskRuntimeWindow(ctx context.Context, tenantId uuid.UUID, after EvictedTaskRuntimeCursor, grace time.Duration, windowSize int32) ([]*sqlcv1.ListEvictedTaskRuntimeWindowRow, error) {
	return r.queries.ListEvictedTaskRuntimeWindow(ctx, r.pool.ForTenant(tenantId), sqlcv1.ListEvictedTaskRuntimeWindowParams{
		Tenantid: tenantId,
		Graceperiod: pgtype.Interval{
			Microseconds: grace.Microseconds(),
			Valid:        true,
		},
		Minevictedast:     pgtype.Timestamptz{Time: after.EvictedAt, Valid: true},
		Mintaskid:         after.TaskID,
		Mintaskinsertedat: pgtype.Timestamptz{Time: after.TaskInsertedAt, Valid: true},
		Minretrycount:     after.RetryCount,
		Windowsize:        windowSize,
	})
}

func (r *sharedRepository) releaseTasks(ctx context.Context, tx sqlcv1.DBTX, tenantId uuid.UUID, tasks []TaskIdInsertedAtRetryCount) ([]*sqlcv1.ReleaseTasksRow, error) {
	releasedTasks, err := r.queries.ReleaseTasks(ctx, tx, releaseTasksParams(tasks))

	if err != nil {
		return nil, err
	}

	return orderReleasedTasks(tenantId, tasks, releasedTasks)
}

func (r *sharedRepository) beginAndReleaseTasks(ctx context.Context, conn sqlcv1.DBTX, pendingWrites *writeBatch, tenantId uuid.UUID, tasks []TaskIdInsertedAtRetryCount) ([]*sqlcv1.ReleaseTasksRow, error) {
	params := releaseTasksParams(tasks)

	releasedTasks, err := r.queries.BeginAndReleaseTasksFirstStatements(ctx, conn, params)

	if err != nil {
		return nil, err
	}

	if err := r.queries.ReleaseTasksRemainingStatements(ctx, pendingWrites, params, releasedTasks); err != nil {
		return nil, err
	}

	return orderReleasedTasks(tenantId, tasks, releasedTasks)
}

func releaseTasksParams(tasks []TaskIdInsertedAtRetryCount) sqlcv1.ReleaseTasksParams {
	taskInsertedAts := enumerables.Map(tasks, func(task TaskIdInsertedAtRetryCount) pgtype.Timestamptz { return task.InsertedAt })
	taskInsertedAtBounds := sqlchelpers.PartitionPruningTimeBounds(taskInsertedAts)

	return sqlcv1.ReleaseTasksParams{
		Taskids:           enumerables.Map(tasks, func(task TaskIdInsertedAtRetryCount) int64 { return task.Id }),
		Taskinsertedats:   taskInsertedAts,
		Retrycounts:       enumerables.Map(tasks, func(task TaskIdInsertedAtRetryCount) int32 { return task.RetryCount }),
		Mintaskinsertedat: taskInsertedAtBounds.Min,
		Maxtaskinsertedat: taskInsertedAtBounds.Max,
	}
}

func orderReleasedTasks(tenantId uuid.UUID, tasks []TaskIdInsertedAtRetryCount, releasedTasks []*sqlcv1.ReleaseTasksRow) ([]*sqlcv1.ReleaseTasksRow, error) {
	if len(releasedTasks) != len(tasks) {
		size := min(10, len(tasks))

		taskIds := make([]int64, size)
		for i := range size {
			taskIds[i] = tasks[i].Id
		}

		return nil, fmt.Errorf("failed to release all tasks for tenant %s: %d/%d. Relevant task IDs: %v", tenantId, len(releasedTasks), size, taskIds)
	}

	orderedMap := make(map[string]int, len(tasks))

	for i, task := range tasks {
		orderedMap[fmt.Sprintf("%d:%d", task.Id, task.RetryCount)] = i
	}

	res := make([]*sqlcv1.ReleaseTasksRow, len(tasks))

	for _, task := range releasedTasks {
		idx := orderedMap[fmt.Sprintf("%d:%d", task.ID, task.RetryCount)]
		res[idx] = task
	}

	return res, nil
}

func (r *sharedRepository) upsertQueues(ctx context.Context, tx sqlcv1.DBTX, tenantId uuid.UUID, queues []string) (func(), error) {
	queuesToInsert := make(map[string]struct{}, 0)

	for _, queue := range queues {
		if _, ok := queuesToInsert[queue]; ok {
			continue
		}

		key := getQueueCacheKey(tenantId, queue)

		if hasSetQueue, ok := r.queueCache.Get(key); ok && hasSetQueue.(bool) {
			continue
		}

		queuesToInsert[queue] = struct{}{}
	}

	uniqueQueues := make([]string, 0, len(queuesToInsert))

	for queue := range queuesToInsert {
		uniqueQueues = append(uniqueQueues, queue)
	}

	// every queue is already known (5 minute cache): the statement would run with an empty
	// name list and do nothing, so skip the round trip
	if len(uniqueQueues) == 0 {
		return func() {}, nil
	}

	err := r.queries.UpsertQueues(ctx, tx, sqlcv1.UpsertQueuesParams{
		TenantID: tenantId,
		Names:    uniqueQueues,
	})

	if err != nil {
		return nil, err
	}

	// set all the queues to true in the cache
	save := func() {
		for _, queue := range uniqueQueues {
			key := getQueueCacheKey(tenantId, queue)
			r.queueCache.Set(key, true)
		}
	}

	return save, nil
}

func getQueueCacheKey(tenantId uuid.UUID, queue string) string {
	return fmt.Sprintf("%s:%s", tenantId, queue)
}

func (r *sharedRepository) listStepsByIds(ctx context.Context, tx sqlcv1.DBTX, tenantId uuid.UUID, stepIds []uuid.UUID) (map[uuid.UUID]*sqlcv1.ListStepsByIdsRow, error) {
	res := make(map[uuid.UUID]*sqlcv1.ListStepsByIdsRow, len(stepIds))

	stepIdsToLookup := make([]uuid.UUID, 0, len(stepIds))

	for _, id := range stepIds {
		if step, found := r.stepIdConfigCache.Get(id); found {
			res[id] = step
			continue
		}

		stepIdsToLookup = append(stepIdsToLookup, id)
	}

	if len(stepIdsToLookup) == 0 {
		return res, nil
	}

	steps, err := r.queries.ListStepsByIds(ctx, tx, sqlcv1.ListStepsByIdsParams{
		Ids:      stepIdsToLookup,
		Tenantid: tenantId,
	})

	if err != nil {
		return nil, err
	}

	for _, step := range steps {
		res[step.ID] = step
		r.stepIdConfigCache.Add(step.ID, step)
	}

	return res, nil
}

func (r *sharedRepository) createTasks(
	ctx context.Context,
	tx sqlcv1.DBTX,
	tenantId uuid.UUID,
	tasks []CreateTaskOpts,
) ([]*V1TaskWithPayload, error) {
	// list the steps for the tasks
	uniqueStepIds := make(map[uuid.UUID]struct{})
	stepIds := make([]uuid.UUID, 0)
	externalIdToPayload := make(map[uuid.UUID][]byte, len(tasks))

	for _, task := range tasks {
		if _, ok := uniqueStepIds[task.StepId]; !ok {
			uniqueStepIds[task.StepId] = struct{}{}
			stepIds = append(stepIds, task.StepId)
			externalIdToPayload[task.ExternalId] = task.Input.Bytes()
		}
	}

	stepIdsToConfig, err := r.listStepsByIds(ctx, tx, tenantId, stepIds)

	if err != nil {
		return nil, err
	}

	filteredTasks := make([]CreateTaskOpts, 0, len(tasks))

	for _, task := range tasks {
		if _, ok := stepIdsToConfig[task.StepId]; !ok {
			r.l.Warn().Ctx(ctx).Str("step_id", task.StepId.String()).Str("external_id", task.ExternalId.String()).Msg("skipping task: step not found (may have been deleted)")
			continue
		}
		filteredTasks = append(filteredTasks, task)
	}

	if len(filteredTasks) == 0 {
		return []*V1TaskWithPayload{}, nil
	}

	return r.insertTasks(ctx, tx, tenantId, filteredTasks, stepIdsToConfig)
}

// evalBatchGroupKey evaluates a step's batch group key expression against a task's input, returning
// the resolved (and trimmed) batch key string.
func (r *sharedRepository) evalBatchGroupKey(
	externalId uuid.UUID,
	input *TaskInput,
	additionalMetadata []byte,
	expression string,
) (string, error) {
	var additionalMeta map[string]interface{}

	if len(additionalMetadata) > 0 {
		if err := json.Unmarshal(additionalMetadata, &additionalMeta); err != nil {
			return "", fmt.Errorf("failed to process batch key additional metadata: not a json object")
		}
	}

	if input == nil {
		return "", fmt.Errorf("failed to parse batch group key expression (%s): input is nil", expression)
	}

	res, err := r.celParser.ParseAndEvalStepRun(expression, cel.NewInput(
		cel.WithInput(input.Input),
		cel.WithAdditionalMetadata(additionalMeta),
		cel.WithWorkflowRunID(externalId),
		cel.WithParents(input.TriggerData.ParentOutputs()),
	))

	if err != nil {
		return "", fmt.Errorf("failed to parse batch group key expression (%s): %w", expression, err)
	}

	if res.String == nil {
		prefix := "expected string output for batch key"

		if res.Int != nil {
			return "", fmt.Errorf("failed to parse batch group key expression (%s): %s, got int", expression, prefix)
		}

		return "", fmt.Errorf("failed to parse batch group key expression (%s): %s, got unknown type", expression, prefix)
	}

	return strings.TrimSpace(*res.String), nil
}

// insertTasks inserts new tasks into the database. note that we're using Postgres rules to automatically insert the created
// tasks into the queue_items table.
// evalMaxRunsExpression evaluates a strategy's max_runs_expression against one task's
// input. The returned value rides on the task's concurrency slot; nil means the
// strategy's static max_concurrency applies. A result of 0 is allowed and holds the
// group: nothing runs (or, for cancel strategies, queued work is cancelled) until a
// newer task raises the limit, which is useful to pause a group outright.
func (r *sharedRepository) evalMaxRunsExpression(strat *sqlcv1.V1StepConcurrency, in cel.Input) (*int32, error) {
	res, err := r.celParser.ParseAndEvalStepRun(strat.MaxRunsExpression.String, in)

	if err != nil {
		return nil, fmt.Errorf("failed to parse max runs expression (%s): %w", strat.MaxRunsExpression.String, err)
	}

	if res.Int == nil {
		return nil, fmt.Errorf("failed to parse max runs expression (%s): expected integer output", strat.MaxRunsExpression.String)
	}

	if *res.Int < 0 {
		return nil, fmt.Errorf("failed to evaluate max runs expression (%s): result must be a non-negative integer, got %d", strat.MaxRunsExpression.String, *res.Int)
	}

	v := int32(*res.Int) //nolint:gosec

	return &v, nil
}

func taskDisplayNamePrefix(stepConfig *sqlcv1.ListStepsByIdsRow) string {
	if stepConfig.IsDagOrchestrator {
		return stepConfig.WorkflowName
	}

	return stepConfig.ReadableId.String
}

func (r *sharedRepository) insertTasks(
	ctx context.Context,
	tx sqlcv1.DBTX,
	tenantId uuid.UUID,
	tasks []CreateTaskOpts,
	stepIdsToConfig map[uuid.UUID]*sqlcv1.ListStepsByIdsRow,
) ([]*V1TaskWithPayload, error) {
	if len(tasks) == 0 {
		return nil, nil
	}

	expressions, err := r.getStepExpressions(ctx, tx, stepIdsToConfig)

	if err != nil {
		return nil, fmt.Errorf("failed to get step expressions: %w", err)
	}

	concurrencyStrats, err := r.getConcurrencyExpressions(ctx, tx, tenantId, stepIdsToConfig)

	if err != nil {
		return nil, fmt.Errorf("failed to get concurrency expressions: %w", err)
	}

	tenantIds := make([]uuid.UUID, len(tasks))
	queues := make([]string, len(tasks))
	actionIds := make([]string, len(tasks))
	stepIds := make([]uuid.UUID, len(tasks))
	stepReadableIds := make([]string, len(tasks))
	workflowIds := make([]uuid.UUID, len(tasks))
	scheduleTimeouts := make([]string, len(tasks))
	stepTimeouts := make([]string, len(tasks))
	priorities := make([]int32, len(tasks))
	stickies := make([]string, len(tasks))
	desiredWorkerIds := make([]*uuid.UUID, len(tasks))
	externalIds := make([]uuid.UUID, len(tasks))
	displayNames := make([]string, len(tasks))
	retryCounts := make([]int32, len(tasks))
	additionalMetadatas := make([][]byte, len(tasks))
	taskColumnAdditionalMetadatas := make([][]byte, len(tasks))
	additionalMetadataPayloadReferenceIds := make([]*uuid.UUID, len(tasks))
	externalIdToOffloadedAdditionalMetadata := make(map[uuid.UUID][]byte)
	initialStates := make([]string, len(tasks))
	initialStateReasons := make([]pgtype.Text, len(tasks))
	dagIds := make([]pgtype.Int8, len(tasks))
	dagInsertedAts := make([]pgtype.Timestamptz, len(tasks))
	parentStrategyIds := make([][]pgtype.Int8, len(tasks))
	strategyIds := make([][]int64, len(tasks))
	concurrencyKeys := make([][]string, len(tasks))
	concurrencyMaxRuns := make([][]pgtype.Int4, len(tasks))
	parentTaskExternalIds := make([]*uuid.UUID, len(tasks))
	parentTaskIds := make([]pgtype.Int8, len(tasks))
	parentTaskInsertedAts := make([]pgtype.Timestamptz, len(tasks))
	childIndices := make([]pgtype.Int8, len(tasks))
	childKeys := make([]pgtype.Text, len(tasks))
	stepIndices := make([]int64, len(tasks))
	retryBackoffFactors := make([]pgtype.Float8, len(tasks))
	retryMaxBackoffs := make([]pgtype.Int4, len(tasks))
	createExpressionOpts := make(map[uuid.UUID][]createTaskExpressionEvalOpt, 0)
	workflowVersionIds := make([]uuid.UUID, len(tasks))
	workflowRunIds := make([]uuid.UUID, len(tasks))
	isDurables := make([]bool, len(tasks))
	desiredWorkerLabels := make([][]byte, len(tasks))
	isDagOrchestrators := make([]bool, len(tasks))
	batchKeys := make([]string, len(tasks))
	maxReassignmentsAlloweds := make([]pgtype.Int4, len(tasks))

	externalIdToStepRunData := make(map[uuid.UUID]*V1StepRunData, len(tasks))
	taskInputPayloadVersionForNewTasks := r.taskInputPayloadVersionToWrite()

	unix := time.Now().UnixMilli()

	cleanupParentStrategyIds := make([]int64, 0)
	cleanupWorkflowVersionIds := make([]uuid.UUID, 0)
	cleanupWorkflowRunIds := make([]uuid.UUID, 0)

	for i, task := range tasks {
		stepConfig := stepIdsToConfig[task.StepId]
		tenantIds[i] = tenantId
		queues[i] = stepConfig.ActionId // FIXME: make the queue name dynamic
		actionIds[i] = stepConfig.ActionId
		stepIds[i] = task.StepId
		stepReadableIds[i] = stepConfig.ReadableId.String
		workflowIds[i] = stepConfig.WorkflowId
		workflowVersionIds[i] = stepConfig.WorkflowVersionId
		scheduleTimeouts[i] = stepConfig.ScheduleTimeout
		stepTimeouts[i] = stepConfig.Timeout.String
		externalIds[i] = task.ExternalId
		displayNames[i] = fmt.Sprintf("%s-%d", taskDisplayNamePrefix(stepConfig), unix)
		stepIndices[i] = int64(task.StepIndex)
		retryBackoffFactors[i] = stepConfig.RetryBackoffFactor
		retryMaxBackoffs[i] = stepConfig.RetryMaxBackoff
		workflowRunIds[i] = task.WorkflowRunId
		isDurables[i] = stepConfig.IsDurable
		isDagOrchestrators[i] = stepConfig.IsDagOrchestrator
		maxReassignmentsAlloweds[i] = stepConfig.MaxReassignmentsAllowed

		externalIdToStepRunData[task.ExternalId] = r.ToV1StepRunData(task.Input)

		retryCounts[i] = 0

		defaultPriority := stepConfig.DefaultPriority
		priority := defaultPriority

		if task.Priority != nil {
			priority = *task.Priority
		}

		priorities[i] = priority

		if len(task.DesiredWorkerLabels) > 0 {
			labelBytes, err := json.Marshal(task.DesiredWorkerLabels)
			if err != nil {
				return nil, fmt.Errorf("could not marshal desired worker labels: %w", err)
			}
			desiredWorkerLabels[i] = labelBytes
		}

		stickies[i] = string(sqlcv1.V1StickyStrategyNONE)

		// the orchestrator runs on an operator, never on the desired worker; its steps get the desired worker instead
		if stepConfig.WorkflowVersionSticky.Valid && !stepConfig.IsDagOrchestrator {
			stickies[i] = string(stepConfig.WorkflowVersionSticky.StickyStrategy)
		}

		desiredWorkerIds[i] = task.DesiredWorkerId

		initialStates[i] = string(task.InitialState)
		if initialStates[i] == "" {
			initialStates[i] = string(sqlcv1.V1TaskInitialStateQUEUED)
		}

		if task.InitialStateReason != nil {
			initialStateReasons[i] = sqlchelpers.TextFromStr(*task.InitialStateReason)
		}

		if len(task.AdditionalMetadata) > 0 {
			additionalMetadatas[i] = task.AdditionalMetadata
		}

		taskColumnAdditionalMetadatas[i] = additionalMetadatas[i]

		if r.offloadTaskAdditionalMetadata {
			if promKeys, hasOtherKeys := additionalMetadataKeysReadFromTaskColumn(task.AdditionalMetadata); hasOtherKeys {
				additionalMetadataPayloadReferenceId := NewPayloadReferenceId()
				additionalMetadataPayloadReferenceIds[i] = &additionalMetadataPayloadReferenceId
				taskColumnAdditionalMetadatas[i] = promKeys
				externalIdToOffloadedAdditionalMetadata[task.ExternalId] = task.AdditionalMetadata
			}
		}

		if task.InitialState == sqlcv1.V1TaskInitialStateQUEUED && stepConfig.BatchGroupKey.Valid && stepConfig.BatchGroupKey.String != "" {
			value, err := r.evalBatchGroupKey(task.ExternalId, task.Input, additionalMetadatas[i], stepConfig.BatchGroupKey.String) //nolint:govet

			if err != nil {
				// place the task into a failed state rather than failing the entire batch insert
				initialStates[i] = string(sqlcv1.V1TaskInitialStateFAILED)

				initialStateReasons[i] = pgtype.Text{
					String: err.Error(),
					Valid:  true,
				}

				batchKeys[i] = ""
			} else {
				if value != "" {
					r.l.Debug().
						Str("tenant_id", tenantId.String()).
						Str("step_id", task.StepId.String()).
						Str("workflow_run_id", task.WorkflowRunId.String()).
						Str("external_id", task.ExternalId.String()).
						Str("batch_key", value).
						Msg("evaluated batch key for task")
				}
				batchKeys[i] = value
			}
		} else {
			batchKeys[i] = ""
		}

		if task.DagId != nil && task.DagInsertedAt.Valid {
			dagIds[i] = pgtype.Int8{
				Int64: *task.DagId,
				Valid: true,
			}

			dagInsertedAts[i] = task.DagInsertedAt
		}

		parentTaskExternalIds[i] = task.ParentTaskExternalId

		if task.ParentTaskId != nil {
			parentTaskIds[i] = pgtype.Int8{
				Int64: *task.ParentTaskId,
				Valid: true,
			}
		}

		if task.ParentTaskInsertedAt != nil {
			parentTaskInsertedAts[i] = sqlchelpers.TimestamptzFromTime(*task.ParentTaskInsertedAt)
		}

		if task.ChildIndex != nil {
			childIndices[i] = pgtype.Int8{
				Int64: *task.ChildIndex,
				Valid: true,
			}
		}

		if task.ChildKey != nil {
			childKeys[i] = pgtype.Text{
				String: *task.ChildKey,
				Valid:  true,
			}
		}

		concurrencyKeys[i] = make([]string, 0)

		// we write any parent strategy ids to the task regardless of initial state, as we need to know
		// when to release the parent concurrency slot
		taskParentStrategyIds := make([]pgtype.Int8, 0)
		taskStrategyIds := make([]int64, 0)
		emptyConcurrencyKeys := make([]string, 0)
		emptyConcurrencyMaxRuns := make([]pgtype.Int4, 0)

		if strats, ok := concurrencyStrats[task.StepId]; ok {
			for _, strat := range strats {
				taskStrategyIds = append(taskStrategyIds, strat.ID)
				taskParentStrategyIds = append(taskParentStrategyIds, strat.ParentStrategyID)
				emptyConcurrencyKeys = append(emptyConcurrencyKeys, "")
				emptyConcurrencyMaxRuns = append(emptyConcurrencyMaxRuns, pgtype.Int4{})

				// we only need to cleanup parent strategy ids if the task is not in a QUEUED state, because
				// this skips the creation of a concurrency slot and means we might want to cleanup the workflow slot
				if strat.ParentStrategyID.Valid && task.InitialState != sqlcv1.V1TaskInitialStateQUEUED {
					cleanupParentStrategyIds = append(cleanupParentStrategyIds, strat.ParentStrategyID.Int64)
					cleanupWorkflowRunIds = append(cleanupWorkflowRunIds, task.WorkflowRunId)
					cleanupWorkflowVersionIds = append(cleanupWorkflowVersionIds, stepConfig.WorkflowVersionId)
				}
			}
		}

		parentStrategyIds[i] = taskParentStrategyIds
		strategyIds[i] = taskStrategyIds
		concurrencyKeys[i] = emptyConcurrencyKeys
		concurrencyMaxRuns[i] = emptyConcurrencyMaxRuns

		// only check for concurrency if the task is in a queued state, otherwise we don't need to
		// evaluate the expression (and it will likely fail if we do)
		if task.InitialState == sqlcv1.V1TaskInitialStateQUEUED {
			// if we have a step expression, evaluate the expression
			if strats, ok := concurrencyStrats[task.StepId]; ok {
				taskConcurrencyKeys := make([]string, 0)
				taskConcurrencyMaxRuns := make([]pgtype.Int4, 0)
				var failTaskError error

				for _, strat := range strats {
					var additionalMeta map[string]interface{}

					if len(additionalMetadatas[i]) > 0 {
						if err := json.Unmarshal(additionalMetadatas[i], &additionalMeta); err != nil {
							failTaskError = fmt.Errorf("failed to process additional metadata: not a json object")
							break
						}
					}

					if task.Input == nil {
						failTaskError = fmt.Errorf("failed to parse step expression (%s): input is nil", strat.Expression)
						break
					}

					// Make sure to fail the task with a user-friendly error if we can't parse the CEL for priority
					// Can set fail task error which will insert with an initial state of failed
					res, err := r.celParser.ParseAndEvalStepRun(strat.Expression, cel.NewInput(
						cel.WithInput(task.Input.Input),
						cel.WithAdditionalMetadata(additionalMeta),
						cel.WithWorkflowRunID(task.ExternalId),
						cel.WithParents(task.Input.TriggerData.ParentOutputs()),
					))

					if err != nil {
						failTaskError = fmt.Errorf("failed to parse step expression (%s): %w", strat.Expression, err)
						break
					}

					if res.String == nil {
						prefix := "expected string output for concurrency key"

						if res.Int != nil {
							failTaskError = fmt.Errorf("failed to parse step expression (%s): %s, got int", strat.Expression, prefix)
							break
						}

						failTaskError = fmt.Errorf("failed to parse step expression (%s): %s, got unknown type", strat.Expression, prefix)
						break
					}

					taskConcurrencyKeys = append(taskConcurrencyKeys, *res.String)

					maxRuns := pgtype.Int4{}

					if strat.MaxRunsExpression.Valid {
						evaluated, evalErr := r.evalMaxRunsExpression(strat, cel.NewInput(
							cel.WithInput(task.Input.Input),
							cel.WithAdditionalMetadata(additionalMeta),
							cel.WithWorkflowRunID(task.ExternalId),
							cel.WithParents(task.Input.TriggerData.ParentOutputs()),
						))

						if evalErr != nil {
							failTaskError = evalErr
							break
						}

						maxRuns = pgtype.Int4{Int32: *evaluated, Valid: true}
					}

					taskConcurrencyMaxRuns = append(taskConcurrencyMaxRuns, maxRuns)
				}

				if failTaskError != nil {
					// place the task into a failed state
					initialStates[i] = string(sqlcv1.V1TaskInitialStateFAILED)

					initialStateReasons[i] = pgtype.Text{
						String: failTaskError.Error(),
						Valid:  true,
					}

					// set to "FAILED" for each strategy to maintain cardinality in multi-dimensional array
					failedKeys := make([]string, len(strats))
					for j := range failedKeys {
						failedKeys[j] = "FAILED"
					}
					concurrencyKeys[i] = failedKeys
					concurrencyMaxRuns[i] = make([]pgtype.Int4, len(strats))
				} else {
					concurrencyKeys[i] = taskConcurrencyKeys
					concurrencyMaxRuns[i] = taskConcurrencyMaxRuns
				}
			}
		}

		// next, check for step expressions to evaluate
		if task.InitialState == sqlcv1.V1TaskInitialStateQUEUED && stepConfig.ExprCount > 0 {
			expressions, ok := expressions[task.StepId]

			if ok {
				var failTaskError error

				opts := make([]createTaskExpressionEvalOpt, 0)

				for _, expr := range expressions {
					var additionalMeta map[string]interface{}

					if len(additionalMetadatas[i]) > 0 {
						if err := json.Unmarshal(additionalMetadatas[i], &additionalMeta); err != nil {
							failTaskError = fmt.Errorf("failed to process additional metadata: not a json object")
							break
						}
					}

					if task.Input == nil {
						failTaskError = fmt.Errorf("failed to parse step expression (%s): input is nil", expr.Expression)
						break
					}

					res, err := r.celParser.ParseAndEvalStepRun(expr.Expression, cel.NewInput(
						cel.WithInput(task.Input.Input),
						cel.WithAdditionalMetadata(additionalMeta),
						cel.WithWorkflowRunID(task.ExternalId),
						cel.WithParents(task.Input.TriggerData.ParentOutputs()),
					))

					if err != nil {
						failTaskError = fmt.Errorf("failed to parse step expression (%s): %w", expr.Expression, err)
						break
					}

					if err := r.celParser.CheckStepRunOutAgainstKnownV1(res, expr.Kind); err != nil {
						failTaskError = fmt.Errorf("failed to parse step expression (%s): %w", expr.Expression, err)
						break
					}

					opts = append(opts, createTaskExpressionEvalOpt{
						Key:      expr.Key,
						Kind:     expr.Kind,
						ValueStr: res.String,
						ValueInt: res.Int,
					})
				}

				if failTaskError != nil {
					// place the task into a failed state
					initialStates[i] = string(sqlcv1.V1TaskInitialStateFAILED)

					initialStateReasons[i] = pgtype.Text{
						String: failTaskError.Error(),
						Valid:  true,
					}
				} else {
					createExpressionOpts[task.ExternalId] = opts
				}
			} else {
				r.l.Warn().Ctx(ctx).Msgf("no expressions found for step %s", task.StepId)
			}
		}
	}

	saveQueueCache, err := r.upsertQueues(ctx, tx, tenantId, queues)

	if err != nil {
		return nil, fmt.Errorf("failed to upsert queues: %w", err)
	}

	// group by step_id
	stepIdsToParams := make(map[uuid.UUID]sqlcv1.CreateTasksParams, 0)

	for i, task := range tasks {
		params, ok := stepIdsToParams[task.StepId]

		if !ok {
			params = sqlcv1.CreateTasksParams{
				Tenantids:                             make([]uuid.UUID, 0),
				Queues:                                make([]string, 0),
				Actionids:                             make([]string, 0),
				Stepids:                               make([]uuid.UUID, 0),
				Stepreadableids:                       make([]string, 0),
				Workflowids:                           make([]uuid.UUID, 0),
				Scheduletimeouts:                      make([]string, 0),
				Steptimeouts:                          make([]string, 0),
				Priorities:                            make([]int32, 0),
				Stickies:                              make([]string, 0),
				Desiredworkerids:                      make([]*uuid.UUID, 0),
				Externalids:                           make([]uuid.UUID, 0),
				Displaynames:                          make([]string, 0),
				Retrycounts:                           make([]int32, 0),
				Additionalmetadatas:                   make([][]byte, 0),
				InitialStates:                         make([]string, 0),
				InitialStateReasons:                   make([]pgtype.Text, 0),
				Dagids:                                make([]pgtype.Int8, 0),
				Daginsertedats:                        make([]pgtype.Timestamptz, 0),
				Concurrencyparentstrategyids:          make([][]pgtype.Int8, 0),
				ConcurrencyStrategyIds:                make([][]int64, 0),
				ConcurrencyKeys:                       make([][]string, 0),
				ConcurrencyMaxRuns:                    make([][]pgtype.Int4, 0),
				ParentTaskExternalIds:                 make([]*uuid.UUID, 0),
				ParentTaskIds:                         make([]pgtype.Int8, 0),
				ParentTaskInsertedAts:                 make([]pgtype.Timestamptz, 0),
				ChildIndex:                            make([]pgtype.Int8, 0),
				ChildKey:                              make([]pgtype.Text, 0),
				StepIndex:                             make([]int64, 0),
				RetryBackoffFactor:                    make([]pgtype.Float8, 0),
				RetryMaxBackoff:                       make([]pgtype.Int4, 0),
				WorkflowVersionIds:                    make([]uuid.UUID, 0),
				WorkflowRunIds:                        make([]uuid.UUID, 0),
				BatchKeys:                             make([]string, 0),
				IsDurables:                            make([]bool, 0),
				DesiredWorkerLabels:                   make([][]byte, 0),
				TriggeringEventExternalIds:            make([]*uuid.UUID, 0),
				TriggeringEventKeys:                   make([]pgtype.Text, 0),
				IsDagOrchestrators:                    make([]bool, 0),
				IdempotencyKeys:                       make([]pgtype.Text, 0),
				PayloadReferenceIds:                   make([]*uuid.UUID, 0),
				Triggers:                              make([][]byte, 0),
				DagParentTaskRunIds:                   make([][]byte, 0),
				ChildTaskDesiredWorkerLabels:          make([][]byte, 0),
				TaskInputPayloadVersions:              make([]int16, 0),
				MaxReassignmentsAlloweds:              make([]pgtype.Int4, 0),
				AdditionalMetadataPayloadReferenceIds: make([]*uuid.UUID, 0),
			}
		}

		stepRunDataColumns, err := externalIdToStepRunData[externalIds[i]].taskColumns()

		if err != nil {
			return nil, err
		}

		params.Triggers = append(params.Triggers, stepRunDataColumns.triggers)
		params.DagParentTaskRunIds = append(params.DagParentTaskRunIds, stepRunDataColumns.dagParentTaskRunIds)
		params.ChildTaskDesiredWorkerLabels = append(params.ChildTaskDesiredWorkerLabels, stepRunDataColumns.childTaskDesiredWorkerLabels)
		params.TaskInputPayloadVersions = append(params.TaskInputPayloadVersions, int16(taskInputPayloadVersionForNewTasks))
		params.MaxReassignmentsAlloweds = append(params.MaxReassignmentsAlloweds, maxReassignmentsAlloweds[i])
		params.Tenantids = append(params.Tenantids, tenantIds[i])
		params.Queues = append(params.Queues, queues[i])
		params.Actionids = append(params.Actionids, actionIds[i])
		params.Stepids = append(params.Stepids, stepIds[i])
		params.Stepreadableids = append(params.Stepreadableids, stepReadableIds[i])
		params.Workflowids = append(params.Workflowids, workflowIds[i])
		params.Scheduletimeouts = append(params.Scheduletimeouts, scheduleTimeouts[i])
		params.Steptimeouts = append(params.Steptimeouts, stepTimeouts[i])
		params.Priorities = append(params.Priorities, priorities[i])
		params.DesiredWorkerLabels = append(params.DesiredWorkerLabels, desiredWorkerLabels[i])
		params.Stickies = append(params.Stickies, stickies[i])
		params.Desiredworkerids = append(params.Desiredworkerids, desiredWorkerIds[i])
		params.Externalids = append(params.Externalids, externalIds[i])
		params.Displaynames = append(params.Displaynames, displayNames[i])
		params.Retrycounts = append(params.Retrycounts, retryCounts[i])
		params.Additionalmetadatas = append(params.Additionalmetadatas, taskColumnAdditionalMetadatas[i])
		params.AdditionalMetadataPayloadReferenceIds = append(params.AdditionalMetadataPayloadReferenceIds, additionalMetadataPayloadReferenceIds[i])
		params.InitialStates = append(params.InitialStates, initialStates[i])
		params.InitialStateReasons = append(params.InitialStateReasons, initialStateReasons[i])
		params.Dagids = append(params.Dagids, dagIds[i])
		params.Daginsertedats = append(params.Daginsertedats, dagInsertedAts[i])
		params.Concurrencyparentstrategyids = append(params.Concurrencyparentstrategyids, parentStrategyIds[i])
		params.ConcurrencyStrategyIds = append(params.ConcurrencyStrategyIds, strategyIds[i])
		params.ConcurrencyKeys = append(params.ConcurrencyKeys, concurrencyKeys[i])
		params.ConcurrencyMaxRuns = append(params.ConcurrencyMaxRuns, concurrencyMaxRuns[i])
		params.ParentTaskExternalIds = append(params.ParentTaskExternalIds, parentTaskExternalIds[i])
		params.ParentTaskIds = append(params.ParentTaskIds, parentTaskIds[i])
		params.ParentTaskInsertedAts = append(params.ParentTaskInsertedAts, parentTaskInsertedAts[i])
		params.ChildIndex = append(params.ChildIndex, childIndices[i])
		params.ChildKey = append(params.ChildKey, childKeys[i])
		params.StepIndex = append(params.StepIndex, stepIndices[i])
		params.RetryBackoffFactor = append(params.RetryBackoffFactor, retryBackoffFactors[i])
		params.RetryMaxBackoff = append(params.RetryMaxBackoff, retryMaxBackoffs[i])
		params.WorkflowVersionIds = append(params.WorkflowVersionIds, workflowVersionIds[i])
		params.WorkflowRunIds = append(params.WorkflowRunIds, workflowRunIds[i])
		params.BatchKeys = append(params.BatchKeys, batchKeys[i])
		params.IsDurables = append(params.IsDurables, isDurables[i])
		params.TriggeringEventExternalIds = append(params.TriggeringEventExternalIds, task.TriggeringEventExternalId)
		params.IsDagOrchestrators = append(params.IsDagOrchestrators, isDagOrchestrators[i])

		triggeringEventKey := pgtype.Text{}

		if task.TriggeringEventKey != nil {
			triggeringEventKey = pgtype.Text{
				String: *task.TriggeringEventKey,
				Valid:  true,
			}
		}

		params.TriggeringEventKeys = append(params.TriggeringEventKeys, triggeringEventKey)

		idempotencyKey := pgtype.Text{}
		if task.IdempotencyKey != nil {
			idempotencyKey = pgtype.Text{
				String: *task.IdempotencyKey,
				Valid:  true,
			}
		}

		params.IdempotencyKeys = append(params.IdempotencyKeys, idempotencyKey)
		params.PayloadReferenceIds = append(params.PayloadReferenceIds, task.PayloadReferenceId)

		stepIdsToParams[task.StepId] = params
	}

	res := make([]*V1TaskWithPayload, 0)

	// for any initial states which are not queued, create a finalizing task event
	eventTaskIdRetryCounts := make([]TaskIdInsertedAtRetryCount, 0)
	eventTaskExternalIds := make([]uuid.UUID, 0)
	eventDatas := make([][]byte, 0)
	eventTypes := make([]sqlcv1.V1TaskEventType, 0)
	taskIdToIdempotencyKey := make(map[int64]string)

	for stepId, params := range stepIdsToParams {
		createdTasks, err := r.queries.CreateTasks(ctx, tx, params)

		if err != nil {
			return nil, fmt.Errorf("failed to create tasks for step id %s: %w", stepId, err)
		}

		for _, task := range createdTasks {
			// callers store the payload row and publish the task to OLAP from this value, so it carries the
			// full metadata rather than the prom_ keys the row was inserted with
			if offloadedAdditionalMetadata, ok := externalIdToOffloadedAdditionalMetadata[task.ExternalID]; ok {
				task.AdditionalMetadata = offloadedAdditionalMetadata
			}

			withPayload := V1TaskWithPayload{
				V1Task:           task,
				Runtime:          nil,
				Payload:          externalIdToStepRunData[task.ExternalID].Bytes(),
				TaskInputPayload: externalIdToStepRunData[task.ExternalID].taskInputPayload(taskInputPayloadVersion(task.TaskInputPayloadVersion)),
			}

			res = append(res, &withPayload)

			idRetryCount := TaskIdInsertedAtRetryCount{
				Id:         withPayload.ID,
				InsertedAt: withPayload.InsertedAt,
				RetryCount: withPayload.RetryCount,
			}

			if task.IdempotencyKey.Valid {
				taskIdToIdempotencyKey[withPayload.ID] = task.IdempotencyKey.String
			}

			switch withPayload.InitialState {
			case sqlcv1.V1TaskInitialStateFAILED:
				eventTaskIdRetryCounts = append(eventTaskIdRetryCounts, idRetryCount)
				eventTaskExternalIds = append(eventTaskExternalIds, withPayload.ExternalID)
				eventDatas = append(eventDatas, NewFailedTaskOutputEventFromTask(&withPayload).Bytes())
				eventTypes = append(eventTypes, sqlcv1.V1TaskEventTypeFAILED)
			case sqlcv1.V1TaskInitialStateCANCELLED:
				eventTaskIdRetryCounts = append(eventTaskIdRetryCounts, idRetryCount)
				eventTaskExternalIds = append(eventTaskExternalIds, withPayload.ExternalID)
				eventDatas = append(eventDatas, NewCancelledTaskOutputEventFromTask(&withPayload).Bytes())
				eventTypes = append(eventTypes, sqlcv1.V1TaskEventTypeCANCELLED)
			case sqlcv1.V1TaskInitialStateSKIPPED:
				eventTaskIdRetryCounts = append(eventTaskIdRetryCounts, idRetryCount)
				eventTaskExternalIds = append(eventTaskExternalIds, withPayload.ExternalID)
				eventDatas = append(eventDatas, NewSkippedTaskOutputEventFromTask(&withPayload).Bytes())
				eventTypes = append(eventTypes, sqlcv1.V1TaskEventTypeCOMPLETED)
			case sqlcv1.V1TaskInitialStateQUEUED:
			}
		}
	}

	_, err = r.createTaskEvents(
		ctx,
		tx,
		tenantId,
		eventTaskIdRetryCounts,
		eventTaskExternalIds,
		eventDatas,
		eventTypes,
		make([]string, len(eventTaskIdRetryCounts)),
		taskIdToIdempotencyKey,
		nil,
		nil,
	)

	if err != nil {
		return nil, fmt.Errorf("failed to create task events: %w", err)
	}

	if len(createExpressionOpts) > 0 {
		err = r.createExpressionEvals(ctx, tx, res, createExpressionOpts)

		if err != nil {
			return nil, fmt.Errorf("failed to create expression evals: %w", err)
		}
	}

	if len(cleanupParentStrategyIds) > 0 {
		err = r.queries.CleanupWorkflowConcurrencySlotsAfterInsert(
			ctx,
			tx,
			sqlcv1.CleanupWorkflowConcurrencySlotsAfterInsertParams{
				Concurrencyparentstrategyids: cleanupParentStrategyIds,
				Workflowrunids:               cleanupWorkflowRunIds,
				Workflowversionids:           cleanupWorkflowVersionIds,
			},
		)

		if err != nil {
			return nil, fmt.Errorf("failed to cleanup workflow concurrency slots after insert: %w", err)
		}
	}

	// TODO: this should be moved to after the transaction commits
	saveQueueCache()

	return res, nil
}

// replayTasks updates tasks into the database. note that we're using Postgres rules to automatically insert the created
// tasks into the queue_items table.
func (r *sharedRepository) replayTasks(
	ctx context.Context,
	tx sqlcv1.DBTX,
	tenantId uuid.UUID,
	tasks []ReplayTaskOpts,
) ([]*V1TaskWithPayload, error) {
	if len(tasks) == 0 {
		return nil, nil
	}

	uniqueStepIds := make(map[uuid.UUID]struct{})
	stepIds := make([]uuid.UUID, 0)

	for _, task := range tasks {
		if _, ok := uniqueStepIds[task.StepId]; !ok {
			uniqueStepIds[task.StepId] = struct{}{}
			stepIds = append(stepIds, task.StepId)
		}
	}

	stepIdsToConfig, err := r.listStepsByIds(ctx, tx, tenantId, stepIds)

	if err != nil {
		return nil, err
	}

	filteredTasks := make([]ReplayTaskOpts, 0, len(tasks))

	for _, task := range tasks {
		if _, ok := stepIdsToConfig[task.StepId]; !ok {
			r.l.Warn().Ctx(ctx).Str("step_id", task.StepId.String()).Str("external_id", task.ExternalId.String()).Msg("skipping replay task: step not found (may have been deleted)")
			continue
		}
		filteredTasks = append(filteredTasks, task)
	}

	res := make([]*V1TaskWithPayload, 0)

	if len(filteredTasks) == 0 {
		return res, nil
	}

	tasks = filteredTasks

	concurrencyStrats, err := r.getConcurrencyExpressions(ctx, tx, tenantId, stepIdsToConfig)

	if err != nil {
		return nil, fmt.Errorf("failed to get concurrency expressions: %w", err)
	}

	taskIds := make([]int64, len(tasks))
	taskInsertedAts := make([]pgtype.Timestamptz, len(tasks))
	initialStates := make([]string, len(tasks))
	initialStateReasons := make([]pgtype.Text, len(tasks))
	concurrencyKeys := make([][]string, len(tasks))
	concurrencyMaxRuns := make([][]pgtype.Int4, len(tasks))
	additionalMetadatas := make([][]byte, len(tasks))
	queues := make([]string, len(tasks))
	batchKeys := make([]string, len(tasks))

	externalIdToStepRunData := make(map[uuid.UUID]*V1StepRunData, len(tasks))

	for i, task := range tasks {
		stepConfig := stepIdsToConfig[task.StepId]
		queues[i] = stepConfig.ActionId // FIXME: make the queue name dynamic

		taskIds[i] = task.TaskId
		taskInsertedAts[i] = task.InsertedAt

		// TODO: case on whether this is a v1 or v2 task by looking at the step data. for now,
		// we're assuming a v1 task.
		if task.Input != nil {
			externalIdToStepRunData[task.ExternalId] = r.ToV1StepRunData(task.Input)
		}

		initialStates[i] = string(task.InitialState)
		if initialStates[i] == "" {
			initialStates[i] = string(sqlcv1.V1TaskInitialStateQUEUED)
		}

		if len(task.AdditionalMetadata) > 0 {
			additionalMetadatas[i] = task.AdditionalMetadata
		}

		if task.InitialState == sqlcv1.V1TaskInitialStateQUEUED && stepConfig.BatchGroupKey.Valid && stepConfig.BatchGroupKey.String != "" {
			value, err := r.evalBatchGroupKey(task.ExternalId, task.Input, additionalMetadatas[i], stepConfig.BatchGroupKey.String) //nolint:govet

			if err != nil {
				// place the task into a failed state rather than failing the entire batch replay
				initialStates[i] = string(sqlcv1.V1TaskInitialStateFAILED)

				initialStateReasons[i] = pgtype.Text{
					String: err.Error(),
					Valid:  true,
				}
			} else {
				batchKeys[i] = value
			}
		}

		if strats, ok := concurrencyStrats[task.StepId]; ok {
			emptyConcurrencyKeys := make([]string, 0)
			emptyConcurrencyMaxRuns := make([]pgtype.Int4, 0)

			for range strats {
				emptyConcurrencyKeys = append(emptyConcurrencyKeys, "")
				emptyConcurrencyMaxRuns = append(emptyConcurrencyMaxRuns, pgtype.Int4{})
			}

			concurrencyKeys[i] = emptyConcurrencyKeys
			concurrencyMaxRuns[i] = emptyConcurrencyMaxRuns
		} else {
			concurrencyKeys[i] = make([]string, 0)
			concurrencyMaxRuns[i] = make([]pgtype.Int4, 0)
		}

		// only check for concurrency if the task is in a queued state, otherwise we don't need to
		// evaluate the expression (and it will likely fail if we do)
		if task.InitialState == sqlcv1.V1TaskInitialStateQUEUED {
			// if we have a step expression, evaluate the expression
			if strats, ok := concurrencyStrats[task.StepId]; ok {
				taskConcurrencyKeys := make([]string, 0)
				taskConcurrencyMaxRuns := make([]pgtype.Int4, 0)

				var failTaskError error

				for _, strat := range strats {
					var additionalMeta map[string]interface{}

					if len(additionalMetadatas[i]) > 0 {
						if err := json.Unmarshal(additionalMetadatas[i], &additionalMeta); err != nil {
							failTaskError = fmt.Errorf("failed to process additional metadata: not a json object")
							break
						}
					}

					if task.Input == nil {
						failTaskError = fmt.Errorf("failed to parse step expression (%s): input is nil", strat.Expression)
						break
					}

					res, err := r.celParser.ParseAndEvalStepRun(strat.Expression, cel.NewInput(
						cel.WithInput(task.Input.Input),
						cel.WithAdditionalMetadata(additionalMeta),
						cel.WithWorkflowRunID(task.ExternalId),
						cel.WithParents(task.Input.TriggerData.ParentOutputs()),
					))

					if err != nil {
						failTaskError = fmt.Errorf("failed to parse step expression (%s): %w", strat.Expression, err)
						break
					}

					if res.String == nil {
						prefix := "expected string output for concurrency key"

						if res.Int != nil {
							failTaskError = fmt.Errorf("failed to parse step expression (%s): %s, got int", strat.Expression, prefix)
							break
						}

						failTaskError = fmt.Errorf("failed to parse step expression (%s): %s, got unknown type", strat.Expression, prefix)
						break
					}

					taskConcurrencyKeys = append(taskConcurrencyKeys, *res.String)

					maxRuns := pgtype.Int4{}

					if strat.MaxRunsExpression.Valid {
						evaluated, evalErr := r.evalMaxRunsExpression(strat, cel.NewInput(
							cel.WithInput(task.Input.Input),
							cel.WithAdditionalMetadata(additionalMeta),
							cel.WithWorkflowRunID(task.ExternalId),
							cel.WithParents(task.Input.TriggerData.ParentOutputs()),
						))

						if evalErr != nil {
							failTaskError = evalErr
							break
						}

						maxRuns = pgtype.Int4{Int32: *evaluated, Valid: true}
					}

					taskConcurrencyMaxRuns = append(taskConcurrencyMaxRuns, maxRuns)

				}

				if failTaskError != nil {
					// place the task into a failed state
					initialStates[i] = string(sqlcv1.V1TaskInitialStateFAILED)

					initialStateReasons[i] = pgtype.Text{
						String: failTaskError.Error(),
						Valid:  true,
					}

					// set to "FAILED" for each strategy to maintain cardinality in multi-dimensional array
					failedKeys := make([]string, len(strats))
					for j := range failedKeys {
						failedKeys[j] = "FAILED"
					}
					concurrencyKeys[i] = failedKeys
					concurrencyMaxRuns[i] = make([]pgtype.Int4, len(strats))
				} else {
					concurrencyKeys[i] = taskConcurrencyKeys
					concurrencyMaxRuns[i] = taskConcurrencyMaxRuns
				}
			}
		}
	}

	saveQueueCache, err := r.upsertQueues(ctx, tx, tenantId, queues)

	if err != nil {
		return nil, fmt.Errorf("failed to upsert queues: %w", err)
	}

	stepIdsToParams := make(map[uuid.UUID]sqlcv1.ReplayTasksParams, 0)

	for i, task := range tasks {
		params, ok := stepIdsToParams[task.StepId]

		if !ok {
			params = sqlcv1.ReplayTasksParams{
				Taskids:                      make([]int64, 0),
				Taskinsertedats:              make([]pgtype.Timestamptz, 0),
				InitialStates:                make([]string, 0),
				InitialStateReasons:          make([]pgtype.Text, 0),
				Concurrencykeys:              make([][]string, 0),
				ConcurrencyMaxRuns:           make([][]pgtype.Int4, 0),
				DesiredWorkerLabels:          make([][]byte, 0),
				TriggeringEventExternalIds:   make([]*uuid.UUID, 0),
				TriggeringEventKeys:          make([]pgtype.Text, 0),
				BatchKeys:                    make([]string, 0),
				Triggers:                     make([][]byte, 0),
				DagParentTaskRunIds:          make([][]byte, 0),
				ChildTaskDesiredWorkerLabels: make([][]byte, 0),
			}
		}

		stepRunDataColumns, err := externalIdToStepRunData[task.ExternalId].taskColumns()

		if err != nil {
			return nil, err
		}

		params.Triggers = append(params.Triggers, stepRunDataColumns.triggers)
		params.DagParentTaskRunIds = append(params.DagParentTaskRunIds, stepRunDataColumns.dagParentTaskRunIds)
		params.ChildTaskDesiredWorkerLabels = append(params.ChildTaskDesiredWorkerLabels, stepRunDataColumns.childTaskDesiredWorkerLabels)
		params.Taskids = append(params.Taskids, taskIds[i])
		params.Taskinsertedats = append(params.Taskinsertedats, taskInsertedAts[i])
		params.InitialStates = append(params.InitialStates, initialStates[i])
		params.InitialStateReasons = append(params.InitialStateReasons, initialStateReasons[i])
		params.Concurrencykeys = append(params.Concurrencykeys, concurrencyKeys[i])
		params.ConcurrencyMaxRuns = append(params.ConcurrencyMaxRuns, concurrencyMaxRuns[i])
		params.BatchKeys = append(params.BatchKeys, batchKeys[i])
		params.DesiredWorkerLabels = append(params.DesiredWorkerLabels, task.DesiredWorkerLabel)
		params.TriggeringEventExternalIds = append(params.TriggeringEventExternalIds, task.TriggeringEventExternalId)
		if task.TriggeringEventKey != nil {
			params.TriggeringEventKeys = append(params.TriggeringEventKeys, pgtype.Text{String: *task.TriggeringEventKey, Valid: true})
		} else {
			params.TriggeringEventKeys = append(params.TriggeringEventKeys, pgtype.Text{})
		}

		stepIdsToParams[task.StepId] = params
	}

	// for any initial states which are not queued, create a finalizing task event
	eventTaskIdRetryCounts := make([]TaskIdInsertedAtRetryCount, 0)
	eventTaskExternalIds := make([]uuid.UUID, 0)
	eventDatas := make([][]byte, 0)
	eventTypes := make([]sqlcv1.V1TaskEventType, 0)
	taskIdToIdempotencyKey := make(map[int64]string)

	for stepId, params := range stepIdsToParams {
		replayRes, err := r.queries.ReplayTasks(ctx, tx, params)

		if err != nil {
			return nil, fmt.Errorf("failed to replay tasks for step id %s: %w", stepId, err)
		}

		storePayloadOpts := make([]StorePayloadOpts, 0, len(replayRes))

		for _, task := range replayRes {
			withPayload := V1TaskWithPayload{
				V1Task:  task,
				Runtime: nil,
			}

			if stepRunData, isInputReplaced := externalIdToStepRunData[task.ExternalID]; isInputReplaced {
				withPayload.Payload = stepRunData.Bytes()
				withPayload.TaskInputPayload = stepRunData.taskInputPayload(taskInputPayloadVersion(task.TaskInputPayloadVersion))
			}

			if task.PayloadReferenceID == nil {
				storePayloadOpts = append(storePayloadOpts, PayloadRef[TaskInputShape]{
					Id:         task.ID,
					InsertedAt: task.InsertedAt,
					ExternalId: task.ExternalID,
					TenantId:   tenantId,
				}.StoreOpts(NewPayload[TaskInputShape](withPayload.TaskInputPayload)))
			}

			res = append(res, &withPayload)

			if task.IdempotencyKey.Valid {
				taskIdToIdempotencyKey[withPayload.ID] = task.IdempotencyKey.String
			}

			idRetryCount := TaskIdInsertedAtRetryCount{
				Id:         withPayload.ID,
				InsertedAt: withPayload.InsertedAt,
				RetryCount: withPayload.RetryCount,
			}

			switch withPayload.InitialState {
			case sqlcv1.V1TaskInitialStateFAILED:
				eventTaskIdRetryCounts = append(eventTaskIdRetryCounts, idRetryCount)
				eventTaskExternalIds = append(eventTaskExternalIds, withPayload.ExternalID)
				eventDatas = append(eventDatas, NewFailedTaskOutputEventFromTask(&withPayload).Bytes())
				eventTypes = append(eventTypes, sqlcv1.V1TaskEventTypeFAILED)
			case sqlcv1.V1TaskInitialStateCANCELLED:
				eventTaskIdRetryCounts = append(eventTaskIdRetryCounts, idRetryCount)
				eventTaskExternalIds = append(eventTaskExternalIds, withPayload.ExternalID)
				eventDatas = append(eventDatas, NewCancelledTaskOutputEventFromTask(&withPayload).Bytes())
				eventTypes = append(eventTypes, sqlcv1.V1TaskEventTypeCANCELLED)
			case sqlcv1.V1TaskInitialStateSKIPPED:
				eventTaskIdRetryCounts = append(eventTaskIdRetryCounts, idRetryCount)
				eventTaskExternalIds = append(eventTaskExternalIds, withPayload.ExternalID)
				eventDatas = append(eventDatas, NewSkippedTaskOutputEventFromTask(&withPayload).Bytes())
				eventTypes = append(eventTypes, sqlcv1.V1TaskEventTypeCOMPLETED)
			case sqlcv1.V1TaskInitialStateQUEUED:
			}
		}

		if err := r.payloadStore.OverwriteExisting(ctx, tx, storePayloadOpts...); err != nil {
			return nil, fmt.Errorf("failed to overwrite payloads for step id %s: %w", stepId, err)
		}
	}

	_, err = r.createTaskEvents(
		ctx,
		tx,
		tenantId,
		eventTaskIdRetryCounts,
		eventTaskExternalIds,
		eventDatas,
		eventTypes,
		make([]string, len(eventTaskIdRetryCounts)),
		taskIdToIdempotencyKey,
		nil,
		nil,
	)

	if err != nil {
		return nil, fmt.Errorf("failed to create task events: %w", err)
	}

	// TODO: this should be moved to after the transaction commits
	saveQueueCache()

	return res, nil
}

func (r *sharedRepository) getConcurrencyExpressions(
	ctx context.Context,
	tx sqlcv1.DBTX,
	tenantId uuid.UUID,
	stepIdsToConfig map[uuid.UUID]*sqlcv1.ListStepsByIdsRow,
) (map[uuid.UUID][]*sqlcv1.V1StepConcurrency, error) {
	stepIdsWithExpressions := make(map[uuid.UUID]struct{})

	for _, step := range stepIdsToConfig {
		if step.ConcurrencyCount > 0 {
			stepIdsWithExpressions[step.ID] = struct{}{}
		}
	}

	if len(stepIdsWithExpressions) == 0 {
		return nil, nil
	}

	cacheKey := func(stepId uuid.UUID) string {
		return fmt.Sprintf("concurrency-strategies:%s:%s", tenantId, stepId)
	}

	sortStrategies := func(strats []*sqlcv1.V1StepConcurrency) {
		sort.SliceStable(strats, func(i, j int) bool {
			iStrat := strats[i]
			jStrat := strats[j]

			if iStrat.ParentStrategyID.Valid && jStrat.ParentStrategyID.Valid && iStrat.ParentStrategyID.Int64 != jStrat.ParentStrategyID.Int64 {
				return iStrat.ParentStrategyID.Int64 < jStrat.ParentStrategyID.Int64
			}

			if iStrat.ParentStrategyID.Valid && !jStrat.ParentStrategyID.Valid {
				return true
			}

			if !iStrat.ParentStrategyID.Valid && jStrat.ParentStrategyID.Valid {
				return false
			}

			return iStrat.ID < jStrat.ID
		})
	}

	stepIdToStrats := make(map[uuid.UUID][]*sqlcv1.V1StepConcurrency, len(stepIdsWithExpressions))

	// Only hit the DB for step IDs that aren't cached.
	missingStepIds := make([]uuid.UUID, 0, len(stepIdsWithExpressions))
	missingStepIdStrs := make([]uuid.UUID, 0, len(stepIdsWithExpressions))

	for stepId := range stepIdsWithExpressions {
		if cached, ok := r.concurrencyStrategyCache.Get(cacheKey(stepId)); ok {
			stepIdToStrats[stepId] = cached.([]*sqlcv1.V1StepConcurrency)
			continue
		}

		missingStepIds = append(missingStepIds, stepId)
		missingStepIdStrs = append(missingStepIdStrs, stepId)
	}

	if len(missingStepIds) == 0 {
		return stepIdToStrats, nil
	}

	strats, err := r.queries.ListConcurrencyStrategiesByStepId(ctx, tx, sqlcv1.ListConcurrencyStrategiesByStepIdParams{
		Tenantid: tenantId,
		Stepids:  missingStepIds,
	})
	if err != nil {
		return nil, err
	}

	fetchedByStepId := enumerables.GroupBy(strats, func(strat *sqlcv1.V1StepConcurrency) uuid.UUID { return strat.StepID })

	// Populate cache for all missing step IDs, including negative-caching empty results.
	for _, stepId := range missingStepIdStrs {
		stepStrats := fetchedByStepId[stepId]
		hasTenantRef := false

		if stepStrats == nil {
			stepStrats = []*sqlcv1.V1StepConcurrency{}
		} else {
			// Sort by row id first: creation order encodes the user-declared chain order.
			sortStrategies(stepStrats)

			// Then resolve rows referencing a tenant strategy to the tenant strategy's id,
			// so task slots carry the shared id. This must happen after sorting, since the
			// tenant strategy's own id says nothing about this step's chain order.
			for _, strat := range stepStrats {
				if strat.TenantStrategyID.Valid {
					strat.ID = strat.TenantStrategyID.Int64
					hasTenantRef = true
				}
			}
		}

		// Steps referencing tenant-scoped strategies are never cached: their definitions
		// are mutable (re-registration updates them in place, on any engine), and a cached
		// copy would apply a stale expression. The referencing rows are kept in sync in
		// the database by the v1_tenant_concurrency update trigger, so reading through is
		// always current, and the lookup is a cheap indexed read per insert batch.
		if !hasTenantRef {
			r.concurrencyStrategyCache.Set(cacheKey(stepId), stepStrats)
		}

		stepIdToStrats[stepId] = stepStrats
	}

	return stepIdToStrats, nil
}

func (r *sharedRepository) getStepExpressions(
	ctx context.Context,
	tx sqlcv1.DBTX,
	stepIdsToConfig map[uuid.UUID]*sqlcv1.ListStepsByIdsRow,
) (map[uuid.UUID][]*sqlcv1.StepExpression, error) {
	stepIdsWithExpressions := make(map[uuid.UUID]struct{})

	for _, step := range stepIdsToConfig {
		if step.ExprCount > 0 {
			stepIdsWithExpressions[step.ID] = struct{}{}
		}
	}

	if len(stepIdsWithExpressions) == 0 {
		return map[uuid.UUID][]*sqlcv1.StepExpression{}, nil
	}

	stepIds := make([]uuid.UUID, 0, len(stepIdsWithExpressions))
	stepIdToExpressions := make(map[uuid.UUID][]*sqlcv1.StepExpression)

	// a step's expressions are immutable (a new workflow version creates new step ids), so
	// the stepIdExpressionsCache TTL only bounds memory; cached slices are read-only
	for stepId := range stepIdsWithExpressions {
		if cached, found := r.stepIdExpressionsCache.Get(stepId); found {
			stepIdToExpressions[stepId] = cached
			continue
		}

		stepIds = append(stepIds, stepId)
	}

	if len(stepIds) == 0 {
		return stepIdToExpressions, nil
	}

	expressions, err := r.queries.ListStepExpressions(ctx, tx, stepIds)

	if err != nil {
		return nil, err
	}

	for _, expression := range expressions {
		stepId := expression.StepId

		if _, ok := stepIdToExpressions[stepId]; !ok {
			stepIdToExpressions[stepId] = make([]*sqlcv1.StepExpression, 0)
		}

		stepIdToExpressions[stepId] = append(stepIdToExpressions[stepId], expression)
	}

	// cache empty results too, so every step id is looked up at most once per TTL
	for _, stepId := range stepIds {
		if _, ok := stepIdToExpressions[stepId]; !ok {
			stepIdToExpressions[stepId] = []*sqlcv1.StepExpression{}
		}

		r.stepIdExpressionsCache.Add(stepId, stepIdToExpressions[stepId])
	}

	return stepIdToExpressions, nil
}

// createTaskEventsAfterRelease queues the writes whose results nobody reads in pendingWrites. The
// caller must send them.
func (r *sharedRepository) createTaskEventsAfterRelease(
	ctx context.Context,
	tx sqlcv1.DBTX,
	pendingWrites *writeBatch,
	tenantId uuid.UUID,
	taskIdRetryCounts []TaskIdInsertedAtRetryCount,
	outputs [][]byte,
	payloadReferenceIds []*uuid.UUID,
	releasedTasks []*sqlcv1.ReleaseTasksRow,
	eventType sqlcv1.V1TaskEventType,
) ([]InternalTaskEvent, []SatisfiedEntry, error) {
	if len(taskIdRetryCounts) != len(releasedTasks) || len(taskIdRetryCounts) != len(outputs) {
		return nil, nil, fmt.Errorf("failed to release all tasks")
	}

	if payloadReferenceIds != nil && len(payloadReferenceIds) != len(releasedTasks) {
		return nil, nil, fmt.Errorf("mismatched task and payload reference id lengths")
	}

	datas := make([][]byte, len(releasedTasks))
	externalIds := make([]uuid.UUID, len(releasedTasks))
	isCurrentRetry := make([]bool, len(releasedTasks))
	taskIdToIdempotencyKey := make(map[int64]string, len(releasedTasks))

	for i, releasedTask := range releasedTasks {
		datas[i] = outputs[i]
		externalIds[i] = releasedTask.ExternalID
		isCurrentRetry[i] = releasedTask.IsCurrentRetry
		if releasedTask.IdempotencyKey.Valid {
			taskIdToIdempotencyKey[releasedTask.ID] = releasedTask.IdempotencyKey.String
		}
	}

	// filter out any rows which are not the current retry
	filteredTaskIdRetryCounts := make([]TaskIdInsertedAtRetryCount, 0)
	filteredDatas := make([][]byte, 0)
	filteredExternalIds := make([]uuid.UUID, 0)

	var filteredPayloadReferenceIds []*uuid.UUID

	operatorStepChildCompletions := make([]OperatorStepChildCompletion, 0)

	for i := range len(datas) {
		if !isCurrentRetry[i] {
			continue
		}

		filteredTaskIdRetryCounts = append(filteredTaskIdRetryCounts, taskIdRetryCounts[i])
		filteredDatas = append(filteredDatas, datas[i])
		filteredExternalIds = append(filteredExternalIds, externalIds[i])

		if payloadReferenceIds != nil {
			filteredPayloadReferenceIds = append(filteredPayloadReferenceIds, payloadReferenceIds[i])
		}

		if IsOperatorStepChild(releasedTasks[i]) {
			outputEvent := &TaskOutputEvent{}

			if err := json.Unmarshal(datas[i], outputEvent); err != nil {
				return nil, nil, fmt.Errorf("failed to decode output event for operator step child %s: %w", releasedTasks[i].ExternalID, err)
			}

			operatorStepChildCompletions = append(operatorStepChildCompletions, OperatorStepChildCompletion{
				ReleasedTask: releasedTasks[i],
				OutputEvent:  outputEvent,
			})
		}
	}

	internalEvents, err := r.createTaskEvents(
		ctx,
		pendingWrites,
		tenantId,
		filteredTaskIdRetryCounts,
		filteredExternalIds,
		filteredDatas,
		makeEventTypeArr(eventType, len(filteredExternalIds)),
		make([]string, len(filteredExternalIds)),
		taskIdToIdempotencyKey,
		nil,
		filteredPayloadReferenceIds,
	)

	if err != nil {
		return nil, nil, err
	}

	// Satisfying the parents' entries locks their log files. The release and the events must be
	// written before that lock is taken, so that every finalization locks in the same order.
	if len(operatorStepChildCompletions) > 0 {
		if err := pendingWrites.send(ctx, tx); err != nil {
			return nil, nil, err
		}
	}

	directCompletions, err := r.operatorStepChildrenCompletingDirectly(ctx, tx, tenantId, operatorStepChildCompletions)

	if err != nil {
		return nil, nil, err
	}

	satisfiedEntries, err := r.satisfyOperatorStepChildEntries(ctx, tx, pendingWrites, tenantId, directCompletions)

	if err != nil {
		return nil, nil, err
	}

	directlyCompletedTaskIds := enumerables.ToSet(directCompletions, func(completion OperatorStepChildCompletion) int64 {
		return completion.ReleasedTask.ID
	})

	// nothing waits on an internal event for an operator step child: its orchestrator was notified above
	internalEvents = slices.DeleteFunc(internalEvents, func(event InternalTaskEvent) bool {
		_, isDirectlyCompleted := directlyCompletedTaskIds[event.TaskID]
		return isDirectlyCompleted
	})

	return internalEvents, satisfiedEntries, nil
}

type ReleaseIdempotencyKeysOpt struct {
	*TaskIdInsertedAtRetryCount
	EventType sqlcv1.V1TaskEventType
}

func (r *sharedRepository) releaseIdempotencyKeysForStatusPolicies(
	ctx context.Context,
	dbtx sqlcv1.DBTX,
	opts []ReleaseIdempotencyKeysOpt,
) error {
	// !! IMPORTANT: this only gets called when a task reaches a terminal state (exhausted all retries, completed, etc.)
	// which means we want to evict any idempotency keys that still are live and tied to the task at this point
	taskIds := make([]int64, len(opts))
	taskInsertedAts := make([]pgtype.Timestamptz, len(opts))
	taskRetryCounts := make([]int32, len(opts))

	for i, opt := range opts {
		taskIds[i] = opt.Id
		taskInsertedAts[i] = opt.InsertedAt
		taskRetryCounts[i] = opt.RetryCount
	}

	taskInsertedAtBounds := sqlchelpers.PartitionPruningTimeBounds(taskInsertedAts)

	return r.queries.ReleaseIdempotencyKeys(ctx, dbtx, sqlcv1.ReleaseIdempotencyKeysParams{
		Taskids:           taskIds,
		Taskinsertedats:   taskInsertedAts,
		Mintaskinsertedat: taskInsertedAtBounds.Min,
		Maxtaskinsertedat: taskInsertedAtBounds.Max,
		Taskretrycounts:   taskRetryCounts,
	})
}

func (r *sharedRepository) createTaskEvents(
	ctx context.Context,
	dbtx sqlcv1.DBTX,
	tenantId uuid.UUID,
	tasks []TaskIdInsertedAtRetryCount,
	taskExternalIds []uuid.UUID,
	eventDatas [][]byte,
	eventTypes []sqlcv1.V1TaskEventType,
	eventKeys []string,
	taskIdToIdempotencyKey map[int64]string,
	childExternalIdsByIndex []*uuid.UUID,
	payloadReferenceIdsByIndex []*uuid.UUID,
) ([]InternalTaskEvent, error) {
	if len(tasks) != len(eventDatas) {
		return nil, fmt.Errorf("mismatched task and event data lengths")
	}

	if childExternalIdsByIndex != nil && len(childExternalIdsByIndex) != len(tasks) {
		return nil, fmt.Errorf("mismatched task and child external id lengths")
	}

	if payloadReferenceIdsByIndex != nil && len(payloadReferenceIdsByIndex) != len(tasks) {
		return nil, fmt.Errorf("mismatched task and payload reference id lengths")
	}

	// the common insert path (every task born QUEUED) has no events to write: skip the
	// statement and the payload store round trip
	if len(tasks) == 0 {
		return []InternalTaskEvent{}, nil
	}

	taskIds := make([]int64, len(tasks))
	taskInsertedAts := make([]pgtype.Timestamptz, len(tasks))
	retryCounts := make([]int32, len(tasks))
	eventTypesStrs := make([]string, len(tasks))
	paramDatas := make([][]byte, len(tasks))
	paramKeys := make([]pgtype.Text, len(tasks))
	externalIds := make([]uuid.UUID, len(tasks))
	childExternalIds := make([]uuid.UUID, len(tasks))
	payloadReferenceIds := make([]uuid.UUID, len(tasks))

	internalTaskEvents := make([]InternalTaskEvent, len(tasks))

	releaseIdempotencyKeysOpts := make([]ReleaseIdempotencyKeysOpt, 0, len(tasks))

	for i, task := range tasks {
		taskIds[i] = task.Id
		taskInsertedAts[i] = task.InsertedAt
		retryCounts[i] = task.RetryCount
		eventTypesStrs[i] = string(eventTypes[i])

		externalId := uuid.New()
		externalIds[i] = externalId

		if childExternalIdsByIndex != nil && childExternalIdsByIndex[i] != nil {
			childExternalIds[i] = *childExternalIdsByIndex[i]
		} else {
			childExternalIds[i] = uuid.Nil
		}

		if payloadReferenceIdsByIndex != nil && payloadReferenceIdsByIndex[i] != nil {
			// the readers of signal event payloads look them up under the event's own key
			if eventTypes[i] == sqlcv1.V1TaskEventTypeSIGNALCREATED || eventTypes[i] == sqlcv1.V1TaskEventTypeSIGNALCOMPLETED {
				return nil, fmt.Errorf("a %s event cannot store its payload under a payload reference id", eventTypes[i])
			}

			payloadReferenceIds[i] = *payloadReferenceIdsByIndex[i]
		} else {
			payloadReferenceIds[i] = uuid.Nil
		}

		if eventKeys[i] != "" {
			paramKeys[i] = pgtype.Text{
				String: eventKeys[i],
				Valid:  true,
			}
		}

		internalTaskEvents[i] = InternalTaskEvent{
			TaskID:         task.Id,
			TaskExternalID: taskExternalIds[i],
			TenantID:       tenantId,
			RetryCount:     task.RetryCount,
			EventType:      eventTypes[i],
			EventKey:       eventKeys[i],
			Data:           eventDatas[i],
		}

		if idempotencyKey, ok := taskIdToIdempotencyKey[task.Id]; ok && idempotencyKey != "" {
			releaseIdempotencyKeysOpts = append(
				releaseIdempotencyKeysOpts, ReleaseIdempotencyKeysOpt{
					TaskIdInsertedAtRetryCount: &TaskIdInsertedAtRetryCount{
						Id:         task.Id,
						InsertedAt: task.InsertedAt,
						RetryCount: task.RetryCount,
					},
					EventType: eventTypes[i],
				},
			)
		}
	}

	payloadInlineContents := enumerables.Map(eventDatas, func(eventData []byte) []byte {
		if NewPayload[TaskCompletionEventShape](eventData).IsEmpty() {
			return nil
		}

		return eventData
	})

	err := r.queries.CreateTaskEvents(ctx, dbtx, sqlcv1.CreateTaskEventsParams{
		Tenantid:              tenantId,
		Taskids:               taskIds,
		Taskinsertedats:       taskInsertedAts,
		Retrycounts:           retryCounts,
		Eventtypes:            eventTypesStrs,
		Datas:                 paramDatas,
		Eventkeys:             paramKeys,
		Externalids:           externalIds,
		Childexternalids:      childExternalIds,
		Payloadreferenceids:   payloadReferenceIds,
		Payloadinlinecontents: payloadInlineContents,
	})

	if err != nil {
		return nil, err
	}

	if len(releaseIdempotencyKeysOpts) > 0 {
		if err := r.releaseIdempotencyKeysForStatusPolicies(ctx, dbtx, releaseIdempotencyKeysOpts); err != nil {
			return nil, fmt.Errorf("failed to release idempotency keys: %w", err)
		}
	}

	return internalTaskEvents, nil
}

func makeEventTypeArr(status sqlcv1.V1TaskEventType, n int) []sqlcv1.V1TaskEventType {
	a := make([]sqlcv1.V1TaskEventType, n)

	for i := range a {
		a[i] = status
	}

	return a
}

func (r *TaskRepositoryImpl) ReplayTasks(ctx context.Context, tenantId uuid.UUID, tasks []TaskIdInsertedAtRetryCount) (*ReplayTasksResult, error) {
	db := r.pool.ForTenant(tenantId)

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, db, r.l)

	if err != nil {
		return nil, err
	}

	defer rollback()

	taskIds := make([]int64, len(tasks))
	taskInsertedAts := make([]pgtype.Timestamptz, len(tasks))

	for i, task := range tasks {
		taskIds[i] = task.Id
		taskInsertedAts[i] = task.InsertedAt
	}

	// list tasks (and augment with task descendants) and locks them for update
	lockedTasks, err := r.queries.ListTasksForReplay(ctx, tx, sqlcv1.ListTasksForReplayParams{
		Taskids:           taskIds,
		Taskinsertedats:   taskInsertedAts,
		Mintaskinsertedat: sqlchelpers.MinTimestamptz(taskInsertedAts),
		Tenantid:          tenantId,
	})

	if err != nil {
		return nil, fmt.Errorf("failed to list tasks for replay: %w", err)
	}

	lockedTaskIds := make([]int64, len(lockedTasks))
	lockedTaskInsertedAts := make([]pgtype.Timestamptz, len(lockedTasks))
	subtreeStepIds := make(map[int64]map[uuid.UUID]bool) // dag id -> step id -> true
	subtreeExternalIds := make(map[uuid.UUID]struct{})
	dagIdsToLockMap := make(map[int64]pgtype.Timestamptz)
	minInsertedAt := sqlchelpers.TimestamptzFromTime(time.Now()) // current time as a placeholder - will be overwritten

	for i, task := range lockedTasks {
		lockedTaskIds[i] = task.ID
		lockedTaskInsertedAts[i] = task.InsertedAt

		if task.DagID.Valid {
			if _, ok := subtreeStepIds[task.DagID.Int64]; !ok {
				subtreeStepIds[task.DagID.Int64] = make(map[uuid.UUID]bool)
			}

			subtreeStepIds[task.DagID.Int64][task.StepID] = true
			subtreeExternalIds[task.ExternalID] = struct{}{}

			dagIdsToLockMap[task.DagID.Int64] = task.DagInsertedAt
		}

		if task.InsertedAt.Time.Before(minInsertedAt.Time) {
			minInsertedAt = task.InsertedAt
		}
	}

	// lock all tasks in the DAGs
	dagIdsToLock := make([]int64, 0, len(dagIdsToLockMap))
	dagInsertedAtsToLock := make([]pgtype.Timestamptz, 0, len(dagIdsToLockMap))

	for dagId, dagInsertedAt := range dagIdsToLockMap {
		dagIdsToLock = append(dagIdsToLock, dagId)
		dagInsertedAtsToLock = append(dagInsertedAtsToLock, dagInsertedAt)
	}

	successfullyLockedDAGsMap := make(map[int64]bool)
	successfullyLockedDAGIds := make([]int64, 0, len(dagIdsToLock))
	successfullyLockedDAGInsertedAts := make([]pgtype.Timestamptz, 0, len(dagIdsToLock))

	if len(dagIdsToLock) > 0 {
		dagInsertedAtBounds := sqlchelpers.PartitionPruningTimeBounds(dagInsertedAtsToLock)

		successfullyLockedDAGs, err := r.queries.LockDAGsForReplay(ctx, tx, sqlcv1.LockDAGsForReplayParams{
			Dagids:           dagIdsToLock,
			Daginsertedats:   dagInsertedAtsToLock,
			Mindaginsertedat: dagInsertedAtBounds.Min,
			Maxdaginsertedat: dagInsertedAtBounds.Max,
			Tenantid:         tenantId,
		})

		if err != nil {
			return nil, fmt.Errorf("failed to lock DAGs for replay: %w", err)
		}

		for _, dag := range successfullyLockedDAGs {
			successfullyLockedDAGsMap[dag.ID] = true
			successfullyLockedDAGIds = append(successfullyLockedDAGIds, dag.ID)
			successfullyLockedDAGInsertedAts = append(successfullyLockedDAGInsertedAts, dag.InsertedAt)
		}
	}

	// Discard tasks which can't be replayed. Discard rules are as follows:
	// 1. If a task is in a running state, discard it.
	// 2. If a task is in a running state and has a DAG id, discard all tasks in the DAG.
	// 3. If a task has a DAG id but it is not present in the successfully locked DAGs, discard it.
	dagIdsFailedPreflight := make(map[int64]bool)

	if len(successfullyLockedDAGIds) > 0 {
		preflightDAGs, err := r.queries.PreflightCheckDAGsForReplay(ctx, tx, sqlcv1.PreflightCheckDAGsForReplayParams{
			Dagids:           successfullyLockedDAGIds,
			Daginsertedats:   successfullyLockedDAGInsertedAts,
			Mindaginsertedat: sqlchelpers.MinTimestamptz(successfullyLockedDAGInsertedAts),
			Tenantid:         tenantId,
		})

		if err != nil {
			return nil, fmt.Errorf("failed to preflight check DAGs for replay: %w", err)
		}

		for _, dag := range preflightDAGs {
			if dag.StepCount != dag.TaskCount {
				dagIdsFailedPreflight[dag.ID] = true
			}
		}
	}

	failedPreflightChecks, err := r.queries.PreflightCheckTasksForReplay(ctx, tx, sqlcv1.PreflightCheckTasksForReplayParams{
		Taskids:         lockedTaskIds,
		Taskinsertedats: lockedTaskInsertedAts,
		Tenantid:        tenantId,
		Mininsertedat:   minInsertedAt,
	})

	if err != nil {
		return nil, fmt.Errorf("failed to preflight check tasks for replay: %w", err)
	}

	tasksFailedPreflight := enumerables.ToSet(failedPreflightChecks, func(task *sqlcv1.PreflightCheckTasksForReplayRow) int64 { return task.ID })

	// group tasks by their dag_id, if it exists
	dagIdsToChildTasks := make(map[int64][]*sqlcv1.ListTasksForReplayRow)
	dagIdsToDagInsertedAts := make(map[int64]pgtype.Timestamptz, 0)

	// figure out which tasks to replay immediately
	replayOpts := make([]ReplayTaskOpts, 0)
	replayedTasks := make([]TaskIdInsertedAtRetryCount, 0)

	retrieveOpts := make([]PayloadRef[TaskInputShape], len(lockedTasks))

	for i, task := range lockedTasks {
		retrieveOpts[i] = PayloadRef[TaskInputShape]{
			Id:                 task.ID,
			InsertedAt:         task.InsertedAt,
			TenantId:           tenantId,
			ExternalId:         task.ExternalID,
			PayloadReferenceId: task.PayloadReferenceID,
		}
	}

	payloads, err := r.payloadStore.TaskInputs().Retrieve(ctx, tx, retrieveOpts...)

	if err != nil {
		return nil, fmt.Errorf("failed to bulk retrieve task inputs: %w", err)
	}

	additionalMetadataRefs := make([]PayloadRef[TaskAdditionalMetadataShape], 0, len(lockedTasks))

	for _, task := range lockedTasks {
		if task.AdditionalMetadataPayloadReferenceID != nil {
			additionalMetadataRefs = append(additionalMetadataRefs, TaskAdditionalMetadataPayloadRef(tenantId, task.ID, task.InsertedAt, task.AdditionalMetadataPayloadReferenceID))
		}
	}

	additionalMetadatas, err := r.payloadStore.TaskAdditionalMetadata().Retrieve(ctx, tx, additionalMetadataRefs...)

	if err != nil {
		return nil, fmt.Errorf("failed to bulk retrieve task additional metadata: %w", err)
	}

	for _, task := range lockedTasks {
		// check whether to discard the task
		if task.DagID.Valid && !successfullyLockedDAGsMap[task.DagID.Int64] {
			r.l.Warn().Ctx(ctx).Int64("task_id", task.ID).Msg("discarding task, could not lock DAG")
			continue
		}

		if task.DagID.Valid && dagIdsFailedPreflight[task.DagID.Int64] {
			r.l.Warn().Ctx(ctx).Int64("task_id", task.ID).Msg("discarding task, failed preflight check for DAG")
			continue
		}

		if enumerables.HasKey(tasksFailedPreflight, task.ID) {
			r.l.Warn().Ctx(ctx).Int64("task_id", task.ID).Msg("discarding task, failed preflight check")
			continue
		}

		replayedTasks = append(replayedTasks, TaskIdInsertedAtRetryCount{
			Id:         task.ID,
			InsertedAt: task.InsertedAt,
			RetryCount: task.RetryCount,
		})

		if task.DagID.Valid {
			dagIdsToDagInsertedAts[task.DagID.Int64] = task.DagInsertedAt
		}

		if task.DagID.Valid && len(task.Parents) > 0 {
			isParentBeingReplayed := false
			for _, parent := range task.Parents {
				if subtreeStepIds[task.DagID.Int64][parent] {
					isParentBeingReplayed = true
					break
				}
			}

			if isParentBeingReplayed {
				if _, ok := dagIdsToChildTasks[task.DagID.Int64]; !ok {
					dagIdsToChildTasks[task.DagID.Int64] = make([]*sqlcv1.ListTasksForReplayRow, 0)
				}

				dagIdsToChildTasks[task.DagID.Int64] = append(dagIdsToChildTasks[task.DagID.Int64], task)

				continue
			}
		}

		if task.DagID.Valid && task.JobKind == sqlcv1.JobKindONFAILURE {
			// we need to check if there are other steps in the subtree
			doesOnFailureHaveOtherSteps := false

			for stepId := range subtreeStepIds[task.DagID.Int64] {
				if stepId == task.StepID {
					continue
				}

				doesOnFailureHaveOtherSteps = true
				break
			}

			if doesOnFailureHaveOtherSteps {
				if _, ok := dagIdsToChildTasks[task.DagID.Int64]; !ok {
					dagIdsToChildTasks[task.DagID.Int64] = make([]*sqlcv1.ListTasksForReplayRow, 0)
				}

				dagIdsToChildTasks[task.DagID.Int64] = append(dagIdsToChildTasks[task.DagID.Int64], task)

				continue
			}
		}

		retrieveOpt := PayloadRef[TaskInputShape]{
			Id:                 task.ID,
			InsertedAt:         task.InsertedAt,
			TenantId:           tenantId,
			ExternalId:         task.ExternalID,
			PayloadReferenceId: task.PayloadReferenceID,
		}

		input := RetrievePayloadOrFallback(payloads, retrieveOpt, task.Input)

		var triggeringEventKey *string
		if task.TriggeringEventKey.Valid {
			triggeringEventKey = &task.TriggeringEventKey.String
		}

		replayOpts = append(replayOpts, ReplayTaskOpts{
			TaskId:       task.ID,
			InsertedAt:   task.InsertedAt,
			StepId:       task.StepID,
			ExternalId:   task.ExternalID,
			InitialState: sqlcv1.V1TaskInitialStateQUEUED,
			AdditionalMetadata: RetrievePayloadOrFallback(
				additionalMetadatas,
				TaskAdditionalMetadataPayloadRef(tenantId, task.ID, task.InsertedAt, task.AdditionalMetadataPayloadReferenceID),
				task.AdditionalMetadata,
			).Bytes(),
			DesiredWorkerLabel:        task.DesiredWorkerLabel,
			TriggeringEventExternalId: task.TriggeringEventExternalID,
			TriggeringEventKey:        triggeringEventKey,
			// NOTE: we require the input to be passed in to the replay method so we can re-evaluate the concurrency keys
			// Ideally we could preserve the same concurrency keys, but the replay tasks method is currently unaware of existing concurrency
			// keys because they may change between retries.
			Input: r.newTaskInputFromTaskInputPayload(taskInputPayloadVersion(task.TaskInputPayloadVersion), input.Bytes()),
		})
	}

	dagIdsArr := make([]int64, 0, len(dagIdsToDagInsertedAts))
	dagInsertedAtsArr := make([]pgtype.Timestamptz, 0, len(dagIdsToDagInsertedAts))

	for dagId, dagInsertedAt := range dagIdsToDagInsertedAts {
		dagIdsArr = append(dagIdsArr, dagId)
		dagInsertedAtsArr = append(dagInsertedAtsArr, dagInsertedAt)
	}

	dagIdsToAllTasks := make(map[int64][]*sqlcv1.ListAllTasksInDagsRow)
	stepIdsInDAGs := make([]uuid.UUID, 0)

	if len(dagIdsArr) > 0 {
		allTasksInDAGs, err := r.queries.ListAllTasksInDags(ctx, tx, sqlcv1.ListAllTasksInDagsParams{
			Dagids:           dagIdsArr,
			Daginsertedats:   dagInsertedAtsArr,
			Mindaginsertedat: sqlchelpers.MinTimestamptz(dagInsertedAtsArr),
			Tenantid:         tenantId,
		})

		if err != nil {
			return nil, fmt.Errorf("failed to list all tasks in DAGs: %w", err)
		}

		for _, task := range allTasksInDAGs {
			if _, ok := dagIdsToAllTasks[task.DagID.Int64]; !ok {
				dagIdsToAllTasks[task.DagID.Int64] = make([]*sqlcv1.ListAllTasksInDagsRow, 0)
			}

			stepIdsInDAGs = append(stepIdsInDAGs, task.StepID)

			dagIdsToAllTasks[task.DagID.Int64] = append(dagIdsToAllTasks[task.DagID.Int64], task)
		}
	}

	upsertedTasks := make([]*V1TaskWithPayload, 0)

	// NOTE: the tasks which are passed in represent a *subtree* of the DAG.
	if len(replayOpts) > 0 {
		upsertedTasks, err = r.replayTasks(ctx, tx, tenantId, replayOpts)

		if err != nil {
			return nil, fmt.Errorf("failed to replay existing tasks: %w", err)
		}
	}

	if err := r.deleteCompletionMatchesForRequeuedOperatorStepChildren(ctx, tx, tenantId, lockedTasks, upsertedTasks); err != nil {
		return nil, err
	}

	// for any tasks which are child tasks, we need to reset the match signals for the parent tasks
	spawnedChildTasks := enumerables.Filter(lockedTasks, func(task *sqlcv1.ListTasksForReplayRow) bool {
		return task.ParentTaskID.Valid && !isOperatorStepChild(task.ParentTaskID, task.ParentTaskInsertedAt, task.ParentTaskExternalID, task.WorkflowRunID)
	})

	eventMatches := make([]CreateMatchOpts, 0)

	if len(spawnedChildTasks) > 0 && !r.childRunDirectSpawn {
		// construct a list of signals to reset
		signalEventKeys := make([]string, 0)
		parentTaskIds := make([]int64, 0)
		parentTaskInsertedAts := make([]pgtype.Timestamptz, 0)

		for _, task := range spawnedChildTasks {
			if !task.ChildIndex.Valid {
				// TODO: handle error better/check with validation that this won't happen
				r.l.Error().Ctx(ctx).Msg("could not find child key or index for child workflow")
				continue
			}

			var childKey *string

			if task.ChildKey.Valid {
				childKey = &task.ChildKey.String
			}

			var parentExternalId uuid.UUID

			if task.ParentTaskExternalID != nil {
				parentExternalId = *task.ParentTaskExternalID
			}
			k := getChildSignalEventKey(parentExternalId, task.StepIndex, task.ChildIndex.Int64, childKey)

			signalEventKeys = append(signalEventKeys, k)
			parentTaskIds = append(parentTaskIds, task.ParentTaskID.Int64)
			parentTaskInsertedAts = append(parentTaskInsertedAts, task.ParentTaskInsertedAt)

			eventMatches = append(eventMatches, CreateMatchOpts{
				Kind:                 sqlcv1.V1MatchKindSIGNAL,
				Conditions:           getChildWorkflowGroupMatches(task.ExternalID, task.StepReadableID),
				SignalExternalId:     task.ParentTaskExternalID,
				SignalTaskId:         &task.ParentTaskID.Int64,
				SignalTaskInsertedAt: task.ParentTaskInsertedAt,
				SignalTaskExternalId: &task.ExternalID,
				SignalKey:            &k,
			})
		}

		parentTaskInsertedAtBounds := sqlchelpers.PartitionPruningTimeBounds(parentTaskInsertedAts)

		err = r.queries.DeleteMatchingSignalEvents(ctx, tx, sqlcv1.DeleteMatchingSignalEventsParams{
			Tenantid:          tenantId,
			Eventkeys:         signalEventKeys,
			Taskids:           parentTaskIds,
			Taskinsertedats:   parentTaskInsertedAts,
			Mintaskinsertedat: parentTaskInsertedAtBounds.Min,
			Maxtaskinsertedat: parentTaskInsertedAtBounds.Max,
			Eventtype:         sqlcv1.V1TaskEventTypeSIGNALCOMPLETED,
		})

		if err != nil {
			return nil, fmt.Errorf("failed to delete matching signal events: %w", err)
		}
	}

	// For any DAGs, reset all match conditions which refer to internal events within the subtree of the DAG.
	// we do not reset other match conditions (for example, ones which refer to completed events for tasks
	// which are outside of this subtree). otherwise, we would end up in a state where these events would
	// never be matched.
	// if any steps have additional match conditions, query for the additional matches
	stepsToAdditionalMatches := make(map[uuid.UUID][]*sqlcv1.V1StepMatchCondition)

	if len(stepIdsInDAGs) > 0 {
		additionalMatches, listErr := r.queries.ListStepMatchConditions(ctx, tx, sqlcv1.ListStepMatchConditionsParams{
			Stepids:  enumerables.Uniq(stepIdsInDAGs),
			Tenantid: tenantId,
		})

		if listErr != nil {
			return nil, fmt.Errorf("failed to list step match conditions: %w", listErr)
		}

		for _, match := range additionalMatches {
			stepId := match.StepID

			stepsToAdditionalMatches[stepId] = append(stepsToAdditionalMatches[stepId], match)
		}
	}

	for dagId, tasks := range dagIdsToChildTasks {
		allTasks := dagIdsToAllTasks[dagId]

		for _, task := range tasks {
			taskExternalId := task.ExternalID
			stepId := task.StepID
			switch task.JobKind {
			case sqlcv1.JobKindONFAILURE:
				conditions := make([]GroupMatchCondition, 0)
				groupId := uuid.New()

				for _, otherTask := range allTasks {
					if otherTask.StepID == stepId {
						continue
					}

					otherExternalId := otherTask.ExternalID
					readableId := otherTask.StepReadableID

					conditions = append(conditions, getParentOnFailureGroupMatches(groupId, otherExternalId, readableId)...)
				}

				eventMatches = append(eventMatches, CreateMatchOpts{
					Kind:              sqlcv1.V1MatchKindTRIGGER,
					Conditions:        conditions,
					TriggerExternalId: &taskExternalId,
					TriggerStepId:     &stepId,
					TriggerStepIndex: pgtype.Int8{
						Int64: task.StepIndex,
						Valid: true,
					},
					TriggerDAGId:               &task.DagID.Int64,
					TriggerDAGInsertedAt:       task.DagInsertedAt,
					TriggerDesiredWorkerLabels: task.DesiredWorkerLabel,
					TriggerEventExternalId:     task.TriggeringEventExternalID,
					TriggerEventKey:            task.TriggeringEventKey,
					// NOTE: we don't need to set parent task id/child index/child key because
					// the task already exists
					TriggerExistingTaskId:         &task.ID,
					TriggerExistingTaskInsertedAt: task.InsertedAt,
				})
			case sqlcv1.JobKindDEFAULT:
				conditions := make([]GroupMatchCondition, 0)

				cancelGroupId := uuid.New()

				additionalMatches, ok := stepsToAdditionalMatches[stepId]

				if !ok {
					additionalMatches = make([]*sqlcv1.V1StepMatchCondition, 0)
				}

				for _, parent := range task.Parents {
					// FIXME: n^2 complexity here, fix it.
					for _, otherTask := range allTasks {
						if otherTask.StepID == parent {
							parentExternalId := otherTask.ExternalID
							readableId := otherTask.StepReadableID

							hasUserEventOrSleepMatches := false
							hasAnySkippingParentOverrides := false

							parentOverrideMatches := make([]*sqlcv1.V1StepMatchCondition, 0)

							for _, match := range additionalMatches {
								if match.Kind == sqlcv1.V1StepMatchConditionKindPARENTOVERRIDE {
									if match.ParentReadableID.String == readableId {
										parentOverrideMatches = append(parentOverrideMatches, match)
									}

									if match.Action == sqlcv1.V1MatchConditionActionSKIP {
										hasAnySkippingParentOverrides = true
									}
								} else {
									hasUserEventOrSleepMatches = true
								}
							}

							conditions = append(conditions, getParentInDAGGroupMatch(cancelGroupId, parentExternalId, readableId, parentOverrideMatches, hasUserEventOrSleepMatches, hasAnySkippingParentOverrides)...)
						}
					}
				}

				// create an event match
				eventMatches = append(eventMatches, CreateMatchOpts{
					Kind:              sqlcv1.V1MatchKindTRIGGER,
					Conditions:        conditions,
					TriggerExternalId: &taskExternalId,
					TriggerStepId:     &stepId,
					TriggerStepIndex: pgtype.Int8{
						Int64: task.StepIndex,
						Valid: true,
					},
					TriggerDAGId:               &task.DagID.Int64,
					TriggerDAGInsertedAt:       task.DagInsertedAt,
					TriggerDesiredWorkerLabels: task.DesiredWorkerLabel,
					TriggerEventExternalId:     task.TriggeringEventExternalID,
					TriggerEventKey:            task.TriggeringEventKey,
					// NOTE: we don't need to set parent task id/child index/child key because
					// the task already exists
					TriggerExistingTaskId:         &task.ID,
					TriggerExistingTaskInsertedAt: task.InsertedAt,
				})
			}
		}
	}

	// reconstruct group conditions
	reconstructedMatches, candidateEvents, err := r.reconstructGroupConditions(ctx, tx, tenantId, subtreeExternalIds, eventMatches)

	if err != nil {
		return nil, fmt.Errorf("failed to reconstruct group conditions: %w", err)
	}

	// create the event matches
	err = r.createEventMatches(ctx, tx, tenantId, reconstructedMatches)

	if err != nil {
		return nil, fmt.Errorf("failed to create event matches: %w", err)
	}

	// process event matches
	// TODO: signal the event matches to the caller
	internalMatchResults, err := r.processEventMatches(ctx, tx, tenantId, candidateEvents, sqlcv1.V1EventTypeINTERNAL)

	if err != nil {
		return nil, fmt.Errorf("failed to process internal event matches: %w", err)
	}

	if err := r.payloadStore.Store(ctx, tx, createdTaskStorePayloadOpts(internalMatchResults.CreatedTasks)...); err != nil {
		return nil, fmt.Errorf("failed to store payloads for tasks created by internal event matches: %w", err)
	}

	if err := commit(ctx); err != nil {
		return nil, fmt.Errorf("failed to commit transaction: %w", err)
	}

	return &ReplayTasksResult{
		ReplayedTasks:        replayedTasks,
		UpsertedTasks:        upsertedTasks,
		InternalEventResults: internalMatchResults,
	}, nil
}

// A child replayed straight into a terminal state is never finalized, so it keeps its match.
func (r *TaskRepositoryImpl) deleteCompletionMatchesForRequeuedOperatorStepChildren(ctx context.Context, tx sqlcv1.DBTX, tenantId uuid.UUID, lockedTasks []*sqlcv1.ListTasksForReplayRow, upsertedTasks []*V1TaskWithPayload) error {
	initialStateByTaskId := enumerables.ToMap(
		upsertedTasks,
		func(task *V1TaskWithPayload) int64 { return task.ID },
		func(task *V1TaskWithPayload) sqlcv1.V1TaskInitialState { return task.InitialState },
	)

	params := sqlcv1.DeleteCompletionMatchesHeldOnChildTasksParams{Tenantid: tenantId}

	for _, task := range lockedTasks {
		if initialStateByTaskId[task.ID] != sqlcv1.V1TaskInitialStateQUEUED || !isOperatorStepChild(task.ParentTaskID, task.ParentTaskInsertedAt, task.ParentTaskExternalID, task.WorkflowRunID) {
			continue
		}

		params.Durabletaskids = append(params.Durabletaskids, task.ParentTaskID.Int64)
		params.Durabletaskinsertedats = append(params.Durabletaskinsertedats, task.ParentTaskInsertedAt)
		params.Childtaskexternalids = append(params.Childtaskexternalids, task.ExternalID)
	}

	if len(params.Childtaskexternalids) == 0 || !r.operatorStepChildrenSkipCompletionMatch(ctx, tx, tenantId) {
		return nil
	}

	return r.queries.DeleteCompletionMatchesHeldOnChildTasks(ctx, tx, params)
}

func (r *TaskRepositoryImpl) reconstructGroupConditions(
	ctx context.Context,
	tx sqlcv1.DBTX,
	tenantId uuid.UUID,
	subtreeExternalIds map[uuid.UUID]struct{},
	eventMatches []CreateMatchOpts,
) ([]CreateMatchOpts, []CandidateEventMatch, error) {
	// track down completed tasks and failed tasks which represent parents that aren't in the subtree
	// of the DAG. for these tasks, we need to write the match conditions which refer to these tasks
	// as satisfied match conditions.
	// in other words, if the group match condition is an INTERNAL event and refers to a parentExternalId
	// which is NOT in the subtree of what we're replaying, it represent a group condition where we'd like
	// to query the task_events table to ensure the event has already occurred. if it has, we can mark the
	// group condition as satisfied.
	externalIds := make([]uuid.UUID, 0)
	eventTypes := make([][]string, 0)

	for _, match := range eventMatches {
		if match.TriggerDAGId == nil {
			continue
		}

		for _, groupCondition := range match.Conditions {
			if groupCondition.EventType == sqlcv1.V1EventTypeINTERNAL && groupCondition.EventResourceHint != nil {
				externalId, err := uuid.Parse(*groupCondition.EventResourceHint)

				if err != nil {
					return nil, nil, fmt.Errorf("failed to parse external id from group condition: %w", err)
				}

				// if the parent task is not in the subtree, we need to query the task_events table
				// to ensure the event has already occurred
				if _, ok := subtreeExternalIds[externalId]; !ok {
					externalIdUuid, err := uuid.Parse(*groupCondition.EventResourceHint)

					if err != nil {
						return nil, nil, fmt.Errorf("failed to parse external id from group condition: %w", err)
					}

					externalIds = append(externalIds, externalIdUuid)
					eventTypes = append(eventTypes, []string{groupCondition.EventKey})
				}
			}
		}
	}

	// for candidate group matches, track down the task events which satisfy the group match conditions.
	// we do this by constructing arrays for dag ids, external ids and event types, and then querying
	// by the dag_id -> v1_task (on external_id) -> v1_task_event (on event type)
	//
	// NOTE: at this point, we have already deleted the tasks and events that are in the subtree, so we
	// don't have to worry about collisions with the tasks we're replaying.
	foundMatchKeys := make(map[string]*sqlcv1.ListMatchingTaskEventsRow)

	if len(externalIds) > 0 {
		matchedEvents, err := r.queries.ListMatchingTaskEvents(ctx, tx, sqlcv1.ListMatchingTaskEventsParams{
			Tenantid:        tenantId,
			Taskexternalids: externalIds,
			Eventtypes:      eventTypes,
		})

		if err != nil {
			return nil, nil, err
		}

		for _, eventMatch := range matchedEvents {
			key := fmt.Sprintf("%s:%s", eventMatch.TaskExternalID.String(), string(eventMatch.EventType))

			foundMatchKeys[key] = eventMatch
		}
	}

	resMatches := make([]CreateMatchOpts, 0)
	resCandidateEvents := make([]CandidateEventMatch, 0)

	// for each group condition, if we have a match, mark the group condition as satisfied and use
	// the data from the match to update the group condition.
	for _, match := range eventMatches {
		if match.TriggerDAGId == nil {
			resMatches = append(resMatches, match)
			continue
		}

		conditions := make([]GroupMatchCondition, 0)

		for _, groupCondition := range match.Conditions {
			cond := groupCondition

			if groupCondition.EventType == sqlcv1.V1EventTypeINTERNAL && groupCondition.EventResourceHint != nil {
				key := fmt.Sprintf("%s:%s", *groupCondition.EventResourceHint, groupCondition.EventKey)

				if match, ok := foundMatchKeys[key]; ok {
					cond.Data = match.Data

					taskExternalId := match.TaskExternalID.String()

					resCandidateEvents = append(resCandidateEvents, CandidateEventMatch{
						ID:             uuid.New(),
						EventTimestamp: match.CreatedAt.Time,
						Key:            string(match.EventType),
						ResourceHint:   &taskExternalId,
						Data:           match.Data,
					})
				}
			}

			conditions = append(conditions, cond)
		}

		match.Conditions = conditions

		resMatches = append(resMatches, match)
	}

	return resMatches, resCandidateEvents, nil
}

type createTaskExpressionEvalOpt struct {
	Key      string
	ValueStr *string
	ValueInt *int
	Kind     sqlcv1.StepExpressionKind
}

func (r *sharedRepository) createExpressionEvals(ctx context.Context, dbtx sqlcv1.DBTX, createdTasks []*V1TaskWithPayload, opts map[uuid.UUID][]createTaskExpressionEvalOpt) error {
	if len(opts) == 0 {
		return nil
	}

	// map tasks using their external id
	taskExternalIds := enumerables.KeyBy(createdTasks, func(task *V1TaskWithPayload) uuid.UUID { return task.ExternalID })

	taskIds := make([]int64, 0)
	taskInsertedAts := make([]pgtype.Timestamptz, 0)
	keys := make([]string, 0)
	valuesStr := make([]pgtype.Text, 0)
	valuesInt := make([]pgtype.Int4, 0)
	kinds := make([]string, 0)

	for externalId, optList := range opts {
		task, ok := taskExternalIds[externalId]

		if !ok {
			r.l.Warn().Ctx(ctx).Str("external_id", externalId.String()).Msg("could not find task for expression eval")
			continue
		}

		for _, opt := range optList {
			taskIds = append(taskIds, task.ID)
			taskInsertedAts = append(taskInsertedAts, task.InsertedAt)
			keys = append(keys, opt.Key)

			if opt.ValueStr != nil {
				valuesStr = append(valuesStr, pgtype.Text{
					String: *opt.ValueStr,
					Valid:  true,
				})
			} else {
				valuesStr = append(valuesStr, pgtype.Text{})
			}

			if opt.ValueInt != nil {
				valuesInt = append(valuesInt, pgtype.Int4{
					Int32: int32(*opt.ValueInt), // #nosec G115 -- expression-evaluated value stored for later matching, overflow affects semantics only, not exploitable
					Valid: true,
				})
			} else {
				valuesInt = append(valuesInt, pgtype.Int4{})
			}

			kinds = append(kinds, string(opt.Kind))
		}
	}

	return r.queries.CreateTaskExpressionEvals(
		ctx,
		dbtx,
		sqlcv1.CreateTaskExpressionEvalsParams{
			Taskids:         taskIds,
			Taskinsertedats: taskInsertedAts,
			Keys:            keys,
			Valuesstr:       valuesStr,
			Valuesint:       valuesInt,
			Kinds:           kinds,
		},
	)
}

func (r *TaskRepositoryImpl) ListTaskParentOutputs(ctx context.Context, tenantId uuid.UUID, tasks []*sqlcv1.V1Task) (map[int64][]*TaskOutputEvent, error) {
	db := r.pool.ForTenant(tenantId)

	taskIds := make([]int64, 0)
	taskInsertedAts := make([]pgtype.Timestamptz, 0)
	dagInsertedAts := make([]pgtype.Timestamptz, 0)

	for _, task := range tasks {
		if task.DagID.Valid {
			taskIds = append(taskIds, task.ID)
			taskInsertedAts = append(taskInsertedAts, task.InsertedAt)
			dagInsertedAts = append(dagInsertedAts, task.DagInsertedAt)
		}
	}

	resMap := make(map[int64][]*TaskOutputEvent)

	if len(taskIds) == 0 {
		return resMap, nil
	}

	res, err := r.queries.ListTaskParentOutputs(ctx, db, sqlcv1.ListTaskParentOutputsParams{
		Tenantid:          tenantId,
		Taskids:           taskIds,
		Taskinsertedats:   taskInsertedAts,
		Mintaskinsertedat: sqlchelpers.MinTimestamptz(taskInsertedAts),
		Mindaginsertedat:  sqlchelpers.MinTimestamptz(dagInsertedAts),
	})

	if err != nil {
		return nil, err
	}

	retrieveOpts := make([]PayloadRef[TaskCompletionEventShape], 0, len(res))
	retrieveOptsToWorkflowRunId := make(map[PayloadRef[TaskCompletionEventShape]]uuid.UUID, len(res))
	retrieveOptToPayload := make(map[PayloadRef[TaskCompletionEventShape]][]byte)

	for _, outputTask := range res {
		if outputTask.WorkflowRunID == uuid.Nil {
			continue
		}

		opt := PayloadRef[TaskCompletionEventShape]{
			Id:                 outputTask.TaskEventID,
			InsertedAt:         outputTask.TaskEventInsertedAt,
			TenantId:           tenantId,
			ExternalId:         outputTask.OutputEventExternalID,
			PayloadReferenceId: outputTask.OutputEventPayloadReferenceID,
		}

		retrieveOpts = append(retrieveOpts, opt)
		retrieveOptsToWorkflowRunId[opt] = outputTask.WorkflowRunID
		retrieveOptToPayload[opt] = outputTask.Output
	}

	payloads, err := r.payloadStore.TaskCompletionEvents().Retrieve(ctx, db, retrieveOpts...)

	if err != nil {
		return nil, fmt.Errorf("failed to retrieve task output payloads: %w", err)
	}

	workflowRunIdsToOutputs := make(map[string][]*TaskOutputEvent)

	for retrieveOpts, workflowRunId := range retrieveOptsToWorkflowRunId {
		wrId := workflowRunId.String()
		payload := RetrievePayloadOrFallback(payloads, retrieveOpts, retrieveOptToPayload[retrieveOpts])

		e, err := DecodeTaskCompletionEventPayload(payload)

		if err != nil {
			r.l.Warn().Ctx(ctx).Msgf("failed to parse task output: %v", err)
			continue
		}

		workflowRunIdsToOutputs[wrId] = append(workflowRunIdsToOutputs[wrId], e)
	}

	for _, task := range tasks {
		if task.WorkflowRunID != uuid.Nil {
			wrId := task.WorkflowRunID.String()

			if events, ok := workflowRunIdsToOutputs[wrId]; ok {
				resMap[task.ID] = events
			}
		}
	}

	return resMap, nil
}

func (r *TaskRepositoryImpl) GetDagParentOutputs(ctx context.Context, tenantId uuid.UUID, parentExternalIds []uuid.UUID) (map[uuid.UUID]*TaskOutputEvent, error) {
	return r.lookupParentOutputsByWorkflowRunIds(ctx, tenantId, parentExternalIds)
}

func (r *TaskRepositoryImpl) ListSignalCompletedEvents(ctx context.Context, tenantId uuid.UUID, tasks []TaskIdInsertedAtSignalKey) ([]*V1TaskEventWithPayload, error) {
	db := r.pool.ForTenant(tenantId)

	taskIds := make([]int64, 0)
	taskInsertedAts := make([]pgtype.Timestamptz, 0)
	eventKeys := make([]string, 0)

	for _, task := range tasks {
		taskIds = append(taskIds, task.Id)
		taskInsertedAts = append(taskInsertedAts, task.InsertedAt)
		eventKeys = append(eventKeys, task.SignalKey)
	}

	taskInsertedAtBounds := sqlchelpers.PartitionPruningTimeBounds(taskInsertedAts)

	signalEvents, err := r.queries.ListMatchingSignalEvents(ctx, db, sqlcv1.ListMatchingSignalEventsParams{
		Tenantid:          tenantId,
		Eventtype:         sqlcv1.V1TaskEventTypeSIGNALCOMPLETED,
		Taskids:           taskIds,
		Taskinsertedats:   taskInsertedAts,
		Mintaskinsertedat: taskInsertedAtBounds.Min,
		Maxtaskinsertedat: taskInsertedAtBounds.Max,
		Eventkeys:         eventKeys,
	})

	if err != nil {
		return nil, fmt.Errorf("failed to list matching signal events: %w", err)
	}

	retrieveOpts := make([]PayloadRef[SignalCompletedMatchDataShape], len(signalEvents))

	for i, event := range signalEvents {
		retrieveOpt := PayloadRef[SignalCompletedMatchDataShape]{
			Id:         event.ID,
			InsertedAt: event.InsertedAt,
			TenantId:   tenantId,
			ExternalId: event.ExternalID,
		}

		retrieveOpts[i] = retrieveOpt
	}

	payloads, err := r.payloadStore.SignalCompletedMatchData().Retrieve(ctx, db, retrieveOpts...)

	if err != nil {
		return nil, fmt.Errorf("failed to retrieve task event payloads: %w", err)
	}

	res := make([]*V1TaskEventWithPayload, len(signalEvents))

	for i, event := range signalEvents {
		retrieveOpt := PayloadRef[SignalCompletedMatchDataShape]{
			Id:         event.ID,
			InsertedAt: event.InsertedAt,
			TenantId:   tenantId,
			ExternalId: event.ExternalID,
		}

		res[i] = &V1TaskEventWithPayload{
			V1TaskEvent: event,
			Payload:     RetrievePayloadOrFallback(payloads, retrieveOpt, event.Data).Bytes(),
		}
	}

	return res, nil
}

func (r *TaskRepositoryImpl) AnalyzeTaskTables(ctx context.Context) error {
	const timeout = 1000 * 60 * 60 // 60 minute timeout
	tx, commit, rollback, err := sqlchelpers.PrepareTxWithStatementTimeout(ctx, r.pool.ForShared(), r.l, timeout)

	if err != nil {
		return fmt.Errorf("error beginning transaction: %v", err)
	}

	defer rollback()

	acquired, err := r.queries.TryAdvisoryLock(ctx, tx, sqlchelpers.AdvisoryLockKey("analyze-task-tables"))

	if err != nil {
		return fmt.Errorf("error acquiring advisory lock: %v", err)
	}

	if !acquired {
		r.l.Info().Ctx(ctx).Msg("advisory lock already held, skipping task table analysis")
		return nil
	}

	err = r.queries.AnalyzeV1Task(ctx, tx)

	if err != nil {
		return fmt.Errorf("error analyzing v1_task: %v", err)
	}

	err = r.queries.AnalyzeV1TaskEvent(ctx, tx)

	if err != nil {
		return fmt.Errorf("error analyzing v1_task_event: %v", err)
	}

	err = r.queries.AnalyzeV1Dag(ctx, tx)

	if err != nil {
		return fmt.Errorf("error analyzing v1_dag: %v", err)
	}

	err = r.queries.AnalyzeV1DAGToTask(ctx, tx)

	if err != nil {
		return fmt.Errorf("error analyzing v1_dag_to_task: %v", err)
	}

	err = r.queries.AnalyzeV1DagData(ctx, tx)

	if err != nil {
		return fmt.Errorf("error analyzing v1_dag_data: %v", err)
	}

	err = r.queries.AnalyzeV1TaskExpressionEval(ctx, tx)

	if err != nil {
		return fmt.Errorf("error analyzing v1_task_expression_eval: %v", err)
	}

	err = r.queries.AnalyzeV1LookupTable(ctx, tx)

	if err != nil {
		return fmt.Errorf("error analyzing v1_lookup_table: %v", err)
	}

	err = r.queries.AnalyzeV1Payload(ctx, tx)

	if err != nil {
		return fmt.Errorf("error analyzing v1_payload: %v", err)
	}

	err = r.queries.AnalyzeV1DurableEventLogEntry(ctx, tx)

	if err != nil {
		return fmt.Errorf("error analyzing v1_durable_event_log_entry: %v", err)
	}

	err = r.queries.AnalyzeV1DurableEventLogBranchPoint(ctx, tx)

	if err != nil {
		return fmt.Errorf("error analyzing v1_durable_event_log_branch_point: %v", err)
	}

	err = r.queries.AnalyzeV1DurableEventLogFile(ctx, tx)

	if err != nil {
		return fmt.Errorf("error analyzing v1_durable_event_log_file: %v", err)
	}

	err = r.queries.AnalyzeV1LogLine(ctx, tx)

	if err != nil {
		return fmt.Errorf("error analyzing v1_log_line: %v", err)
	}

	err = r.queries.AnalyzeV1Event(ctx, tx)

	if err != nil {
		return fmt.Errorf("error analyzing v1_event: %v", err)
	}

	if err := commit(ctx); err != nil {
		return fmt.Errorf("error committing transaction: %v", err)
	}

	return nil
}

// cleanupMaxConcurrentTxs bounds how many cleanup transactions run at once when the shared
// connection bucket is gated.
const cleanupMaxConcurrentTxs = 2

func (r *TaskRepositoryImpl) Cleanup(ctx context.Context) (bool, error) {
	const timeout = 1000 * 60 // 1 minute timeout
	const batchSize = 1000

	var (
		mu             sync.Mutex
		shouldContinue bool
	)
	// A failing cleanup subtask must not cancel queue reactivation.
	var eg errgroup.Group

	// Each cleanup transaction takes a shared-bucket slot. When the shared bucket is
	// gated, a fixed small number of them run at once so a cleanup cycle never
	// monopolizes the bucket, and never more than the bucket allows, which would make
	// cleanup wait out MaxWait and fail its own cycle.
	var cleanupSlots *semaphore.Weighted
	if lim := r.pool.SharedConnectionLimit(); lim > 0 {
		cleanupSlots = semaphore.NewWeighted(min(lim, cleanupMaxConcurrentTxs))
	}

	// Helper to run a cleanup operation with its own transaction and advisory lock
	runCleanup := func(lockName string, cleanupFn func(ctx context.Context, tx sqlcv1.DBTX) error) func() error {
		return func() error {
			if cleanupSlots != nil {
				if err := cleanupSlots.Acquire(ctx, 1); err != nil {
					return err
				}
				defer cleanupSlots.Release(1)
			}

			tx, commit, rollback, err := sqlchelpers.PrepareTxWithStatementTimeout(ctx, r.pool.ForShared(), r.l, timeout)
			if err != nil {
				return fmt.Errorf("error beginning transaction for %s: %v", lockName, err)
			}
			defer rollback()

			acquired, err := r.queries.TryAdvisoryLock(ctx, tx, sqlchelpers.AdvisoryLockKey(lockName))
			if err != nil {
				return fmt.Errorf("error acquiring advisory lock for %s: %v", lockName, err)
			}
			if !acquired {
				return nil
			}

			if err := cleanupFn(ctx, tx); err != nil {
				return fmt.Errorf("error cleaning up %s: %w", lockName, err)
			}

			if err := commit(ctx); err != nil {
				return fmt.Errorf("error committing transaction for %s: %v", lockName, err)
			}

			return nil
		}
	}

	// CleanupV1QueueItem
	eg.Go(runCleanup("cleanup-v1-queue-item", func(ctx context.Context, tx sqlcv1.DBTX) error {
		result, err := r.queries.CleanupV1QueueItem(ctx, tx, batchSize)
		if err != nil {
			return fmt.Errorf("error cleaning up v1_queue_item: %v", err)
		}
		if result.RowsAffected() == batchSize {
			mu.Lock()
			shouldContinue = true
			mu.Unlock()
		}
		return nil
	}))

	// CleanupV1RetryQueueItem
	eg.Go(runCleanup("cleanup-v1-retry-queue-item", func(ctx context.Context, tx sqlcv1.DBTX) error {
		result, err := r.queries.CleanupV1RetryQueueItem(ctx, tx, batchSize)
		if err != nil {
			return fmt.Errorf("error cleaning up v1_retry_queue_item: %v", err)
		}
		if result.RowsAffected() == batchSize {
			mu.Lock()
			shouldContinue = true
			mu.Unlock()
		}
		return nil
	}))

	// CleanupV1RateLimitedQueueItem
	eg.Go(runCleanup("cleanup-v1-rate-limited-queue-item", func(ctx context.Context, tx sqlcv1.DBTX) error {
		result, err := r.queries.CleanupV1RateLimitedQueueItem(ctx, tx, batchSize)
		if err != nil {
			return fmt.Errorf("error cleaning up v1_rate_limited_queue_items: %v", err)
		}
		if result.RowsAffected() == batchSize {
			mu.Lock()
			shouldContinue = true
			mu.Unlock()
		}
		return nil
	}))

	// CleanupMatchWithMatchConditions
	eg.Go(runCleanup("cleanup-v1-match", func(ctx context.Context, tx sqlcv1.DBTX) error {
		today := time.Now().UTC()
		removeBefore := today.Add(-1 * r.taskRetentionPeriod)

		err := r.queries.CleanupMatchWithMatchConditions(ctx, tx, pgtype.Date{
			Time:  removeBefore,
			Valid: true,
		})
		if err != nil {
			return fmt.Errorf("error cleaning up v1_match and v1_match_condition: %v", err)
		}
		return nil
	}))

	// CleanupV1TaskRuntime
	eg.Go(runCleanup("cleanup-v1-task-runtime", func(ctx context.Context, tx sqlcv1.DBTX) error {
		result, err := r.queries.CleanupV1TaskRuntime(ctx, tx, batchSize)
		if err != nil {
			return fmt.Errorf("error cleaning up v1_task_runtime: %v", err)
		}
		if result.RowsAffected() == batchSize {
			mu.Lock()
			shouldContinue = true
			mu.Unlock()
		}
		return nil
	}))

	// CleanupV1ConcurrencySlot
	eg.Go(runCleanup("cleanup-v1-concurrency-slot", func(ctx context.Context, tx sqlcv1.DBTX) error {
		result, err := r.queries.CleanupV1ConcurrencySlot(ctx, tx, batchSize)
		if err != nil {
			return fmt.Errorf("error cleaning up v1_concurrency_slot: %v", err)
		}
		if result.RowsAffected() == batchSize {
			mu.Lock()
			shouldContinue = true
			mu.Unlock()
		}
		return nil
	}))

	// ReactivateInactiveQueuesWithItems
	eg.Go(runCleanup("cleanup-reactivate-queues", func(ctx context.Context, tx sqlcv1.DBTX) error {
		result, err := r.queries.ReactivateInactiveQueuesWithItems(ctx, tx)
		if err != nil {
			return fmt.Errorf("error reactivating inactive queues: %v", err)
		}
		if result.RowsAffected() > 0 {
			r.l.Info().Ctx(ctx).Msgf("reactivated %d inactive queues with pending items", result.RowsAffected())
		}
		return nil
	}))

	if err := eg.Wait(); err != nil {
		return false, err
	}

	return shouldContinue, nil
}

// TaskStat represents the statistics for a single task step
type TaskStat struct {
	Queued  *TaskStatusStat `json:"queued,omitempty"`
	Running *TaskStatusStat `json:"running,omitempty"`
}

// TaskStatusStat represents statistics for a specific task status (queued or running)
type TaskStatusStat struct {
	Total                  int64             `json:"total"`
	Oldest                 *time.Time        `json:"oldest,omitempty"`
	OldestExcludingRetries *time.Time        `json:"oldest_excluding_retries,omitempty"`
	Queues                 map[string]int64  `json:"queues,omitempty"`
	Concurrency            []ConcurrencyStat `json:"concurrency,omitempty"`
}

// ConcurrencyStat represents concurrency information for a task
type ConcurrencyStat struct {
	Expression string           `json:"expression"`
	Type       string           `json:"type"`
	Keys       map[string]int64 `json:"keys"`
}

const (
	taskStatsRowKindQueued             = "queued"
	taskStatsRowKindRunningTotal       = "running_total"
	taskStatsRowKindRunningConcurrency = "running_concurrency"
)

func (r *TaskRepositoryImpl) GetTaskStats(ctx context.Context, tenantId uuid.UUID) (map[string]TaskStat, error) {
	db := r.pool.ForTenant(tenantId)

	rows, err := r.queries.GetTenantTaskStats(ctx, db, tenantId)

	if err != nil {
		return nil, err
	}

	result := make(map[string]TaskStat)

	for _, row := range rows {
		if !row.StepReadableID.Valid {
			continue
		}

		stepReadableId := row.StepReadableID.String
		rowKind := row.RowKind
		queue := row.Queue
		count := row.Count
		oldest := row.Oldest
		oldestExcludingRetries := row.OldestExcludingRetries

		taskStat, ok := result[stepReadableId]
		if !ok {
			result[stepReadableId] = TaskStat{}
			taskStat = result[stepReadableId]
		}

		switch rowKind {
		case taskStatsRowKindQueued:
			if taskStat.Queued == nil {
				taskStat.Queued = &TaskStatusStat{
					Queues: make(map[string]int64),
				}
				result[stepReadableId] = taskStat
			}
			statusStat := result[stepReadableId].Queued

			statusStat.Total += count

			if oldest.Valid && (statusStat.Oldest == nil || oldest.Time.Before(*statusStat.Oldest)) {
				statusStat.Oldest = &oldest.Time
			}

			if oldestExcludingRetries.Valid && (statusStat.OldestExcludingRetries == nil || oldestExcludingRetries.Time.Before(*statusStat.OldestExcludingRetries)) {
				statusStat.OldestExcludingRetries = &oldestExcludingRetries.Time
			}

			if queue != "" {
				if statusStat.Queues == nil {
					statusStat.Queues = make(map[string]int64)
				}
				statusStat.Queues[queue] += count
			}

			if isTaskStatsConcurrencyDetail(row.Expression, row.Strategy, row.Key) {
				addTaskStatsConcurrencyEntry(statusStat, row.Expression.String, row.Strategy.String, row.Key.String, count)
			}
		case taskStatsRowKindRunningTotal:
			statusStat := getOrCreateRunningTaskStatus(result, stepReadableId)

			statusStat.Total += count

			if oldest.Valid && (statusStat.Oldest == nil || oldest.Time.Before(*statusStat.Oldest)) {
				statusStat.Oldest = &oldest.Time
			}

			if oldestExcludingRetries.Valid && (statusStat.OldestExcludingRetries == nil || oldestExcludingRetries.Time.Before(*statusStat.OldestExcludingRetries)) {
				statusStat.OldestExcludingRetries = &oldestExcludingRetries.Time
			}
		case taskStatsRowKindRunningConcurrency:
			statusStat := getOrCreateRunningTaskStatus(result, stepReadableId)

			if isTaskStatsConcurrencyDetail(row.Expression, row.Strategy, row.Key) {
				addTaskStatsConcurrencyEntry(statusStat, row.Expression.String, row.Strategy.String, row.Key.String, count)
			}
		default:
			return nil, fmt.Errorf("unknown task stats row kind: %q", rowKind)
		}
	}

	return result, nil
}

func getOrCreateRunningTaskStatus(result map[string]TaskStat, stepReadableId string) *TaskStatusStat {
	taskStat := result[stepReadableId]
	if taskStat.Running == nil {
		taskStat.Running = &TaskStatusStat{}
		result[stepReadableId] = taskStat
	}

	return taskStat.Running
}

func isTaskStatsConcurrencyDetail(expression, strategy, key pgtype.Text) bool {
	return expression.Valid &&
		expression.String != "" &&
		strategy.Valid &&
		strategy.String != string(enums.V1ConcurrencyStrategyNONE) &&
		key.Valid &&
		key.String != ""
}

func addTaskStatsConcurrencyEntry(statusStat *TaskStatusStat, expression, strategy, key string, count int64) {
	var concurrencyEntry *ConcurrencyStat
	for i := range statusStat.Concurrency {
		if statusStat.Concurrency[i].Expression == expression && statusStat.Concurrency[i].Type == strategy {
			concurrencyEntry = &statusStat.Concurrency[i]
			break
		}
	}

	if concurrencyEntry == nil {
		newEntry := ConcurrencyStat{
			Expression: expression,
			Type:       strategy,
			Keys:       make(map[string]int64),
		}
		statusStat.Concurrency = append(statusStat.Concurrency, newEntry)
		concurrencyEntry = &statusStat.Concurrency[len(statusStat.Concurrency)-1]
	}

	if concurrencyEntry.Keys == nil {
		concurrencyEntry.Keys = make(map[string]int64)
	}
	concurrencyEntry.Keys[key] += count
}

func (r *TaskRepositoryImpl) CountActiveTaskBatchRuns(ctx context.Context, tenantId, stepId, batchKey string) (int, error) {
	ctx, span := telemetry.NewSpan(ctx, "TaskRepositoryImpl.CountActiveTaskBatchRuns")
	defer span.End()

	tenantUUID := uuid.MustParse(tenantId)

	count, err := r.queries.CountActiveTaskBatchRuns(ctx, r.pool.ForTenant(tenantUUID), sqlcv1.CountActiveTaskBatchRunsParams{
		Tenantid: tenantUUID,
		Stepid:   uuid.MustParse(stepId),
		Batchkey: batchKey,
	})

	return int(count), err
}

func (r *TaskRepositoryImpl) DeleteTaskBatchRun(ctx context.Context, tenantId, batchId string) error {
	ctx, span := telemetry.NewSpan(ctx, "TaskRepositoryImpl.CompleteTaskBatchRun")
	defer span.End()

	tenantUUID := uuid.MustParse(tenantId)

	err := r.queries.DeleteTaskBatchRun(ctx, r.pool.ForTenant(tenantUUID), sqlcv1.DeleteTaskBatchRunParams{
		Tenantid: tenantUUID,
		Batchid:  uuid.MustParse(batchId),
	})

	if err != nil {
		return err
	}

	r.l.Info().
		Str("tenant_id", tenantId).
		Str("batch_id", batchId).
		Msg("deleted task batch run")

	return nil
}

func (r *TaskRepositoryImpl) FindOldestRunningTaskInsertedAt(ctx context.Context) (*time.Time, error) {
	t, err := r.queries.FindOldestRunningTask(ctx, r.pool.ForShared())

	if err != nil {
		return nil, err
	}

	if t == nil {
		return nil, nil
	}

	return &t.TaskInsertedAt.Time, nil
}

func (r *TaskRepositoryImpl) FindOldestTaskInsertedAt(ctx context.Context) (*time.Time, error) {
	t, err := r.queries.FindOldestTask(ctx, r.pool.ForShared())

	if err != nil {
		return nil, err
	}

	if t == nil {
		return nil, nil
	}

	return &t.InsertedAt.Time, nil
}

type TaskRunDetails struct {
	Error         *string
	Status        statusutils.V1RunStatus
	ExternalId    uuid.UUID
	OutputPayload []byte
}

type StepReadableId string

type WorkflowRunDetails struct {
	ReadableIdToDetails map[StepReadableId]TaskRunDetails
	InputPayload        []byte
	AdditionalMetadata  []byte

	OrchestratorStatus *statusutils.V1RunStatus // used for dag orchestrator to override the dag status
}

func (r *TaskRepositoryImpl) GetWorkflowRunResultDetails(ctx context.Context, tenantId uuid.UUID, externalId uuid.UUID) (*WorkflowRunDetails, error) {
	db := r.pool.ForTenant(tenantId)

	flat, err := r.FlattenExternalIds(ctx, tenantId, []uuid.UUID{externalId})

	if err != nil {
		return nil, fmt.Errorf("failed to flatten external ids: %w", err)
	}

	if len(flat) == 0 {
		return nil, nil
	}

	rootExternalIds := []uuid.UUID{externalId}
	isOperatorDAG := len(flat) == 1 && flat[0].IsDagOrchestrator
	var orchestratorDagShape DagShape

	var childExternalIds []uuid.UUID

	if isOperatorDAG {
		orchestrator := flat[0]
		childExternalIds, err = r.ListDurableOrchestratorChildExternalIds(ctx, tenantId, orchestrator.ExternalID)

		if err != nil {
			return nil, fmt.Errorf("failed to list child task external ids: %w", err)
		}

		flattenedChildren, err := r.FlattenExternalIds(ctx, tenantId, childExternalIds)

		if err != nil {
			return nil, fmt.Errorf("failed to flatten child task external ids: %w", err)
		}

		flat = append(flat, flattenedChildren...)

		for _, child := range flattenedChildren {
			rootExternalIds = append(rootExternalIds, child.ExternalID)
		}

		version, err := r.queries.GetWorkflowVersionById(ctx, db, sqlcv1.GetWorkflowVersionByIdParams{
			ID:       orchestrator.WorkflowVersionID,
			Tenantid: tenantId,
		})

		if err != nil {
			return nil, fmt.Errorf("failed to get workflow version: %w", err)
		}

		err = json.Unmarshal(version.WorkflowVersion.DagShape, &orchestratorDagShape)

		if err != nil {
			return nil, fmt.Errorf("failed to unmarshal dag shape: %w", err)
		}
	}

	finalizedWorkflowRuns, err := r.ListFinalizedWorkflowRuns(ctx, tenantId, rootExternalIds)

	if err != nil {
		return nil, fmt.Errorf("failed to list finalized workflow runs: %w", err)
	}

	firstTask := flat[0]
	isDag := firstTask.DagID.Valid
	additionalMetadataRefs := TaskAdditionalMetadataPayloadRefs(tenantId, []*sqlcv1.FlattenExternalIdsRow{firstTask})

	dagInputRef := PayloadRef[DAGInputShape]{
		Id:                 firstTask.DagID.Int64,
		InsertedAt:         firstTask.DagInsertedAt,
		TenantId:           tenantId,
		ExternalId:         firstTask.WorkflowRunExternalID,
		PayloadReferenceId: firstTask.DagPayloadReferenceID,
	}

	taskInputRef := PayloadRef[TaskInputShape]{
		Id:                 firstTask.ID,
		InsertedAt:         firstTask.InsertedAt,
		TenantId:           tenantId,
		ExternalId:         firstTask.ExternalID,
		PayloadReferenceId: firstTask.PayloadReferenceID,
	}

	inputRetrieveOpts := taskInputRef.retrieveOpts()

	if isDag {
		inputRetrieveOpts = dagInputRef.retrieveOpts()
	}

	retrieveOpts := append(
		enumerables.Map(additionalMetadataRefs, func(ref PayloadRef[TaskAdditionalMetadataShape]) RetrievePayloadOpts { return ref.retrieveOpts() }),
		inputRetrieveOpts,
	)

	payloads, err := r.payloadStore.Retrieve(ctx, db, retrieveOpts...)

	if err != nil {
		return nil, fmt.Errorf("failed to retrieve payloads: %w", err)
	}

	additionalMeta := TaskAdditionalMetadataFromPayloadOrColumn(typedPayloadsFromBytes(additionalMetadataRefs, payloads), tenantId, firstTask)
	input := payloads[inputRetrieveOpts]

	if !isDag {
		input, err = userInputFromTaskInputPayload(taskInputPayloadVersion(firstTask.TaskInputPayloadVersion), input)

		if err != nil {
			return nil, fmt.Errorf("failed to read task input: %w", err)
		}
	}

	taskRunDetails := make(map[StepReadableId]TaskRunDetails)
	taskIds := make([]int64, 0)
	taskInsertedAts := make([]pgtype.Timestamptz, 0)
	taskRetryCounts := make([]int32, 0)

	for _, task := range flat {
		taskIds = append(taskIds, task.ID)
		taskInsertedAts = append(taskInsertedAts, task.InsertedAt)
		taskRetryCounts = append(taskRetryCounts, task.RetryCount)
	}

	taskInsertedAtBounds := sqlchelpers.PartitionPruningTimeBounds(taskInsertedAts)

	taskStats, err := r.queries.ListTaskRunningStatuses(ctx, db, sqlcv1.ListTaskRunningStatusesParams{
		Tenantid:          tenantId,
		Taskids:           taskIds,
		Taskinsertedats:   taskInsertedAts,
		Mintaskinsertedat: taskInsertedAtBounds.Min,
		Maxtaskinsertedat: taskInsertedAtBounds.Max,
		Taskretrycounts:   taskRetryCounts,
	})

	if err != nil {
		return nil, fmt.Errorf("failed to list task running statuses: %w", err)
	}

	externalIdToIsRunning := make(map[uuid.UUID]bool)
	externalIdToIsEvicted := make(map[uuid.UUID]bool)

	for _, stat := range taskStats {
		externalIdToIsRunning[stat.ExternalID] = stat.IsRunning
		externalIdToIsEvicted[stat.ExternalID] = stat.IsEvicted
	}

	var orchestratorStatus *statusutils.V1RunStatus

	for _, task := range flat {
		isRunning := externalIdToIsRunning[task.ExternalID]
		isEvicted := externalIdToIsEvicted[task.ExternalID]
		status := statusutils.V1RunStatusQueued

		if isEvicted {
			status = statusutils.V1RunStatusEvicted
		} else if isRunning {
			status = statusutils.V1RunStatusRunning
		}

		if isOperatorDAG && task.ExternalID == externalId {
			s := status
			orchestratorStatus = &s
			continue
		}

		// default everything to QUEUED
		// we'll overwrite later with more information if available
		taskRunDetails[StepReadableId(task.StepReadableID)] = TaskRunDetails{
			OutputPayload: nil,
			Status:        status,
			Error:         nil,
			ExternalId:    task.ExternalID,
		}
	}

	if len(flat) > 0 && len(finalizedWorkflowRuns) == 0 {
		return &WorkflowRunDetails{
			InputPayload:        input,
			ReadableIdToDetails: taskRunDetails,
			AdditionalMetadata:  additionalMeta,
			OrchestratorStatus:  orchestratorStatus,
		}, nil
	}

	outputs := make(map[string][]byte)
	errors := make(map[string]string)

	for _, finalizedRun := range finalizedWorkflowRuns {
		for _, event := range finalizedRun.OutputEvents {
			status, err := statusutils.V1RunStatusFromEventType(event.EventType)

			if err != nil {
				r.l.Error().Ctx(ctx).Msgf("failed to parse event type %s: %v", event.EventType, err)
				statusPtr := statusutils.V1RunStatusQueued
				status = &statusPtr
			}

			if isOperatorDAG && event.IsDagOrchestrator {
				orchestratorStatus = status
				continue
			}

			outputs[event.StepReadableID] = event.Output
			errors[event.StepReadableID] = event.ErrorMessage

			taskRunDetails[StepReadableId(event.StepReadableID)] = TaskRunDetails{
				OutputPayload: event.Output,
				Status:        *status,
				Error:         &event.ErrorMessage,
				ExternalId:    event.TaskExternalId,
			}
		}
	}

	return &WorkflowRunDetails{
		InputPayload:        input,
		ReadableIdToDetails: taskRunDetails,
		AdditionalMetadata:  additionalMeta,
		OrchestratorStatus:  orchestratorStatus,
	}, nil
}

func (r *TaskRepositoryImpl) FilterValidTasks(ctx context.Context, tenantId uuid.UUID, opts []TaskIdInsertedAtRetryCount) (map[int64]struct{}, error) {
	db := r.pool.ForTenant(tenantId)

	taskIds := make([]int64, len(opts))
	taskInsertedAts := make([]pgtype.Timestamptz, len(opts))
	taskRetryCounts := make([]int32, len(opts))

	for i, opt := range opts {
		taskIds[i] = opt.Id
		taskInsertedAts[i] = opt.InsertedAt
		taskRetryCounts[i] = opt.RetryCount
	}

	taskInsertedAtBounds := sqlchelpers.PartitionPruningTimeBounds(taskInsertedAts)

	taskIds, err := r.queries.FilterValidTasks(ctx, db, sqlcv1.FilterValidTasksParams{
		Tenantid:          tenantId,
		Taskids:           taskIds,
		Taskinsertedats:   taskInsertedAts,
		Mintaskinsertedat: taskInsertedAtBounds.Min,
		Maxtaskinsertedat: taskInsertedAtBounds.Max,
		Taskretrycounts:   taskRetryCounts,
	})
	if err != nil {
		return nil, err
	}

	return enumerables.ToSet(taskIds, func(taskId int64) int64 { return taskId }), nil
}

const deleteIdleStreamTopicsBatchSize = 1000

// small, since each deleted row can carry a ~4MB out-of-line payload
const deleteExpiredStreamMessagesBatchSize = 100

// so missed partition runs never leave inserts without a partition
const streamMessagePartitionsAhead = 24 * time.Hour

// detachAndDropPartition detaches concurrently so writers to the parent aren't blocked.
func (r *TaskRepositoryImpl) detachAndDropPartition(ctx context.Context, parentTable, partitionName string) error {
	r.l.Debug().Ctx(ctx).Msgf("detaching partition %s", partitionName)

	conn, release, err := sqlchelpers.AcquireConnectionWithStatementTimeout(ctx, r.ddlPool, r.l, 30*60*1000) // nolint:govet

	if err != nil {
		return err
	}

	// releaseConn resets lock_timeout to 0 before returning the connection to the pool so
	// the setting doesn't bleed into subsequent users of the same ddlPool connection.
	releaseConn := func() {
		resetCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, resetErr := conn.Exec(resetCtx, "SET lock_timeout = 0"); resetErr != nil {
			r.l.Error().Err(resetErr).Msg("failed to reset lock_timeout on DDL connection")
		}
		release()
	}

	if _, err = conn.Exec(ctx, "SET lock_timeout = '1min'"); err != nil {
		releaseConn()
		return fmt.Errorf("failed to set lock_timeout for detach: %w", err)
	}

	// important: DETACH PARTITION CONCURRENTLY cannot run inside a transaction
	_, err = conn.Exec(
		ctx,
		fmt.Sprintf("ALTER TABLE %s DETACH PARTITION %s CONCURRENTLY", parentTable, partitionName),
	)

	if err != nil && !isPendingDetach(err) {
		releaseConn()
		if isLockNotAvailable(err) {
			return ErrPartitionLockConflict
		}
		return err
	} else if isPendingDetach(err) {
		if _, resetErr := conn.Exec(ctx, "SET lock_timeout = 0"); resetErr != nil {
			r.l.Error().Err(resetErr).Msg("failed to reset lock_timeout on DDL connection")
		}

		_, err = conn.Exec(
			ctx,
			fmt.Sprintf("ALTER TABLE %s DETACH PARTITION %s FINALIZE", parentTable, partitionName),
		)

		if err != nil {
			releaseConn()
			return fmt.Errorf("failed to finalize pending detach for partition %s: %w", partitionName, err)
		}
	}

	_, err = conn.Exec(
		ctx,
		fmt.Sprintf("DROP TABLE %s", partitionName),
	)

	if err != nil {
		releaseConn()
		if isLockNotAvailable(err) {
			return ErrPartitionLockConflict
		}
		return err
	}

	releaseConn()

	return nil
}

// updateStreamMessagePartitions drops shared partitions once the longest
// retention passes them, and deletes expired messages of shorter-retention tenants.
func (r *TaskRepositoryImpl) updateStreamMessagePartitions(ctx context.Context) error {
	now := time.Now().UTC()

	err := runPartitionDDLWithLockTimeout(ctx, r.ddlPool, r.l, func(tx pgx.Tx) error {
		if err := r.queries.CreateStreamMessagePartitions(ctx, tx, sqlcv1.CreateStreamMessagePartitionsParams{
			Fromtime: pgtype.Timestamptz{Time: now, Valid: true},
			Totime:   pgtype.Timestamptz{Time: now.Add(streamMessagePartitionsAhead), Valid: true},
		}); err != nil {
			return err
		}

		return r.queries.CreateStreamPayloadPartitions(ctx, tx, sqlcv1.CreateStreamPayloadPartitionsParams{
			Fromtime: pgtype.Timestamptz{Time: now, Valid: true},
			Totime:   pgtype.Timestamptz{Time: now.Add(streamMessagePartitionsAhead), Valid: true},
		})
	})

	if err != nil {
		return err
	}

	defaultHours := r.m.DefaultStreamRetentionHours()

	maxHours, err := r.queries.GetMaxStreamRetentionHours(ctx, r.ddlPool, defaultHours)

	if err != nil {
		return err
	}

	maxHours = clampStreamRetentionHours(maxHours, maxStreamRetentionHours)

	expired, err := r.queries.ListStreamMessagePartitionsBefore(ctx, r.ddlPool, pgtype.Timestamptz{
		Time:  now.Add(-time.Duration(maxHours) * time.Hour),
		Valid: true,
	})

	if err != nil {
		return err
	}

	for _, p := range expired {
		if err := r.detachAndDropPartition(ctx, p.ParentTable, p.PartitionName); err != nil {
			return err
		}
	}

	// payloads are uploaded before the messages that reference them, so they're kept longer
	expiredPayloads, err := r.queries.ListStreamPayloadPartitionsBefore(ctx, r.ddlPool, pgtype.Timestamptz{
		Time:  now.Add(-time.Duration(maxHours)*time.Hour - StreamPayloadRetentionGrace),
		Valid: true,
	})

	if err != nil {
		return err
	}

	for _, p := range expiredPayloads {
		if err := r.detachAndDropPartition(ctx, p.ParentTable, p.PartitionName); err != nil {
			return err
		}
	}

	candidates, err := r.queries.ListStreamRetentionDeleteCandidates(ctx, r.ddlPool, sqlcv1.ListStreamRetentionDeleteCandidatesParams{
		Maxretentionhours:     maxHours,
		Defaultretentionhours: defaultHours,
	})

	if err != nil {
		return err
	}

	for _, c := range candidates {
		if err := r.deleteExpiredStreamMessages(ctx, c.TenantID, now.Add(-time.Duration(c.RetentionHours)*time.Hour)); err != nil {
			return fmt.Errorf("could not delete expired stream messages for tenant %s: %w", c.TenantID, err)
		}
	}

	return nil
}

func (r *TaskRepositoryImpl) deleteExpiredStreamMessages(ctx context.Context, tenantId uuid.UUID, before time.Time) error {
	for {
		deleted, err := r.queries.DeleteExpiredStreamMessages(ctx, r.ddlPool, sqlcv1.DeleteExpiredStreamMessagesParams{
			Tenantid:  tenantId,
			Before:    pgtype.Timestamptz{Time: before, Valid: true},
			Batchsize: deleteExpiredStreamMessagesBatchSize,
		})

		if err != nil {
			return err
		}

		if deleted < deleteExpiredStreamMessagesBatchSize {
			return nil
		}
	}
}

func (r *TaskRepositoryImpl) deleteIdleStreamTopics(ctx context.Context) error {
	for {
		deleted, err := r.queries.DeleteIdleStreamTopics(ctx, r.ddlPool, sqlcv1.DeleteIdleStreamTopicsParams{
			Defaultretentionhours: r.m.DefaultStreamRetentionHours(),
			Maxretentionhours:     maxStreamRetentionHours,
			Batchsize:             deleteIdleStreamTopicsBatchSize,
		})

		if err != nil {
			return err
		}

		if deleted < deleteIdleStreamTopicsBatchSize {
			return nil
		}
	}
}
