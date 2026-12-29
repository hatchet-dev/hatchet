package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"maps"
	"math/rand"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/attribute"
	tracev1 "go.opentelemetry.io/proto/otlp/trace/v1"
	"golang.org/x/sync/errgroup"

	"github.com/hatchet-dev/hatchet/internal/enumerables"
	"github.com/hatchet-dev/hatchet/pkg/config/limits"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository/fairpool"
	"github.com/hatchet-dev/hatchet/pkg/repository/olapagg"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
	"github.com/hatchet-dev/hatchet/pkg/validator"
)

// TODO: make this dynamic for the instance
const NUM_PARTITIONS = 4

type AdditionalMetadataOperator string

const (
	AdditionalMetadataOperatorOr  AdditionalMetadataOperator = "OR"
	AdditionalMetadataOperatorAnd AdditionalMetadataOperator = "AND"
)

// MaxTasksWithPayloads caps how many runs, and separately how many DAG child tasks, a list read
// loads payloads for. Payloads for a whole page are held in memory and serialized at once. The
// check runs on the rows a query returned rather than on the requested limit, so a large limit
// over a sparse window still works.
const MaxTasksWithPayloads = 1000

var ErrTooManyTasksWithPayloads = fmt.Errorf(
	"cannot include payloads for a page with more than %d runs, or whose DAG runs have more than %d tasks in total; lower the limit or set include_payloads=false",
	MaxTasksWithPayloads, MaxTasksWithPayloads,
)

func checkTasksWithPayloads(includePayloads bool, numTasks int) error {
	if includePayloads && numTasks > MaxTasksWithPayloads {
		return ErrTooManyTasksWithPayloads
	}

	return nil
}

type ListTaskRunOpts struct {
	CreatedAfter time.Time

	Statuses []enums.V1ReadableStatusOlap

	WorkflowIds []uuid.UUID

	WorkerId *uuid.UUID

	StartedAfter time.Time

	FinishedBefore *time.Time

	AdditionalMetadata map[string]interface{}

	AdditionalMetadataOperator AdditionalMetadataOperator

	TriggeringEventExternalId *uuid.UUID

	Limit int64

	Offset int64

	IncludePayloads bool

	IncludeTotalCount bool

	IdempotencyKeys *[]string
}

type ListWorkflowRunOpts struct {
	CreatedAfter time.Time

	Statuses []enums.V1ReadableStatusOlap

	WorkflowIds []uuid.UUID

	StartedAfter time.Time

	FinishedBefore *time.Time

	AdditionalMetadata map[string]interface{}

	AdditionalMetadataOperator AdditionalMetadataOperator

	Limit int64

	Offset int64

	ParentTaskExternalId *uuid.UUID

	TriggeringEventExternalId *uuid.UUID

	IncludePayloads bool

	IncludeTotalCount bool

	IdempotencyKeys *[]string

	ListedAfterRun *IdInsertedAt
}

type ReadTaskRunMetricsOpts struct {
	CreatedAfter time.Time

	CreatedBefore *time.Time

	WorkflowIds []uuid.UUID
}

type WorkflowRunData struct {
	AdditionalMetadata   []byte                     `json:"additional_metadata"`
	CreatedAt            pgtype.Timestamptz         `json:"created_at"`
	DisplayName          string                     `json:"display_name"`
	ErrorMessage         string                     `json:"error_message"`
	ExternalID           uuid.UUID                  `json:"external_id"`
	FinishedAt           pgtype.Timestamptz         `json:"finished_at"`
	ID                   int64                      `json:"id"`
	Input                []byte                     `json:"input"`
	InsertedAt           pgtype.Timestamptz         `json:"inserted_at"`
	Kind                 enums.V1RunKind            `json:"kind"`
	Output               []byte                     `json:"output,omitempty"`
	ParentTaskExternalId *uuid.UUID                 `json:"parent_task_external_id,omitempty"`
	ReadableStatus       enums.V1ReadableStatusOlap `json:"readable_status"`
	StepId               *uuid.UUID                 `json:"step_id,omitempty"`
	StartedAt            pgtype.Timestamptz         `json:"started_at"`
	TaskExternalId       *uuid.UUID                 `json:"task_external_id,omitempty"`
	TaskId               *int64                     `json:"task_id,omitempty"`
	TaskInsertedAt       *pgtype.Timestamptz        `json:"task_inserted_at,omitempty"`
	TenantID             uuid.UUID                  `json:"tenant_id"`
	WorkflowID           uuid.UUID                  `json:"workflow_id"`
	WorkflowVersionId    uuid.UUID                  `json:"workflow_version_id"`
	RetryCount           *int                       `json:"retry_count,omitempty"`
	IdempotencyKey       *string                    `json:"idempotency_key"`
}

type V1WorkflowRunPopulator struct {
	WorkflowRun  *WorkflowRunData
	TaskMetadata []TaskMetadata
}

type TaskRunMetric struct {
	Status        string `json:"status"`
	Count         uint64 `json:"count"`
	EvictedCount  uint64 `json:"evictedCount,omitempty"`
	OnWorkerCount uint64 `json:"onWorkerCount,omitempty"`
}
type Sticky string

const (
	STICKY_HARD Sticky = "HARD"
	STICKY_SOFT Sticky = "SOFT"
	STICKY_NONE Sticky = "NONE"
)

type EventType string

const (
	EVENT_TYPE_REQUEUED_NO_WORKER   EventType = "REQUEUED_NO_WORKER"
	EVENT_TYPE_REQUEUED_RATE_LIMIT  EventType = "REQUEUED_RATE_LIMIT"
	EVENT_TYPE_SCHEDULING_TIMED_OUT EventType = "SCHEDULING_TIMED_OUT"
	EVENT_TYPE_ASSIGNED             EventType = "ASSIGNED"
	EVENT_TYPE_STARTED              EventType = "STARTED"
	EVENT_TYPE_FINISHED             EventType = "FINISHED"
	EVENT_TYPE_FAILED               EventType = "FAILED"
	EVENT_TYPE_RETRYING             EventType = "RETRYING"
	EVENT_TYPE_CANCELLED            EventType = "CANCELLED"
	EVENT_TYPE_TIMED_OUT            EventType = "TIMED_OUT"
	EVENT_TYPE_REASSIGNED           EventType = "REASSIGNED"
	EVENT_TYPE_SLOT_RELEASED        EventType = "SLOT_RELEASED"
	EVENT_TYPE_TIMEOUT_REFRESHED    EventType = "TIMEOUT_REFRESHED"
	EVENT_TYPE_RETRIED_BY_USER      EventType = "RETRIED_BY_USER"
	EVENT_TYPE_SENT_TO_WORKER       EventType = "SENT_TO_WORKER"
	EVENT_TYPE_RATE_LIMIT_ERROR     EventType = "RATE_LIMIT_ERROR"
	EVENT_TYPE_ACKNOWLEDGED         EventType = "ACKNOWLEDGED"
	EVENT_TYPE_CREATED              EventType = "CREATED"
	EVENT_TYPE_QUEUED               EventType = "QUEUED"
)

type ReadableTaskStatus string

const (
	READABLE_TASK_STATUS_QUEUED    ReadableTaskStatus = "QUEUED"
	READABLE_TASK_STATUS_RUNNING   ReadableTaskStatus = "RUNNING"
	READABLE_TASK_STATUS_COMPLETED ReadableTaskStatus = "COMPLETED"
	READABLE_TASK_STATUS_CANCELLED ReadableTaskStatus = "CANCELLED"
	READABLE_TASK_STATUS_FAILED    ReadableTaskStatus = "FAILED"
)

func (s ReadableTaskStatus) EnumValue() int {
	switch s {
	case READABLE_TASK_STATUS_QUEUED:
		return 1
	case READABLE_TASK_STATUS_RUNNING:
		return 2
	case READABLE_TASK_STATUS_COMPLETED:
		return 3
	case READABLE_TASK_STATUS_CANCELLED:
		return 4
	case READABLE_TASK_STATUS_FAILED:
		return 5
	default:
		return -1
	}
}

type UpdateTaskStatusRow struct {
	TenantId       uuid.UUID
	TaskId         int64
	TaskInsertedAt pgtype.Timestamptz
	ReadableStatus enums.V1ReadableStatusOlap
	ExternalId     uuid.UUID
	LatestWorkerId uuid.UUID
	WorkflowId     uuid.UUID
	IsDAGTask      bool
	DagID          pgtype.Int8
	DagInsertedAt  pgtype.Timestamptz
}

type UpdateDAGStatusRow struct {
	TenantId       uuid.UUID
	DagId          int64
	DagInsertedAt  pgtype.Timestamptz
	ReadableStatus enums.V1ReadableStatusOlap
	ExternalId     uuid.UUID
	WorkflowId     uuid.UUID
}

type StatusUpdateResult struct {
	TaskRows []UpdateTaskStatusRow
	DAGRows  []UpdateDAGStatusRow
}

type TaskWithPayloads struct {
	*sqlcv1.PopulateTaskRunDataRow
	InputPayload       []byte
	OutputPayload      []byte
	NumSpawnedChildren int64
}

type TaskEventWithPayloads struct {
	*sqlcv1.ListTaskEventsForWorkflowRunRow
	OutputPayload []byte
}

type OLAPRepository interface {
	UpdateTablePartitions(ctx context.Context) error
	SetAuditLogArchiveStore(store AuditLogArchiveStore, rowsPerFile int32)
	ArchiveAuditLogPartitions(ctx context.Context, opts ArchiveAuditLogPartitionsOpts) error
	// CreateAuditLogs inserts a batch from the audit log outbox. A batch can be delivered more than
	// once, so an entry already stored with the same tenant ID, inserted-at and ID is skipped.
	CreateAuditLogs(ctx context.Context, entries []AuditLogEntry) error
	SetReadReplicaPool(pool *fairpool.Pool)
	Aggregates() *olapagg.Aggregator
	AddStreamBytes(ctx context.Context, usage []TenantStreamBytes) error
	SetPayloadStoreOnSeparateDatabase(store PayloadStoreRepository)

	ReadTaskRun(ctx context.Context, taskExternalId uuid.UUID) (*sqlcv1.V1TasksOlap, error)
	ReadWorkflowRun(ctx context.Context, workflowRunExternalId uuid.UUID) (*V1WorkflowRunPopulator, error)
	ReadTaskRunData(ctx context.Context, tenantId uuid.UUID, taskId int64, taskInsertedAt pgtype.Timestamptz, retryCount *int) (*TaskWithPayloads, uuid.UUID, error)

	ListTasks(ctx context.Context, tenantId uuid.UUID, opts ListTaskRunOpts) ([]*TaskWithPayloads, int, error)
	ListWorkflowRuns(ctx context.Context, tenantId uuid.UUID, opts ListWorkflowRunOpts) ([]*WorkflowRunData, int, error)

	ListWorkflowRunIds(ctx context.Context, tenantId uuid.UUID, opts ListWorkflowRunOpts) ([]*sqlcv1.FetchWorkflowRunIdsRow, error)
	ListFailedWorkflowRunsByFinishedAt(ctx context.Context, tenantId uuid.UUID, finishedAfter, finishedThrough time.Time, limit int) ([]*WorkflowRunData, error)
	CountTasks(ctx context.Context, tenantId uuid.UUID, opts ListTaskRunOpts) (int, error)
	CountWorkflowRuns(ctx context.Context, tenantId uuid.UUID, opts ListWorkflowRunOpts) (int, error)
	ListTaskRunEvents(ctx context.Context, tenantId uuid.UUID, taskId int64, taskInsertedAt pgtype.Timestamptz, limit, offset *int64) ([]*sqlcv1.ListTaskEventsRow, error)
	ListTaskRunEventsByWorkflowRunId(ctx context.Context, tenantId uuid.UUID, workflowRunId uuid.UUID, includeOrchestratorEvents bool) ([]*TaskEventWithPayloads, error)
	ListWorkflowRunDisplayNames(ctx context.Context, tenantId uuid.UUID, externalIds []uuid.UUID) ([]*sqlcv1.ListWorkflowRunDisplayNamesRow, error)
	ReadTaskRunMetrics(ctx context.Context, tenantId uuid.UUID, opts ReadTaskRunMetricsOpts) ([]TaskRunMetric, error)
	CreateTasks(ctx context.Context, tenantId uuid.UUID, tasks []*V1TaskWithPayload) (*StatusUpdateResult, map[uuid.UUID]struct{}, error)
	CreateTaskEvents(ctx context.Context, tenantId uuid.UUID, events []sqlcv1.CreateTaskEventsOLAPParams, eventExternalIdToWorkflowRunId map[uuid.UUID]uuid.UUID, retriedEventIds map[uuid.UUID]struct{}, orchestratorUpdates []OrchestratorDAGStatusUpdateOpt, operatorRunIds map[uuid.UUID]struct{}) (*StatusUpdateResult, map[uuid.UUID]struct{}, error)
	CreateDAGs(ctx context.Context, tenantId uuid.UUID, dags []*DAGWithData) (map[uuid.UUID]struct{}, error)
	GetTaskPointMetrics(ctx context.Context, tenantId uuid.UUID, startTimestamp *time.Time, endTimestamp *time.Time, bucketInterval time.Duration) ([]*sqlcv1.GetTaskPointMetricsRow, error)
	UpdateTaskStatuses(ctx context.Context, tenantIds []uuid.UUID) (bool, []UpdateTaskStatusRow, error)
	UpdateDAGStatuses(ctx context.Context, tenantIds []uuid.UUID) (bool, []UpdateDAGStatusRow, error)
	ReadDAG(ctx context.Context, dagExternalId uuid.UUID) (*sqlcv1.V1DagsOlap, error)
	ListTasksByDAGId(ctx context.Context, tenantId uuid.UUID, dagIds []uuid.UUID, includePayloads bool) ([]*TaskWithPayloads, map[int64]uuid.UUID, error)
	ListTasksByIdAndInsertedAt(ctx context.Context, tenantId uuid.UUID, taskMetadata []TaskMetadata, includePayloads bool) ([]*TaskWithPayloads, error)

	// ListTasksByExternalIds returns a list of tasks based on their external ids or the external id of their parent DAG.
	// In the case of a DAG, we flatten the result into the list of tasks which belong to that DAG.
	ListTasksByExternalIds(ctx context.Context, tenantId uuid.UUID, externalIds []uuid.UUID) ([]*sqlcv1.FlattenTasksByExternalIdsRow, error)

	GetTaskTimings(ctx context.Context, tenantId, workflowRunId uuid.UUID, depth int32) ([]*sqlcv1.PopulateTaskRunDataRow, map[uuid.UUID]int32, error)

	// Events queries
	BulkCreateEventsAndTriggers(ctx context.Context, events sqlcv1.BulkCreateEventsOLAPParams, eventPayloadCopies []StoreOLAPPayloadOpts, triggers []EventTriggersFromExternalId) error
	ListEvents(ctx context.Context, opts sqlcv1.ListEventsParams) ([]*EventWithPayload, *int64, error)
	GetEvent(ctx context.Context, externalId uuid.UUID) (*sqlcv1.V1EventsOlap, error)
	GetEventWithPayload(ctx context.Context, externalId, tenantId uuid.UUID) (*EventWithPayload, error)
	ListEventKeys(ctx context.Context, tenantId uuid.UUID) ([]string, error)

	GetDAGDurations(ctx context.Context, tenantId uuid.UUID, externalIds []uuid.UUID, minInsertedAt pgtype.Timestamptz) (map[string]*sqlcv1.GetDagDurationsRow, error)
	GetTaskDurationsByTaskIds(ctx context.Context, tenantId uuid.UUID, taskIds []int64, taskInsertedAts []pgtype.Timestamptz, readableStatuses []enums.V1ReadableStatusOlap) (map[int64]*sqlcv1.GetTaskDurationsByTaskIdsRow, error)
	GetTaskStartedTimestamps(ctx context.Context, tenantId uuid.UUID, taskIds []int64, taskInsertedAts []time.Time, retryCounts []int32) ([]*sqlcv1.GetTaskStartedTimestampsRow, error)

	CreateIncomingWebhookValidationFailureLogs(ctx context.Context, tenantId uuid.UUID, opts []CreateIncomingWebhookFailureLogOpts) error
	StoreCELEvaluationFailures(ctx context.Context, tenantId uuid.UUID, failures []CELEvaluationFailure) error
	PutPayloads(ctx context.Context, tx sqlcv1.DBTX, tenantId uuid.UUID, putPayloadOpts ...StoreOLAPPayloadOpts) error
	ReadPayload(ctx context.Context, tenantId uuid.UUID, opt ReadOLAPPayloadOpts) ([]byte, error)

	AnalyzeOLAPTables(ctx context.Context) error

	PayloadStore() PayloadStoreRepository
	StatusUpdateBatchSizeLimits() StatusUpdateBatchSizeLimits

	ListWorkflowRunExternalIds(ctx context.Context, tenantId uuid.UUID, opts ListWorkflowRunOpts) ([]uuid.UUID, error)

	CountOLAPTempTableSizeForDAGStatusUpdates(ctx context.Context) (int64, error)
	CountOLAPTempTableSizeForTaskStatusUpdates(ctx context.Context) (int64, error)
	ListYesterdayRunCountsByStatus(ctx context.Context) (map[enums.V1ReadableStatusOlap]int64, error)

	CreateSpans(ctx context.Context, tenantId uuid.UUID, opts *CreateSpansOpts) error
	ListSpansByTraceId(ctx context.Context, tenantId uuid.UUID, traceId []byte, offset, limit int64) (*ListSpansResult, error)
	CreateSpanLookupTableEntries(ctx context.Context, tenantId uuid.UUID, opts *CreateSpansOpts) error
	LookUpTraceId(ctx context.Context, tenantId uuid.UUID, runExternalId uuid.UUID) ([]byte, error)
}

type StatusUpdateBatchSizeLimits struct {
	Task int32
	DAG  int32
}
type OLAPRepositoryImpl struct {
	*sharedRepository

	readPool *fairpool.Pool

	eventCache *lru.Cache[string, bool]

	olapRetentionPeriod time.Duration

	// makes the metrics queries fall back to the raw run tables for buckets before the aggregate triggers were set up
	includeRawDataInAggregates bool

	statusUpdateBatchSizeLimits StatusUpdateBatchSizeLimits

	aggregates *olapagg.Aggregator

	auditLogArchiveStore       AuditLogArchiveStore
	auditLogArchiveRowsPerFile int32
}

// NewOLAPRepositoryFromPool builds an OLAP repository on a dedicated, ungated pool. See
// NewOLAPRepositoryFromFairPool for one that honours fairpool caps.
func NewOLAPRepositoryFromPool(
	pool *pgxpool.Pool,
	l *zerolog.Logger,
	olapRetentionPeriod time.Duration,
	tenantLimitConfig limits.LimitConfigFile, enforceLimits bool,
	payloadStoreOpts PayloadStoreRepositoryOpts,
	statusUpdateBatchSizeLimits StatusUpdateBatchSizeLimits,
	cacheDuration time.Duration,
	includeRawDataInAggregates bool,
) (OLAPRepository, func() error) {
	return NewOLAPRepositoryFromFairPool(fairpool.Ungated(pool), l, olapRetentionPeriod, tenantLimitConfig, enforceLimits, payloadStoreOpts, statusUpdateBatchSizeLimits, cacheDuration, includeRawDataInAggregates)
}

// NewOLAPRepositoryFromFairPool builds an OLAP repository on a dedicated pool for a separate OLAP
// database. Partition DDL runs on the pool's underlying connections, since there is no pgbouncer
// in front of it.
func NewOLAPRepositoryFromFairPool(
	pool *fairpool.Pool,
	l *zerolog.Logger,
	olapRetentionPeriod time.Duration,
	tenantLimitConfig limits.LimitConfigFile, enforceLimits bool,
	payloadStoreOpts PayloadStoreRepositoryOpts,
	statusUpdateBatchSizeLimits StatusUpdateBatchSizeLimits,
	cacheDuration time.Duration,
	includeRawDataInAggregates bool,
) (OLAPRepository, func() error) {
	v := validator.NewDefaultValidator()

	shared, cleanupShared := newSharedRepository(pool, pool.Unwrap(), v, l, payloadStoreOpts, tenantLimitConfig, enforceLimits, cacheDuration, false, false)

	return newOLAPRepository(shared, olapRetentionPeriod, statusUpdateBatchSizeLimits, includeRawDataInAggregates), cleanupShared
}

func newOLAPRepository(shared *sharedRepository, olapRetentionPeriod time.Duration, statusUpdateBatchSizeLimits StatusUpdateBatchSizeLimits, includeRawDataInAggregates bool) OLAPRepository {
	eventCache, err := lru.New[string, bool](100000)

	if err != nil {
		log.Fatal(err)
	}

	aggOpts := olapagg.DefaultOpts()
	aggOpts.Partitions = NUM_PARTITIONS

	return &OLAPRepositoryImpl{
		sharedRepository:            shared,
		readPool:                    shared.pool,
		eventCache:                  eventCache,
		olapRetentionPeriod:         olapRetentionPeriod,
		includeRawDataInAggregates:  includeRawDataInAggregates,
		statusUpdateBatchSizeLimits: statusUpdateBatchSizeLimits,
		aggregates:                  olapagg.New(shared.pool.ForShared(), shared.l, aggOpts),
	}
}

func (r *OLAPRepositoryImpl) Aggregates() *olapagg.Aggregator {
	return r.aggregates
}

// aggregatesCompleteFrom returns the first bucket the aggregates count completely. It is the epoch
// when they are complete for all time.
func (r *OLAPRepositoryImpl) aggregatesCompleteFrom(ctx context.Context, db sqlcv1.DBTX) (pgtype.Timestamptz, error) {
	if !r.includeRawDataInAggregates {
		return sqlchelpers.TimestamptzFromTime(time.Unix(0, 0).UTC()), nil
	}

	return r.queries.GetOLAPAggregatesCompleteFrom(ctx, db)
}

func roundDownToMinute(t time.Time) time.Time {
	return t.Truncate(time.Minute)
}

func roundUpToMinute(t time.Time) time.Time {
	return t.Add(time.Minute - time.Nanosecond).Truncate(time.Minute)
}

// runPartitionDDLWithLockTimeout runs fn in one transaction that waits at most a minute for
// each lock. While we wait, other queries on the same tables queue up behind us, so if the wait
// runs out we give up and try again on the next scheduled run rather than waiting forever.
//
// fn may only run statements that Postgres allows inside a transaction. DETACH PARTITION
// CONCURRENTLY is not one of them, so it uses a plain connection instead.
func runPartitionDDLWithLockTimeout(ctx context.Context, pool *pgxpool.Pool, logger *zerolog.Logger, fn func(tx pgx.Tx) error) error {
	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, pool, logger)

	if err != nil {
		return err
	}

	defer rollback()

	if _, err = tx.Exec(ctx, "SET LOCAL lock_timeout = '1min'"); err != nil {
		return fmt.Errorf("set lock_timeout: %w", err)
	}

	err = fn(tx)

	if err != nil && isPartitionLockConflict(err) {
		return ErrPartitionLockConflict
	} else if err != nil {
		return err
	}

	return commit(ctx)
}

func (r *OLAPRepositoryImpl) createPartitionsForDate(ctx context.Context, tx pgx.Tx, date time.Time) error {
	creations, err := r.queries.CreateOLAPPartitions(ctx, tx, sqlcv1.CreateOLAPPartitionsParams{
		Date:       pgtype.Date{Time: date, Valid: true},
		Partitions: NUM_PARTITIONS,
	})

	if err != nil {
		return err
	}

	if creations.V1PayloadsOlap > 0 {
		if err := createExternalIdUniqueConstraintsOnDailyPartitions(ctx, tx, "v1_payloads_olap", date); err != nil {
			return err
		}
	}

	if creations.V1LookupTableOlap > 0 {
		return createExternalIdUniqueConstraintsOnMonthlyPartitions(ctx, tx, "v1_lookup_table_olap", date)
	}

	return nil
}

func (r *OLAPRepositoryImpl) UpdateTablePartitions(ctx context.Context) error {
	const leaseKey = "v1_olap_partitions"

	leases, err := r.acquirePartitionLease(ctx, r.ddlPool, leaseKey, partitionUpdateLeaseDuration)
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
	removeBefore := today.Add(-1 * r.olapRetentionPeriod)

	// important: uses the ddlPool because these operations are critical (shouldn't be blocked by the main app pool)
	// and not all can run inside of a transaction (e.g. DETACH PARTITION CONCURRENTLY),
	// so they cannot go through pgbouncer when it's configured.
	//
	// Each day's partitions are created in their own short-lock_timeout transaction so we fail fast
	// (ErrPartitionLockConflict) if ANALYZE is holding a conflicting lock.
	if err = runPartitionDDLWithLockTimeout(ctx, r.ddlPool, r.l, func(tx pgx.Tx) error {
		return r.createPartitionsForDate(ctx, tx, today)
	}); err != nil {
		return err
	}

	if err = runPartitionDDLWithLockTimeout(ctx, r.ddlPool, r.l, func(tx pgx.Tx) error {
		return r.createPartitionsForDate(ctx, tx, tomorrow)
	}); err != nil {
		return err
	}

	partitions, err := r.queries.ListOLAPPartitionsBeforeDate(ctx, r.ddlPool, pgtype.Date{Time: removeBefore, Valid: true})

	if err != nil {
		return err
	}

	if len(partitions) > 0 {
		r.l.Warn().Ctx(ctx).Msgf("removing partitions before %s using retention period of %s", removeBefore.Format(time.RFC3339), r.olapRetentionPeriod)
	}

	for _, partition := range partitions {
		r.l.Debug().Ctx(ctx).Msgf("detaching partition %s", partition.PartitionName)

		conn, release, err := sqlchelpers.AcquireConnectionWithStatementTimeout(ctx, r.ddlPool, r.l, 30*60*1000) // 30 minutes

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
			fmt.Sprintf("ALTER TABLE %s DETACH PARTITION %s CONCURRENTLY", partition.ParentTable, partition.PartitionName),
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
				fmt.Sprintf("ALTER TABLE %s DETACH PARTITION %s FINALIZE", partition.ParentTable, partition.PartitionName),
			)

			if err != nil {
				releaseConn()
				return fmt.Errorf("failed to finalize pending detach for partition %s: %w", partition.PartitionName, err)
			}
		}

		_, err = conn.Exec(
			ctx,
			fmt.Sprintf("DROP TABLE %s", partition.PartitionName),
		)

		if err != nil {
			releaseConn()
			if isLockNotAvailable(err) {
				return ErrPartitionLockConflict
			}
			return err
		}

		releaseConn()
	}

	// Runs last so that if it gives up on a lock, partition creation and cleanup above have
	// already finished.
	return runPartitionDDLWithLockTimeout(ctx, r.ddlPool, r.l, func(tx pgx.Tx) error {
		return reattachIndicesToParents(ctx, r.queries, tx, true)
	})
}

func (r *OLAPRepositoryImpl) SetReadReplicaPool(pool *fairpool.Pool) {
	r.readPool = pool
}

// When OLAP runs on its own database, shared payloads must be read through a payload store backed by the core pool.
func (r *OLAPRepositoryImpl) SetPayloadStoreOnSeparateDatabase(store PayloadStoreRepository) {
	r.payloadStore = store
}

func (r *OLAPRepositoryImpl) PayloadStore() PayloadStoreRepository {
	return r.payloadStore
}

func StringToReadableStatus(status string) ReadableTaskStatus {
	switch status {
	case "QUEUED":
		return READABLE_TASK_STATUS_QUEUED
	case "RUNNING":
		return READABLE_TASK_STATUS_RUNNING
	case "COMPLETED":
		return READABLE_TASK_STATUS_COMPLETED
	case "CANCELLED":
		return READABLE_TASK_STATUS_CANCELLED
	case "FAILED":
		return READABLE_TASK_STATUS_FAILED
	default:
		return READABLE_TASK_STATUS_QUEUED
	}
}

func (r *OLAPRepositoryImpl) ReadTaskRun(ctx context.Context, taskExternalId uuid.UUID) (*sqlcv1.V1TasksOlap, error) {
	row, err := r.queries.ReadTaskByExternalID(ctx, r.readPool.ForShared(), taskExternalId)

	if err != nil {
		return nil, err
	}

	return &sqlcv1.V1TasksOlap{
		TenantID:             row.TenantID,
		ID:                   row.ID,
		InsertedAt:           row.InsertedAt,
		Queue:                row.Queue,
		ActionID:             row.ActionID,
		StepID:               row.StepID,
		WorkflowID:           row.WorkflowID,
		ScheduleTimeout:      row.ScheduleTimeout,
		StepTimeout:          row.StepTimeout,
		Priority:             row.Priority,
		Sticky:               row.Sticky,
		DesiredWorkerID:      row.DesiredWorkerID,
		DisplayName:          row.DisplayName,
		Input:                row.Input,
		AdditionalMetadata:   row.AdditionalMetadata,
		DagID:                row.DagID,
		DagInsertedAt:        row.DagInsertedAt,
		ReadableStatus:       row.ReadableStatus,
		ExternalID:           row.ExternalID,
		LatestRetryCount:     row.LatestRetryCount,
		LatestWorkerID:       row.LatestWorkerID,
		ParentTaskExternalID: row.ParentTaskExternalID,
	}, nil
}

type TaskMetadata struct {
	TaskID         int64     `json:"task_id"`
	TaskInsertedAt time.Time `json:"task_inserted_at"`
}

func ParseTaskMetadata(jsonData []byte) ([]TaskMetadata, error) {
	var tasks []TaskMetadata

	if len(jsonData) == 0 {
		return tasks, nil
	}

	err := json.Unmarshal(jsonData, &tasks)
	if err != nil {
		return nil, err
	}
	return tasks, nil
}

func (r *OLAPRepositoryImpl) ReadWorkflowRun(ctx context.Context, workflowRunExternalId uuid.UUID) (*V1WorkflowRunPopulator, error) {
	row, err := r.queries.ReadWorkflowRunByExternalId(ctx, r.readPool.ForShared(), workflowRunExternalId)

	if err != nil {
		return nil, err
	}

	taskMetadata, err := ParseTaskMetadata(row.TaskMetadata)

	if err != nil {
		return nil, err
	}

	inputOpts := ReadOLAPPayloadOpts{
		ExternalId:         row.ExternalID,
		InsertedAt:         row.InsertedAt,
		PayloadReferenceId: row.PayloadReferenceID,
		Kind:               PayloadKindTaskInput,
	}

	if row.Kind == enums.V1RunKindDAG {
		inputOpts = ReadOLAPPayloadOpts{
			ExternalId:         row.ExternalID,
			InsertedAt:         row.InsertedAt,
			PayloadReferenceId: row.PayloadReferenceID,
			Kind:               PayloadKindDAGInput,
		}
	}

	inputPayload, err := r.ReadPayload(ctx, row.TenantID, inputOpts)

	if err != nil {
		return nil, err
	}

	var outputPayload []byte

	if row.OutputEventExternalID != nil {
		outputPayload, err = r.ReadPayload(ctx, row.TenantID, ReadOLAPPayloadOpts{
			ExternalId:         *row.OutputEventExternalID,
			InsertedAt:         row.OutputEventInsertedAt,
			PayloadReferenceId: row.OutputEventPayloadReferenceID,
			Kind:               PayloadKindTaskOutput,
		})

		if err != nil {
			return nil, err
		}
	}

	return &V1WorkflowRunPopulator{
		WorkflowRun: &WorkflowRunData{
			TenantID:             row.TenantID,
			InsertedAt:           row.InsertedAt,
			ExternalID:           row.ExternalID,
			ReadableStatus:       row.ReadableStatus,
			Kind:                 row.Kind,
			WorkflowID:           row.WorkflowID,
			DisplayName:          row.DisplayName,
			AdditionalMetadata:   row.AdditionalMetadata,
			CreatedAt:            row.CreatedAt,
			StartedAt:            row.StartedAt,
			FinishedAt:           row.FinishedAt,
			ErrorMessage:         row.ErrorMessage.String,
			WorkflowVersionId:    row.WorkflowVersionID,
			Input:                inputPayload,
			ParentTaskExternalId: row.ParentTaskExternalID,
			Output:               outputPayload,
		},
		TaskMetadata: taskMetadata,
	}, nil
}

func (r *OLAPRepositoryImpl) ReadTaskRunData(ctx context.Context, tenantId uuid.UUID, taskId int64, taskInsertedAt pgtype.Timestamptz, retryCount *int) (*TaskWithPayloads, uuid.UUID, error) {
	readDB := r.readPool.ForTenant(tenantId)

	emptyUUID := uuid.UUID{}

	params := sqlcv1.PopulateSingleTaskRunDataParams{
		Taskid:         taskId,
		Tenantid:       tenantId,
		Taskinsertedat: taskInsertedAt,
	}

	if retryCount != nil {
		params.RetryCount = pgtype.Int4{Int32: int32(*retryCount), Valid: true} // #nosec G115 -- retry count is engine-bounded, never near int32 range
	}

	taskRun, err := r.queries.PopulateSingleTaskRunData(ctx, readDB, params)

	if err != nil {
		return nil, emptyUUID, err
	}

	var workflowRunId uuid.UUID

	inputOpts := ReadOLAPPayloadOpts{
		ExternalId:         taskRun.ExternalID,
		InsertedAt:         taskRun.InsertedAt,
		PayloadReferenceId: taskRun.PayloadReferenceID,
		Kind:               PayloadKindTaskInput,
	}

	if taskRun.DagID.Valid {
		dag, err := r.queries.GetWorkflowRunIdFromDagIdInsertedAt(ctx, readDB, sqlcv1.GetWorkflowRunIdFromDagIdInsertedAtParams{
			Dagid:         taskRun.DagID.Int64,
			Daginsertedat: taskRun.DagInsertedAt,
		})

		if err != nil {
			return nil, emptyUUID, err
		}

		workflowRunId = dag.ExternalID

		inputOpts = ReadOLAPPayloadOpts{
			ExternalId:         dag.ExternalID,
			InsertedAt:         taskRun.DagInsertedAt,
			PayloadReferenceId: dag.PayloadReferenceID,
			Kind:               PayloadKindDAGInput,
		}
	} else {
		workflowRunId = taskRun.ExternalID
	}

	retrievePayloadOpts := []ReadOLAPPayloadOpts{inputOpts}

	if taskRun.OutputEventExternalID != nil {
		retrievePayloadOpts = append(retrievePayloadOpts, ReadOLAPPayloadOpts{
			ExternalId:         *taskRun.OutputEventExternalID,
			InsertedAt:         taskRun.OutputEventInsertedAt,
			PayloadReferenceId: taskRun.OutputEventPayloadReferenceID,
			Kind:               PayloadKindTaskOutput,
		})
	}

	payloads, err := r.readPayloads(ctx, tenantId, retrievePayloadOpts...)

	if err != nil {
		return nil, emptyUUID, err
	}

	input, exists := payloads[inputOpts.ExternalId]

	if !exists {
		input = taskRun.Input
	}

	var output []byte
	if taskRun.OutputEventExternalID != nil {
		output, exists = payloads[*taskRun.OutputEventExternalID]

		if !exists {
			output = taskRun.Output
		}
	} else {
		output = taskRun.Output
	}

	return &TaskWithPayloads{
		&sqlcv1.PopulateTaskRunDataRow{
			TenantID:              taskRun.TenantID,
			ID:                    taskRun.ID,
			InsertedAt:            taskRun.InsertedAt,
			ExternalID:            taskRun.ExternalID,
			Queue:                 taskRun.Queue,
			ActionID:              taskRun.ActionID,
			StepID:                taskRun.StepID,
			WorkflowID:            taskRun.WorkflowID,
			WorkflowVersionID:     taskRun.WorkflowVersionID,
			ScheduleTimeout:       taskRun.ScheduleTimeout,
			StepTimeout:           taskRun.StepTimeout,
			Priority:              taskRun.Priority,
			Sticky:                taskRun.Sticky,
			DisplayName:           taskRun.DisplayName,
			AdditionalMetadata:    taskRun.RunAdditionalMetadata,
			ParentTaskExternalID:  taskRun.ParentTaskExternalID,
			Status:                taskRun.Status,
			WorkflowRunID:         workflowRunId,
			FinishedAt:            taskRun.FinishedAt,
			StartedAt:             taskRun.StartedAt,
			QueuedAt:              taskRun.QueuedAt,
			ErrorMessage:          taskRun.ErrorMessage,
			RetryCount:            taskRun.RetryCount,
			OutputEventExternalID: taskRun.OutputEventExternalID,
			OutputEventInsertedAt: taskRun.OutputEventInsertedAt,
			IsStandalone:          taskRun.IsStandalone,
			IsDurable:             taskRun.IsDurable,
		},
		input,
		output,
		taskRun.SpawnedChildren.Int64,
	}, workflowRunId, nil
}

func (r *OLAPRepositoryImpl) ListTasks(ctx context.Context, tenantId uuid.UUID, opts ListTaskRunOpts) ([]*TaskWithPayloads, int, error) {
	readDB := r.readPool.ForTenant(tenantId)

	ctx, span := telemetry.NewSpan(ctx, "list-tasks-olap")
	defer span.End()

	params, err := listTasksParamsFromOpts(tenantId, opts)

	if err != nil {
		return nil, 0, err
	}

	var (
		rows  []*sqlcv1.ListTasksOlapRow
		count int64
	)

	rows, err = r.queries.ListTasksOlap(ctx, readDB, params)

	if err != nil {
		return nil, 0, err
	}

	if err := checkTasksWithPayloads(opts.IncludePayloads, len(rows)); err != nil {
		return nil, 0, err
	}

	if opts.IncludeTotalCount {
		count, err = r.queries.CountTasks(ctx, readDB, countTasksParamsFromListTasksParams(params))

		if err != nil {
			return nil, 0, err
		}
	}

	idsInsertedAts := make([]IdInsertedAt, 0, len(rows))

	for _, row := range rows {
		idsInsertedAts = append(idsInsertedAts, IdInsertedAt{
			ID:                   row.ID,
			InsertedAtUnixMicros: row.InsertedAt.Time.UnixMicro(),
		})
	}

	tasksWithData, err := r.populateTaskRunData(ctx, readDB, tenantId, idsInsertedAts, opts.IncludePayloads)

	if err != nil {
		return nil, 0, err
	}

	payloads := make(map[uuid.UUID][]byte)

	if opts.IncludePayloads {
		retrievePayloadOpts := enumerables.FlatMap(tasksWithData, taskRunPayloadReadOpts)

		payloads, err = r.readPayloads(ctx, tenantId, retrievePayloadOpts...)

		if err != nil {
			return nil, 0, err
		}
	}

	result := make([]*TaskWithPayloads, 0, len(tasksWithData))

	for _, task := range tasksWithData {
		input, exists := payloads[task.ExternalID]

		if !exists {
			input = task.Input
		}

		var output []byte

		if task.OutputEventExternalID != nil {
			output, exists = payloads[*task.OutputEventExternalID]

			if !exists {
				output = task.Output
			}
		} else {
			output = task.Output
		}

		result = append(result, &TaskWithPayloads{
			task,
			input,
			output,
			int64(0),
		})
	}

	return result, int(count), nil
}

func (r *OLAPRepositoryImpl) ListTasksByDAGId(ctx context.Context, tenantId uuid.UUID, dagids []uuid.UUID, includePayloads bool) ([]*TaskWithPayloads, map[int64]uuid.UUID, error) {
	readDB := r.readPool.ForTenant(tenantId)

	ctx, span := telemetry.NewSpan(ctx, "list-tasks-by-dag-id-olap")
	defer span.End()

	taskIdToDagExternalId := make(map[int64]uuid.UUID)

	tasks, err := r.queries.ListTasksByDAGIds(ctx, readDB, sqlcv1.ListTasksByDAGIdsParams{
		Dagids:   dagids,
		Tenantid: tenantId,
	})

	if err != nil {
		return nil, taskIdToDagExternalId, err
	}

	// The page limit bounds the DAG runs, not their child tasks.
	if err := checkTasksWithPayloads(includePayloads, len(tasks)); err != nil {
		return nil, taskIdToDagExternalId, err
	}

	idsInsertedAts := make([]IdInsertedAt, 0, len(tasks))

	for _, row := range tasks {
		taskIdToDagExternalId[row.TaskID] = row.DagExternalID
		idsInsertedAts = append(idsInsertedAts, IdInsertedAt{
			ID:                   row.TaskID,
			InsertedAtUnixMicros: row.TaskInsertedAt.Time.UnixMicro(),
		})
	}

	tasksWithData, err := r.populateTaskRunData(ctx, readDB, tenantId, idsInsertedAts, includePayloads)

	if err != nil {
		return nil, taskIdToDagExternalId, err
	}

	payloads := make(map[uuid.UUID][]byte)

	if includePayloads {
		retrievePayloadOpts := enumerables.FlatMap(tasksWithData, taskRunPayloadReadOpts)

		payloads, err = r.readPayloads(ctx, tenantId, retrievePayloadOpts...)

		if err != nil {
			return nil, taskIdToDagExternalId, err
		}
	}

	result := make([]*TaskWithPayloads, 0, len(tasksWithData))

	for _, task := range tasksWithData {
		input, exists := payloads[task.ExternalID]

		if !exists {
			input = task.Input
		}

		var output []byte

		if task.OutputEventExternalID != nil {
			output, exists = payloads[*task.OutputEventExternalID]

			if !exists {
				output = task.Output
			}
		} else {
			output = task.Output
		}

		result = append(result, &TaskWithPayloads{
			task,
			input,
			output,
			int64(0),
		})
	}

	return result, taskIdToDagExternalId, nil
}

func (r *OLAPRepositoryImpl) ListTasksByIdAndInsertedAt(ctx context.Context, tenantId uuid.UUID, taskMetadata []TaskMetadata, includePayloads bool) ([]*TaskWithPayloads, error) {
	readDB := r.readPool.ForTenant(tenantId)

	ctx, span := telemetry.NewSpan(ctx, "list-tasks-by-id-and-inserted-at-olap")
	defer span.End()

	idsInsertedAts := make([]IdInsertedAt, 0, len(taskMetadata))

	for _, metadata := range taskMetadata {
		idsInsertedAts = append(idsInsertedAts, IdInsertedAt{
			ID:                   metadata.TaskID,
			InsertedAtUnixMicros: metadata.TaskInsertedAt.UnixMicro(),
		})
	}

	tasksWithData, err := r.populateTaskRunData(ctx, readDB, tenantId, idsInsertedAts, includePayloads)

	if err != nil {
		return nil, err
	}

	payloads := make(map[uuid.UUID][]byte)

	if includePayloads {
		retrievePayloadOpts := enumerables.FlatMap(tasksWithData, taskRunPayloadReadOpts)

		payloads, err = r.readPayloads(ctx, tenantId, retrievePayloadOpts...)

		if err != nil {
			return nil, err
		}
	}

	result := make([]*TaskWithPayloads, 0, len(tasksWithData))

	for _, task := range tasksWithData {
		input, exists := payloads[task.ExternalID]

		if !exists {
			input = task.Input
		}

		var output []byte
		if task.OutputEventExternalID != nil {
			output, exists = payloads[*task.OutputEventExternalID]

			if !exists {
				output = task.Output
			}
		} else {
			output = task.Output
		}

		result = append(result, &TaskWithPayloads{
			task,
			input,
			output,
			int64(0),
		})
	}

	return result, nil
}

func readableStatusesOrDefault(statuses []enums.V1ReadableStatusOlap) []string {
	if len(statuses) == 0 {
		return []string{
			string(enums.V1ReadableStatusOlapQUEUED),
			string(enums.V1ReadableStatusOlapRUNNING),
			string(enums.V1ReadableStatusOlapCOMPLETED),
			string(enums.V1ReadableStatusOlapCANCELLED),
			string(enums.V1ReadableStatusOlapFAILED),
		}
	}

	return enumerables.Map(statuses, func(status enums.V1ReadableStatusOlap) string {
		return string(status)
	})
}

func metadataContainmentObjects(additionalMetadata map[string]interface{}, operator AdditionalMetadataOperator) ([][]byte, error) {
	if len(additionalMetadata) == 0 {
		return nil, nil
	}

	if operator == AdditionalMetadataOperatorAnd {
		object, err := json.Marshal(additionalMetadata)

		if err != nil {
			return nil, err
		}

		return [][]byte{object}, nil
	}

	objects := make([][]byte, 0, len(additionalMetadata))

	for key, value := range additionalMetadata {
		object, err := json.Marshal(map[string]interface{}{key: value})

		if err != nil {
			return nil, err
		}

		objects = append(objects, object)
	}

	return objects, nil
}

func listTasksParamsFromOpts(tenantId uuid.UUID, opts ListTaskRunOpts) (sqlcv1.ListTasksOlapParams, error) {
	metadataContainsAny, err := metadataContainmentObjects(opts.AdditionalMetadata, opts.AdditionalMetadataOperator)

	if err != nil {
		return sqlcv1.ListTasksOlapParams{}, err
	}

	params := sqlcv1.ListTasksOlapParams{
		Tenantid:                      tenantId,
		Since:                         sqlchelpers.TimestamptzFromTime(opts.CreatedAfter),
		Statuses:                      readableStatusesOrDefault(opts.Statuses),
		Tasklimit:                     int32(opts.Limit),  // #nosec G115 -- pagination param, worst case is a bounded/wrong page size, not exploitable
		Taskoffset:                    int32(opts.Offset), // #nosec G115 -- pagination param, worst case is a bounded/wrong page offset, not exploitable
		TriggeringEventExternalId:     opts.TriggeringEventExternalId,
		WorkerId:                      opts.WorkerId,
		IdempotencyKeys:               opts.IdempotencyKeys,
		AdditionalMetadataContainsAny: metadataContainsAny,
	}

	if len(opts.WorkflowIds) > 0 {
		params.WorkflowIds = opts.WorkflowIds
	}

	if opts.FinishedBefore != nil {
		params.Until = sqlchelpers.TimestamptzFromTime(*opts.FinishedBefore)
	}

	return params, nil
}

func countTasksParamsFromListTasksParams(listTasksParams sqlcv1.ListTasksOlapParams) sqlcv1.CountTasksParams {
	return sqlcv1.CountTasksParams{
		Tenantid:                      listTasksParams.Tenantid,
		Since:                         listTasksParams.Since,
		Statuses:                      listTasksParams.Statuses,
		Until:                         listTasksParams.Until,
		WorkflowIds:                   listTasksParams.WorkflowIds,
		WorkerId:                      listTasksParams.WorkerId,
		TriggeringEventExternalId:     listTasksParams.TriggeringEventExternalId,
		AdditionalMetadataContainsAny: listTasksParams.AdditionalMetadataContainsAny,
		IdempotencyKeys:               listTasksParams.IdempotencyKeys,
	}
}

func fetchWorkflowRunIdsParamsFromOpts(tenantId uuid.UUID, opts ListWorkflowRunOpts) (sqlcv1.FetchWorkflowRunIdsParams, error) {
	metadataContainsAny, err := metadataContainmentObjects(opts.AdditionalMetadata, opts.AdditionalMetadataOperator)

	if err != nil {
		return sqlcv1.FetchWorkflowRunIdsParams{}, err
	}

	params := sqlcv1.FetchWorkflowRunIdsParams{
		Tenantid:                      tenantId,
		Since:                         sqlchelpers.TimestamptzFromTime(opts.CreatedAfter),
		Statuses:                      readableStatusesOrDefault(opts.Statuses),
		Listworkflowrunslimit:         int32(opts.Limit),  // #nosec G115 -- pagination param, worst case is a bounded/wrong page size, not exploitable
		Listworkflowrunsoffset:        int32(opts.Offset), // #nosec G115 -- pagination param, worst case is a bounded/wrong page offset, not exploitable
		ParentTaskExternalId:          opts.ParentTaskExternalId,
		TriggeringEventExternalId:     opts.TriggeringEventExternalId,
		IdempotencyKeys:               opts.IdempotencyKeys,
		AdditionalMetadataContainsAny: metadataContainsAny,
	}

	if len(opts.WorkflowIds) > 0 {
		params.WorkflowIds = opts.WorkflowIds
	}

	if opts.FinishedBefore != nil {
		params.Until = sqlchelpers.TimestamptzFromTime(*opts.FinishedBefore)
	}

	if opts.ListedAfterRun != nil {
		params.ListedAfterRunInsertedAt = sqlchelpers.TimestamptzFromUnixMicros(opts.ListedAfterRun.InsertedAtUnixMicros)
		params.ListedAfterRunId = opts.ListedAfterRun.ID
	}

	return params, nil
}

func countWorkflowRunsParamsFromFetchWorkflowRunIdsParams(fetchWorkflowRunIdsParams sqlcv1.FetchWorkflowRunIdsParams) sqlcv1.CountWorkflowRunsParams {
	return sqlcv1.CountWorkflowRunsParams{
		Tenantid:                      fetchWorkflowRunIdsParams.Tenantid,
		Statuses:                      fetchWorkflowRunIdsParams.Statuses,
		WorkflowIds:                   fetchWorkflowRunIdsParams.WorkflowIds,
		Since:                         fetchWorkflowRunIdsParams.Since,
		Until:                         fetchWorkflowRunIdsParams.Until,
		Keys:                          fetchWorkflowRunIdsParams.Keys,
		Values:                        fetchWorkflowRunIdsParams.Values,
		ParentTaskExternalId:          fetchWorkflowRunIdsParams.ParentTaskExternalId,
		TriggeringEventExternalId:     fetchWorkflowRunIdsParams.TriggeringEventExternalId,
		AdditionalMetadataContainsAny: fetchWorkflowRunIdsParams.AdditionalMetadataContainsAny,
		AdditionalMetadataContainsAll: fetchWorkflowRunIdsParams.AdditionalMetadataContainsAll,
		IdempotencyKeys:               fetchWorkflowRunIdsParams.IdempotencyKeys,
	}
}

func (r *OLAPRepositoryImpl) CountTasks(ctx context.Context, tenantId uuid.UUID, opts ListTaskRunOpts) (int, error) {
	ctx, span := telemetry.NewSpan(ctx, "count-tasks-olap")
	defer span.End()

	listTasksParams, err := listTasksParamsFromOpts(tenantId, opts)

	if err != nil {
		return 0, err
	}

	count, err := r.queries.CountTasks(ctx, r.readPool.ForTenant(tenantId), countTasksParamsFromListTasksParams(listTasksParams))

	if err != nil {
		return 0, err
	}

	return int(count), nil
}

func (r *OLAPRepositoryImpl) CountWorkflowRuns(ctx context.Context, tenantId uuid.UUID, opts ListWorkflowRunOpts) (int, error) {
	ctx, span := telemetry.NewSpan(ctx, "count-workflow-runs-olap")
	defer span.End()

	fetchWorkflowRunIdsParams, err := fetchWorkflowRunIdsParamsFromOpts(tenantId, opts)

	if err != nil {
		return 0, err
	}

	count, err := r.queries.CountWorkflowRuns(ctx, r.readPool.ForTenant(tenantId), countWorkflowRunsParamsFromFetchWorkflowRunIdsParams(fetchWorkflowRunIdsParams))

	if err != nil {
		return 0, err
	}

	return int(count), nil
}

func (r *OLAPRepositoryImpl) ListWorkflowRunIds(ctx context.Context, tenantId uuid.UUID, opts ListWorkflowRunOpts) ([]*sqlcv1.FetchWorkflowRunIdsRow, error) {
	params, err := fetchWorkflowRunIdsParamsFromOpts(tenantId, opts)

	if err != nil {
		return nil, err
	}

	return r.queries.FetchWorkflowRunIds(ctx, r.readPool.ForTenant(tenantId), params)
}

func (r *OLAPRepositoryImpl) ListWorkflowRuns(ctx context.Context, tenantId uuid.UUID, opts ListWorkflowRunOpts) ([]*WorkflowRunData, int, error) {
	readDB := r.readPool.ForTenant(tenantId)

	ctx, span := telemetry.NewSpan(ctx, "list-workflow-runs-olap")
	defer span.End()

	params, err := fetchWorkflowRunIdsParamsFromOpts(tenantId, opts)

	if err != nil {
		return nil, 0, err
	}

	var (
		workflowRunIds []*sqlcv1.FetchWorkflowRunIdsRow
		count          int64
	)

	workflowRunIds, err = r.queries.FetchWorkflowRunIds(ctx, readDB, params)
	if err != nil {
		return nil, 0, err
	}

	if err := checkTasksWithPayloads(opts.IncludePayloads, len(workflowRunIds)); err != nil {
		return nil, 0, err
	}

	if opts.IncludeTotalCount {
		count, err = r.queries.CountWorkflowRuns(ctx, readDB, countWorkflowRunsParamsFromFetchWorkflowRunIdsParams(params))

		if err != nil {
			return nil, 0, err
		}
	}

	res, err := r.populateWorkflowRuns(ctx, readDB, tenantId, workflowRunIds, opts.IncludePayloads)

	if err != nil {
		return nil, 0, err
	}

	return res, int(count), nil
}

// ListFailedWorkflowRunsByFinishedAt returns up to limit FAILED runs with finished_at in (finishedAfter, finishedThrough].
func (r *OLAPRepositoryImpl) ListFailedWorkflowRunsByFinishedAt(ctx context.Context, tenantId uuid.UUID, finishedAfter, finishedThrough time.Time, limit int) ([]*WorkflowRunData, error) {
	// replica lag beyond the alert window's lag would skip runs permanently
	readDB := r.pool.ForTenant(tenantId)

	ctx, span := telemetry.NewSpan(ctx, "list-failed-workflow-runs-by-finished-at-olap")
	defer span.End()

	rows, err := r.queries.ListFailedWorkflowRunsByFinishedAt(ctx, readDB, sqlcv1.ListFailedWorkflowRunsByFinishedAtParams{
		Tenantid: tenantId,
		Lower:    sqlchelpers.TimestamptzFromTime(finishedAfter),
		Upper:    sqlchelpers.TimestamptzFromTime(finishedThrough),
		Rowlimit: int32(limit), // nolint: gosec
	})

	if err != nil {
		return nil, err
	}

	runIds := make([]*sqlcv1.FetchWorkflowRunIdsRow, 0, len(rows))

	for _, row := range rows {
		runIds = append(runIds, &sqlcv1.FetchWorkflowRunIdsRow{
			ID:         row.ID,
			InsertedAt: row.InsertedAt,
			Kind:       row.Kind,
			ExternalID: row.ExternalID,
		})
	}

	return r.populateWorkflowRuns(ctx, readDB, tenantId, runIds, false)
}

func (r *OLAPRepositoryImpl) populateWorkflowRuns(ctx context.Context, readDB sqlcv1.DBTX, tenantId uuid.UUID, workflowRunIds []*sqlcv1.FetchWorkflowRunIdsRow, includePayloads bool) ([]*WorkflowRunData, error) {
	runIdsWithDAGs := make([]int64, 0)
	runInsertedAtsWithDAGs := make([]pgtype.Timestamptz, 0)
	taskIdsInsertedAts := make([]IdInsertedAt, 0, len(workflowRunIds))
	retrievePayloadOpts := make([]ReadOLAPPayloadOpts, 0)

	for _, row := range workflowRunIds {
		if row.Kind == enums.V1RunKindDAG {
			runIdsWithDAGs = append(runIdsWithDAGs, row.ID)
			runInsertedAtsWithDAGs = append(runInsertedAtsWithDAGs, row.InsertedAt)
		} else {
			taskIdsInsertedAts = append(taskIdsInsertedAts, IdInsertedAt{
				ID:                   row.ID,
				InsertedAtUnixMicros: row.InsertedAt.Time.UnixMicro(),
			})
		}
	}

	runInsertedAtBounds := sqlchelpers.PartitionPruningTimeBounds(runInsertedAtsWithDAGs)

	populatedDAGs, err := r.queries.PopulateDAGMetadata(ctx, readDB, sqlcv1.PopulateDAGMetadataParams{
		Ids:             runIdsWithDAGs,
		Insertedats:     runInsertedAtsWithDAGs,
		Mininsertedat:   runInsertedAtBounds.Min,
		Maxinsertedat:   runInsertedAtBounds.Max,
		Tenantid:        tenantId,
		Includepayloads: includePayloads,
	})

	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	dagsToPopulated := make(map[uuid.UUID]*sqlcv1.PopulateDAGMetadataRow)

	for _, dag := range populatedDAGs {
		dagsToPopulated[dag.ExternalID] = dag
		retrievePayloadOpts = append(retrievePayloadOpts, ReadOLAPPayloadOpts{
			ExternalId:         dag.ExternalID,
			InsertedAt:         dag.InsertedAt,
			PayloadReferenceId: dag.PayloadReferenceID,
			Kind:               PayloadKindDAGInput,
		})

		if dag.OutputEventExternalID != nil {
			retrievePayloadOpts = append(retrievePayloadOpts, ReadOLAPPayloadOpts{
				ExternalId:         *dag.OutputEventExternalID,
				InsertedAt:         dag.OutputEventInsertedAt,
				PayloadReferenceId: dag.OutputEventPayloadReferenceID,
				Kind:               PayloadKindTaskOutput,
			})
		}
	}

	tasksToPopulated := make(map[uuid.UUID]*sqlcv1.PopulateTaskRunDataRow)

	populatedTasks, err := r.populateTaskRunData(ctx, readDB, tenantId, taskIdsInsertedAts, includePayloads)

	if err != nil {
		return nil, err
	}

	for _, task := range populatedTasks {
		tasksToPopulated[task.ExternalID] = task
		retrievePayloadOpts = append(retrievePayloadOpts, taskRunPayloadReadOpts(task)...)
	}

	externalIdToPayload := make(map[uuid.UUID][]byte)

	if includePayloads {
		externalIdToPayload, err = r.readPayloads(ctx, tenantId, retrievePayloadOpts...)

		if err != nil {
			return nil, err
		}
	}

	res := make([]*WorkflowRunData, 0)

	for _, row := range workflowRunIds {
		if row.Kind == enums.V1RunKindDAG {
			dag, ok := dagsToPopulated[row.ExternalID]

			if !ok {
				r.l.Error().Ctx(ctx).Msgf("could not find dag with external id %s", row.ExternalID.String())
				continue
			}

			var outputPayload []byte
			var exists bool

			if dag.OutputEventExternalID != nil {
				outputPayload, exists = externalIdToPayload[*dag.OutputEventExternalID]

				if !exists {
					outputPayload = dag.Output
				}
			} else {
				outputPayload = dag.Output
			}

			inputPayload, exists := externalIdToPayload[dag.ExternalID]
			if !exists {
				inputPayload = dag.Input
			}

			retryCount := int(dag.RetryCount)

			var idempotencyKey *string
			if dag.IdempotencyKey.Valid {
				idempotencyKey = &dag.IdempotencyKey.String
			}

			res = append(res, &WorkflowRunData{
				TenantID:             dag.TenantID,
				InsertedAt:           dag.InsertedAt,
				ExternalID:           dag.ExternalID,
				WorkflowID:           dag.WorkflowID,
				DisplayName:          dag.DisplayName,
				ReadableStatus:       dag.ReadableStatus,
				AdditionalMetadata:   dag.AdditionalMetadata,
				CreatedAt:            dag.CreatedAt,
				StartedAt:            dag.StartedAt,
				FinishedAt:           dag.FinishedAt,
				ErrorMessage:         dag.ErrorMessage.String,
				Kind:                 enums.V1RunKindDAG,
				WorkflowVersionId:    dag.WorkflowVersionID,
				Output:               outputPayload,
				Input:                inputPayload,
				ParentTaskExternalId: dag.ParentTaskExternalID,
				RetryCount:           &retryCount,
				ID:                   dag.DagID,
				IdempotencyKey:       idempotencyKey,
			})
		} else {
			task, ok := tasksToPopulated[row.ExternalID]

			if !ok {
				r.l.Error().Ctx(ctx).Msgf("could not find task with external id %s", row.ExternalID.String())
				continue
			}

			res = append(res, r.taskToWorkflowRunData(ctx, task, externalIdToPayload, includePayloads))
		}
	}

	return res, nil
}

func (r *OLAPRepositoryImpl) taskToWorkflowRunData(ctx context.Context, task *sqlcv1.PopulateTaskRunDataRow, payloads map[uuid.UUID][]byte, includePayloads bool) *WorkflowRunData {
	var idempotencyKey *string
	if task.IdempotencyKey.Valid {
		idempotencyKey = &task.IdempotencyKey.String
	}

	var outputPayload []byte
	var exists bool

	if task.OutputEventExternalID != nil {
		outputPayload, exists = payloads[*task.OutputEventExternalID]
		if !exists {
			outputPayload = task.Output
		}
	} else {
		outputPayload = task.Output
	}

	inputPayload, exists := payloads[task.ExternalID]
	if !exists {
		inputPayload = task.Input
	}

	retryCount := int(task.RetryCount)

	return &WorkflowRunData{
		TenantID:             task.TenantID,
		InsertedAt:           task.InsertedAt,
		ExternalID:           task.ExternalID,
		WorkflowID:           task.WorkflowID,
		WorkflowVersionId:    task.WorkflowVersionID,
		DisplayName:          task.DisplayName,
		ReadableStatus:       task.Status,
		AdditionalMetadata:   task.AdditionalMetadata,
		CreatedAt:            task.InsertedAt,
		StartedAt:            task.StartedAt,
		FinishedAt:           task.FinishedAt,
		ErrorMessage:         task.ErrorMessage.String,
		Kind:                 enums.V1RunKindTASK,
		TaskExternalId:       &task.ExternalID,
		TaskId:               &task.ID,
		TaskInsertedAt:       &task.InsertedAt,
		Output:               outputPayload,
		Input:                inputPayload,
		StepId:               &task.StepID,
		RetryCount:           &retryCount,
		ParentTaskExternalId: task.ParentTaskExternalID,
		ID:                   task.ID,
		IdempotencyKey:       idempotencyKey,
	}
}

func (r *OLAPRepositoryImpl) ListWorkflowRunExternalIds(ctx context.Context, tenantId uuid.UUID, opts ListWorkflowRunOpts) ([]uuid.UUID, error) {
	readDB := r.readPool.ForTenant(tenantId)

	ctx, span := telemetry.NewSpan(ctx, "list-workflow-run-external-ids-olap")
	defer span.End()

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, readDB, r.l)

	if err != nil {
		return nil, err
	}

	defer rollback()

	params := sqlcv1.ListWorkflowRunExternalIdsParams{
		Tenantid: tenantId,
		Since:    sqlchelpers.TimestamptzFromTime(opts.CreatedAfter),
	}

	statuses := make([]string, 0)

	for _, status := range opts.Statuses {
		statuses = append(statuses, string(status))
	}

	if len(statuses) == 0 {
		statuses = []string{
			string(enums.V1ReadableStatusOlapQUEUED),
			string(enums.V1ReadableStatusOlapRUNNING),
			string(enums.V1ReadableStatusOlapCOMPLETED),
			string(enums.V1ReadableStatusOlapCANCELLED),
			string(enums.V1ReadableStatusOlapFAILED),
		}
	}

	params.Statuses = statuses

	if len(opts.WorkflowIds) > 0 {
		workflowIdParams := make([]uuid.UUID, 0)

		workflowIdParams = append(workflowIdParams, opts.WorkflowIds...)

		params.WorkflowIds = workflowIdParams
	}

	until := opts.FinishedBefore

	if until != nil {
		params.Until = sqlchelpers.TimestamptzFromTime(*until)
	}

	for key, value := range opts.AdditionalMetadata {
		params.AdditionalMetaKeys = append(params.AdditionalMetaKeys, key)
		params.AdditionalMetaValues = append(params.AdditionalMetaValues, value.(string))
	}

	externalIds, err := r.queries.ListWorkflowRunExternalIds(ctx, tx, params)

	if err != nil {
		return nil, err
	}

	if err := commit(ctx); err != nil {
		return nil, err
	}

	return externalIds, nil
}

func (r *OLAPRepositoryImpl) ListTaskRunEvents(ctx context.Context, tenantId uuid.UUID, taskId int64, taskInsertedAt pgtype.Timestamptz, limit *int64, offset *int64) ([]*sqlcv1.ListTaskEventsRow, error) {
	readDB := r.readPool.ForTenant(tenantId)

	args := sqlcv1.ListTaskEventsParams{
		Tenantid:       tenantId,
		Taskid:         taskId,
		Taskinsertedat: taskInsertedAt,
	}
	if limit != nil {
		args.Eventlimit = *limit
	}
	if offset != nil {
		args.Eventoffset = *offset
	}
	rows, err := r.queries.ListTaskEvents(ctx, readDB, args)

	if err != nil {
		return nil, err
	}

	return rows, nil
}

const maxTaskEventsPerWorkflowRun = 1000

func (r *OLAPRepositoryImpl) ListTaskRunEventsByWorkflowRunId(ctx context.Context, tenantId uuid.UUID, workflowRunId uuid.UUID, includeOrchestratorEvents bool) ([]*TaskEventWithPayloads, error) {
	readDB := r.readPool.ForTenant(tenantId)

	rows, err := r.queries.ListTaskEventsForWorkflowRun(ctx, readDB, sqlcv1.ListTaskEventsForWorkflowRunParams{
		Tenantid:                  tenantId,
		Workflowrunid:             workflowRunId,
		IncludeOrchestratorEvents: &includeOrchestratorEvents,
		Eventlimit:                maxTaskEventsPerWorkflowRun,
	})

	if err != nil {
		return nil, err
	}

	retrievePayloadOpts := make([]ReadOLAPPayloadOpts, len(rows))

	for i, row := range rows {
		retrievePayloadOpts[i] = ReadOLAPPayloadOpts{
			ExternalId:         row.EventExternalID,
			InsertedAt:         row.EventTimestamp,
			PayloadReferenceId: row.PayloadReferenceID,
			Kind:               PayloadKindTaskOutput,
		}
	}

	payloads, err := r.readPayloads(ctx, tenantId, retrievePayloadOpts...)

	if err != nil {
		return nil, err
	}

	taskEventWithPayloads := make([]*TaskEventWithPayloads, 0, len(rows))

	for _, row := range rows {
		payload, exists := payloads[row.EventExternalID]
		if !exists {
			payload = row.Output
		}

		taskEventWithPayloads = append(taskEventWithPayloads, &TaskEventWithPayloads{
			row,
			payload,
		})
	}

	return taskEventWithPayloads, nil
}

func (r *OLAPRepositoryImpl) ReadTaskRunMetrics(ctx context.Context, tenantId uuid.UUID, opts ReadTaskRunMetricsOpts) ([]TaskRunMetric, error) {
	readDB := r.readPool.ForTenant(tenantId)

	var workflowIds []uuid.UUID

	if len(opts.WorkflowIds) > 0 {
		workflowIds = make([]uuid.UUID, 0)

		workflowIds = append(workflowIds, opts.WorkflowIds...)
	}

	aggregatesCompleteFrom, err := r.aggregatesCompleteFrom(ctx, readDB)

	if err != nil {
		return nil, fmt.Errorf("could not read when the OLAP aggregates became complete: %w", err)
	}

	params := sqlcv1.GetTenantStatusMetricsParams{
		Tenantid:               tenantId,
		Createdafter:           sqlchelpers.TimestamptzFromTime(roundDownToMinute(opts.CreatedAfter)),
		WorkflowIds:            workflowIds,
		Aggregatescompletefrom: aggregatesCompleteFrom,
	}

	if opts.CreatedBefore != nil {
		params.CreatedBefore = sqlchelpers.TimestamptzFromTime(roundUpToMinute(*opts.CreatedBefore))
	}

	res, err := r.queries.GetTenantStatusMetrics(ctx, readDB, params)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return []TaskRunMetric{}, nil
		}

		return nil, err
	}

	runningCount := uint64(res.TotalRunning) // nolint: gosec
	evictedCount := uint64(res.TotalEvicted) // nolint: gosec

	metrics := []TaskRunMetric{
		{
			Status: "QUEUED",
			Count:  uint64(res.TotalQueued), // nolint: gosec
		},
		{
			Status:        "RUNNING",
			Count:         runningCount + evictedCount,
			EvictedCount:  evictedCount,
			OnWorkerCount: runningCount,
		},
		{
			Status: "COMPLETED",
			Count:  uint64(res.TotalCompleted), // nolint: gosec
		},
		{
			Status: "CANCELLED",
			Count:  uint64(res.TotalCancelled), // nolint: gosec
		},
		{
			Status: "FAILED",
			Count:  uint64(res.TotalFailed), // nolint: gosec
		},
	}

	return metrics, nil
}

func (r *OLAPRepositoryImpl) saveEventsToCache(events []sqlcv1.CreateTaskEventsOLAPParams) {
	for _, event := range events {
		key := getCacheKey(event)
		r.eventCache.Add(key, true)
	}
}

func getCacheKey(event sqlcv1.CreateTaskEventsOLAPParams) string {
	return fmt.Sprintf("%d-%s-%d-%d", event.TaskID, event.EventType, event.RetryCount, event.DurableInvocationCount)
}

func (r *OLAPRepositoryImpl) prepareStatusUpdateBatch(ctx context.Context, tenantId uuid.UUID, events []sqlcv1.CreateTaskEventsOLAPParams) sqlcv1.UpdateTaskStatusesFromMQParams {
	type statusRetryCountWorkerIdTuple struct {
		Status     enums.V1ReadableStatusOlap
		RetryCount int32
		WorkerId   *uuid.UUID
	}

	taskIdInsertedAtToMeta := make(map[IdInsertedAt]statusRetryCountWorkerIdTuple)

	for _, event := range events {
		statusAndRetryCount, seen := taskIdInsertedAtToMeta[IdInsertedAt{
			ID:                   event.TaskID,
			InsertedAtUnixMicros: event.TaskInsertedAt.Time.UnixMicro(),
		}]

		if !seen || event.RetryCount > statusAndRetryCount.RetryCount || (event.RetryCount == statusAndRetryCount.RetryCount && compareStatuses(event.ReadableStatus, statusAndRetryCount.Status)) {
			taskIdInsertedAtToMeta[IdInsertedAt{
				ID:                   event.TaskID,
				InsertedAtUnixMicros: event.TaskInsertedAt.Time.UnixMicro(),
			}] = statusRetryCountWorkerIdTuple{
				Status:     event.ReadableStatus,
				RetryCount: event.RetryCount,
				WorkerId:   event.WorkerID,
			}
		}
	}

	tenantIds := make([]uuid.UUID, 0)
	taskIds := make([]int64, 0)
	taskInsertedAts := make([]pgtype.Timestamptz, 0)
	statuses := make([]enums.V1ReadableStatusOlap, 0)
	workerIds := make([]uuid.UUID, 0)
	retryCounts := make([]int32, 0)

	for idInsertedAt, meta := range taskIdInsertedAtToMeta {
		tenantIds = append(tenantIds, tenantId)
		taskIds = append(taskIds, idInsertedAt.ID)
		taskInsertedAts = append(taskInsertedAts, sqlchelpers.TimestamptzFromUnixMicros(idInsertedAt.InsertedAtUnixMicros))
		statuses = append(statuses, meta.Status)
		retryCounts = append(retryCounts, meta.RetryCount)

		if meta.WorkerId != nil {
			workerIds = append(workerIds, *meta.WorkerId)
		} else {
			workerIds = append(workerIds, uuid.Nil)
		}
	}

	return sqlcv1.UpdateTaskStatusesFromMQParams{
		Tenantids:       tenantIds,
		Taskids:         taskIds,
		Taskinsertedats: taskInsertedAts,
		Statuses:        statuses,
		Workerids:       workerIds,
		Retrycounts:     retryCounts,
		Mininsertedat:   sqlchelpers.MinTimestamptz(taskInsertedAts),
	}
}

func (r *OLAPRepositoryImpl) prepareDAGStatusUpdateBatch(taskRows []*sqlcv1.UpdateTaskStatusesFromMQRow) sqlcv1.UpdateDAGStatusesFromMQParams {
	seen := make(map[IdInsertedAt]struct{})
	tenantIds := make([]uuid.UUID, 0)
	dagIds := make([]int64, 0)
	dagInsertedAts := make([]pgtype.Timestamptz, 0)

	for _, row := range taskRows {
		if !row.DagID.Valid {
			continue
		}

		key := IdInsertedAt{ID: row.DagID.Int64, InsertedAtUnixMicros: row.DagInsertedAt.Time.UnixMicro()}

		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			tenantIds = append(tenantIds, row.TenantID)
			dagIds = append(dagIds, row.DagID.Int64)
			dagInsertedAts = append(dagInsertedAts, row.DagInsertedAt)
		}
	}

	return sqlcv1.UpdateDAGStatusesFromMQParams{
		Tenantids:        tenantIds,
		Dagids:           dagIds,
		Daginsertedats:   dagInsertedAts,
		Mindaginsertedat: sqlchelpers.MinTimestamptz(dagInsertedAts),
	}
}

func (r *OLAPRepositoryImpl) prepareDAGStatusUpdateBatchFromStatusRows(taskRows []UpdateTaskStatusRow) sqlcv1.UpdateDAGStatusesFromMQParams {
	seen := make(map[IdInsertedAt]struct{})
	tenantIds := make([]uuid.UUID, 0)
	dagIds := make([]int64, 0)
	dagInsertedAts := make([]pgtype.Timestamptz, 0)

	for _, row := range taskRows {
		if !row.DagID.Valid {
			continue
		}

		key := IdInsertedAt{ID: row.DagID.Int64, InsertedAtUnixMicros: row.DagInsertedAt.Time.UnixMicro()}

		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			tenantIds = append(tenantIds, row.TenantId)
			dagIds = append(dagIds, row.DagID.Int64)
			dagInsertedAts = append(dagInsertedAts, row.DagInsertedAt)
		}
	}

	return sqlcv1.UpdateDAGStatusesFromMQParams{
		Tenantids:        tenantIds,
		Dagids:           dagIds,
		Daginsertedats:   dagInsertedAts,
		Mindaginsertedat: sqlchelpers.MinTimestamptz(dagInsertedAts),
	}
}

// initialStateToReadableStatus maps a task's initial state to the OLAP readable status its row is
// initially written with. A task created directly in a terminal state (skipped, cancelled, failed)
// never runs, so writing QUEUED and relying on a separate status event to correct it would leave
// the row's truth dependent on cross-message ordering; instead the insert carries the real status.
func initialStateToReadableStatus(initialState sqlcv1.V1TaskInitialState) enums.V1ReadableStatusOlap {
	switch initialState {
	case sqlcv1.V1TaskInitialStateFAILED:
		return enums.V1ReadableStatusOlapFAILED
	case sqlcv1.V1TaskInitialStateCANCELLED:
		return enums.V1ReadableStatusOlapCANCELLED
	case sqlcv1.V1TaskInitialStateSKIPPED:
		return enums.V1ReadableStatusOlapCOMPLETED
	case sqlcv1.V1TaskInitialStateQUEUED:
		return enums.V1ReadableStatusOlapQUEUED
	default:
		return enums.V1ReadableStatusOlapQUEUED
	}
}

func workflowRunAdvisoryInt(id uuid.UUID) int64 {
	hasher := fnv.New64a()
	hasher.Write(id[:])
	return int64(hasher.Sum64()) // nolint: gosec
}

func (r *OLAPRepositoryImpl) tryAcquireAdvisoryLocksForWorkflowRuns(ctx context.Context, tx pgx.Tx, workflowRunIds []uuid.UUID) (locksNotAcquired map[uuid.UUID]struct{}, err error) {
	keyToWorkflowRunId := make(map[int64]uuid.UUID, len(workflowRunIds))
	seen := make(map[uuid.UUID]struct{}, len(workflowRunIds))
	keys := make([]int64, 0, len(workflowRunIds))

	for _, id := range workflowRunIds {
		if _, ok := seen[id]; ok {
			continue
		}

		seen[id] = struct{}{}
		key := workflowRunAdvisoryInt(id)
		keys = append(keys, key)
		keyToWorkflowRunId[key] = id
	}

	slices.Sort(keys)

	locksNotAcquired = make(map[uuid.UUID]struct{})

	lockResults, err := r.queries.TryAdvisoryLockMany(ctx, tx, keys)

	if err != nil {
		return nil, fmt.Errorf("error trying advisory lock for workflow run: %w", err)
	}

	for _, lock := range lockResults {
		if !lock.Acquired {
			workflowRunId, ok := keyToWorkflowRunId[lock.Key]

			if !ok {
				r.l.Error().Ctx(ctx).Msgf("could not find workflow run id for advisory lock key %d", lock.Key)
				continue
			}

			locksNotAcquired[workflowRunId] = struct{}{}
		}
	}

	return locksNotAcquired, nil
}

func (r *OLAPRepositoryImpl) writeTaskEventBatch(ctx context.Context, tenantId uuid.UUID, events []sqlcv1.CreateTaskEventsOLAPParams, eventExternalIdToWorkflowRunId map[uuid.UUID]uuid.UUID, retriedEventIds map[uuid.UUID]struct{}, orchestratorUpdates []OrchestratorDAGStatusUpdateOpt, operatorRunIds map[uuid.UUID]struct{}) (*StatusUpdateResult, map[uuid.UUID]struct{}, error) {
	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, r.pool.ForTenant(tenantId), r.l)
	if err != nil {
		return nil, nil, err
	}
	defer rollback()

	workflowRunIds := make([]uuid.UUID, 0, len(events))

	for _, workflowRunId := range eventExternalIdToWorkflowRunId {
		if _, isOperatorRun := operatorRunIds[workflowRunId]; isOperatorRun {
			continue
		}

		workflowRunIds = append(workflowRunIds, workflowRunId)
	}

	workflowRunIdsOfLocksNotAcquired, err := r.tryAcquireAdvisoryLocksForWorkflowRuns(ctx, tx, workflowRunIds)
	if err != nil {
		return nil, nil, err
	}

	eventsToWrite := make([]sqlcv1.CreateTaskEventsOLAPParams, 0)
	eventsForStatusUpdate := make([]sqlcv1.CreateTaskEventsOLAPParams, 0, len(events))
	payloadsToWrite := make([]StoreOLAPPayloadOpts, 0)
	oldestRetainedPartitionStart := r.oldestRetainedPartitionStart()

	for _, event := range events {
		workflowRunId, ok := eventExternalIdToWorkflowRunId[event.ExternalID]

		if !ok {
			r.l.Error().Ctx(ctx).Msgf("could not find workflow run id for event with external id %s", event.ExternalID)
			continue
		}

		if _, notAcquired := workflowRunIdsOfLocksNotAcquired[workflowRunId]; notAcquired {
			continue
		}

		key := getCacheKey(event)
		output := event.Output

		isTaskPartitionDropped := event.TaskInsertedAt.Time.Before(oldestRetainedPartitionStart)

		if _, ok := r.eventCache.Get(key); !ok && !isTaskPartitionDropped {
			if event.Output != nil || event.PayloadReferenceID != nil {
				event.Output = []byte("{}")
			}

			eventsToWrite = append(eventsToWrite, event)
		}

		// a retried attempt's failure must not make the task, or its DAG, terminal
		if _, retried := retriedEventIds[event.ExternalID]; !retried {
			eventsForStatusUpdate = append(eventsForStatusUpdate, event)
		}

		if event.PayloadReferenceID != nil {
			continue
		}

		dummyInsertedAt := time.Now().Add(time.Duration(rand.Intn(2*300+1)-300) * time.Millisecond) // #nosec G404 -- non-cryptographic jitter, not security-sensitive

		payloadsToWrite = append(payloadsToWrite, StoreOLAPPayloadOpts{
			ExternalId: event.ExternalID,
			InsertedAt: sqlchelpers.TimestamptzFromTime(dummyInsertedAt),
			Payload:    NewPayload[TaskOutputShape](output),
		})
	}

	if len(eventsToWrite) == 0 && len(eventsForStatusUpdate) == 0 && len(orchestratorUpdates) == 0 {
		return nil, workflowRunIdsOfLocksNotAcquired, nil
	}

	if len(eventsToWrite) > 0 {
		_, err = r.queries.CreateTaskEventsOLAP(ctx, tx, eventsToWrite)
		if err != nil {
			return nil, nil, err
		}
	}

	result := &StatusUpdateResult{}

	var taskRows []*sqlcv1.UpdateTaskStatusesFromMQRow

	if len(eventsForStatusUpdate) > 0 {
		statusUpdates := r.prepareStatusUpdateBatch(ctx, tenantId, eventsForStatusUpdate)

		taskRows, err = r.queries.UpdateTaskStatusesFromMQ(ctx, tx, statusUpdates)
		if err != nil {
			return nil, nil, err
		}
	}

	for _, row := range taskRows {
		if !row.WasUpdated {
			continue
		}

		result.TaskRows = append(result.TaskRows, UpdateTaskStatusRow{
			TenantId:       row.TenantID,
			TaskId:         row.TaskID,
			TaskInsertedAt: row.TaskInsertedAt,
			ReadableStatus: row.ReadableStatus,
			ExternalId:     row.ExternalID,
			WorkflowId:     row.WorkflowID,
			IsDAGTask:      row.IsDagTask,
		})
	}

	dagStatusUpdates := r.prepareDAGStatusUpdateBatch(taskRows)

	var dagRows []*sqlcv1.UpdateDAGStatusesFromMQRow

	if len(dagStatusUpdates.Dagids) > 0 {
		dagRows, err = r.queries.UpdateDAGStatusesFromMQ(ctx, tx, dagStatusUpdates)
		if err != nil {
			return nil, nil, err
		}

		for _, row := range dagRows {
			// note: don't need to check an updated flag here because the dag update
			// query only returns updated rows
			result.DAGRows = append(result.DAGRows, UpdateDAGStatusRow{
				TenantId:       row.TenantID,
				DagId:          row.DagID,
				DagInsertedAt:  row.DagInsertedAt,
				ReadableStatus: row.ReadableStatus,
				ExternalId:     row.ExternalID,
				WorkflowId:     row.WorkflowID,
			})
		}
	}

	// same transaction as the events, so an outcome can't be consumed and then dropped on failure
	orchestratorDAGRows, err := r.applyOrchestratorEventsToDAGs(ctx, tx, tenantId, orchestratorUpdates)

	if err != nil {
		return nil, nil, err
	}

	result.DAGRows = append(result.DAGRows, orchestratorDAGRows...)

	if len(payloadsToWrite) > 0 {
		err = r.PutPayloads(ctx, tx, tenantId, payloadsToWrite...)
		if err != nil {
			return nil, nil, err
		}
	}

	if err := commit(ctx); err != nil {
		return nil, nil, err
	}

	r.saveEventsToCache(eventsToWrite)

	return result, workflowRunIdsOfLocksNotAcquired, nil
}

func (r *OLAPRepositoryImpl) UpdateTaskStatuses(ctx context.Context, tenantIds []uuid.UUID) (bool, []UpdateTaskStatusRow, error) {
	ctx, span := telemetry.NewSpan(ctx, "olap_repository.update_task_statuses")
	defer span.End()

	// each partition gets its own goroutine
	eg := &errgroup.Group{}
	mu := sync.Mutex{}
	rows := make([]UpdateTaskStatusRow, 0)
	batchSizeLimit := r.statusUpdateBatchSizeLimits.Task

	// if any of the partitions are saturated, we return true
	isSaturated := false

	for i := range NUM_PARTITIONS {
		partitionNumber := i

		innerCtx, innerSpan := telemetry.NewSpan(ctx, "olap_repository.update_task_statuses.partition")
		defer innerSpan.End()

		innerSpan.SetAttributes(
			attribute.Int("olap_repository.update_task_statuses.partition.number", partitionNumber),
		)

		eg.Go(func() error {
			ctx := innerCtx
			tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, r.pool.ForShared(), r.l)

			if err != nil {
				return err
			}

			defer rollback()

			insertedAtBounds, err := r.queries.FindInsertedAtBoundsForTaskStatusUpdates(ctx, tx, sqlcv1.FindInsertedAtBoundsForTaskStatusUpdatesParams{
				Partitionnumber: int32(partitionNumber), // nolint: gosec
				Tenantids:       tenantIds,
				Eventlimit:      batchSizeLimit,
			})

			if err != nil {
				return fmt.Errorf("failed to find inserted at bounds for task status updates: %w", err)
			}

			prunableInsertedAtBounds := prunableTimeBounds(insertedAtBounds.MinInsertedAt, insertedAtBounds.MaxInsertedAt)

			statusUpdateRes, err := r.queries.UpdateTaskStatuses(ctx, tx, sqlcv1.UpdateTaskStatusesParams{
				Partitionnumber: int32(partitionNumber), // nolint: gosec
				Tenantids:       tenantIds,
				Eventlimit:      batchSizeLimit,
				Mininsertedat:   prunableInsertedAtBounds.Min,
				Maxinsertedat:   prunableInsertedAtBounds.Max,
			})

			if err != nil {
				return err
			}

			if err := commit(ctx); err != nil {
				return err
			}

			mu.Lock()
			defer mu.Unlock()

			eventCount := 0

			for _, row := range statusUpdateRes {
				if row.Count > 0 {
					// not a bug: the total count is actually attached to each row
					eventCount = int(row.Count)
				}

				latestWorkerId := uuid.Nil
				if row.LatestWorkerID != nil {
					latestWorkerId = *row.LatestWorkerID
				}

				rows = append(rows, UpdateTaskStatusRow{
					TenantId:       row.TenantID,
					TaskId:         row.ID,
					TaskInsertedAt: row.InsertedAt,
					ReadableStatus: row.ReadableStatus,
					ExternalId:     row.ExternalID,
					LatestWorkerId: latestWorkerId,
					WorkflowId:     row.WorkflowID,
					IsDAGTask:      row.IsDagTask,
				})
			}

			// not super precise, but good enough to know whether to iterate
			isSaturated = isSaturated || eventCount > int(batchSizeLimit)

			innerSpan.SetAttributes(
				attribute.Int("olap_repository.update_task_statuses.partition.events_processed", eventCount),
				attribute.Bool("olap_repository.update_task_statuses.partition.is_saturated", eventCount > int(batchSizeLimit)),
			)

			return nil
		})
	}

	if err := eg.Wait(); err != nil {
		return false, nil, err
	}

	span.SetAttributes(
		attribute.Bool("olap_repository.update_task_statuses.is_saturated", isSaturated),
	)

	return isSaturated, rows, nil
}

func compareStatuses(status1, status2 enums.V1ReadableStatusOlap) bool {
	ordering := map[enums.V1ReadableStatusOlap]int{
		enums.V1ReadableStatusOlapQUEUED:    1,
		enums.V1ReadableStatusOlapRUNNING:   2,
		enums.V1ReadableStatusOlapEVICTED:   3,
		enums.V1ReadableStatusOlapCANCELLED: 4,
		enums.V1ReadableStatusOlapFAILED:    5,
		enums.V1ReadableStatusOlapCOMPLETED: 6,
	}

	left, leftOk := ordering[status1]
	right, rightOk := ordering[status2]

	if !leftOk || !rightOk {
		return false
	}

	return left > right
}

func (r *OLAPRepositoryImpl) UpdateDAGStatuses(ctx context.Context, tenantIds []uuid.UUID) (bool, []UpdateDAGStatusRow, error) {
	ctx, span := telemetry.NewSpan(ctx, "olap_repository.update_dag_statuses")
	defer span.End()

	// each partition gets its own goroutine
	eg := &errgroup.Group{}
	mu := sync.Mutex{}
	rows := make([]UpdateDAGStatusRow, 0)

	// if any of the partitions are saturated, we return true
	isSaturated := false

	batchSizeLimit := r.statusUpdateBatchSizeLimits.DAG

	for i := 0; i < NUM_PARTITIONS; i++ {
		partitionNumber := i

		innerCtx, innerSpan := telemetry.NewSpan(ctx, "olap_repository.update_dag_statuses.partition")
		defer innerSpan.End()

		innerSpan.SetAttributes(
			attribute.Int("olap_repository.update_dag_statuses.partition.number", partitionNumber),
		)

		eg.Go(func() error {
			ctx := innerCtx
			tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, r.pool.ForShared(), r.l)

			if err != nil {
				return fmt.Errorf("failed to prepare transaction: %w", err)
			}

			defer rollback()

			insertedAtBounds, err := r.queries.FindInsertedAtBoundsForDAGStatusUpdates(ctx, tx, sqlcv1.FindInsertedAtBoundsForDAGStatusUpdatesParams{
				Partitionnumber: int32(partitionNumber), // nolint: gosec
				Tenantids:       tenantIds,
				Eventlimit:      batchSizeLimit,
			})

			if err != nil {
				return fmt.Errorf("failed to find inserted at bounds for DAG status updates: %w", err)
			}

			prunableInsertedAtBounds := prunableTimeBounds(insertedAtBounds.MinInsertedAt, insertedAtBounds.MaxInsertedAt)

			statusUpdateRes, err := r.queries.UpdateDAGStatuses(ctx, tx, sqlcv1.UpdateDAGStatusesParams{
				Partitionnumber: int32(partitionNumber), // nolint: gosec
				Tenantids:       tenantIds,
				Eventlimit:      batchSizeLimit,
				Mininsertedat:   prunableInsertedAtBounds.Min,
				Maxinsertedat:   prunableInsertedAtBounds.Max,
			})

			if err != nil {
				return fmt.Errorf("failed to update DAG statuses: %w", err)
			}

			if err := commit(ctx); err != nil {
				return fmt.Errorf("failed to commit transaction: %w", err)
			}

			mu.Lock()
			defer mu.Unlock()

			eventCount := 0

			for _, row := range statusUpdateRes {
				if row.Count > 0 {
					// not a bug: the total count is actually attached to each row
					eventCount = int(row.Count)
				}

				rows = append(rows, UpdateDAGStatusRow{
					TenantId:       row.TenantID,
					DagId:          row.ID,
					DagInsertedAt:  row.InsertedAt,
					ReadableStatus: row.ReadableStatus,
					ExternalId:     row.ExternalID,
					WorkflowId:     row.WorkflowID,
				})
			}

			// not super precise, but good enough to know whether to iterate
			isSaturated = isSaturated || eventCount > int(batchSizeLimit)

			innerSpan.SetAttributes(
				attribute.Int("olap_repository.update_dag_statuses.partition.events_processed", eventCount),
				attribute.Bool("olap_repository.update_dag_statuses.partition.is_saturated", eventCount > int(batchSizeLimit)),
			)

			return nil
		})
	}

	if err := eg.Wait(); err != nil {
		return false, nil, fmt.Errorf("failed to wait for status update goroutines: %w", err)
	}

	span.SetAttributes(
		attribute.Bool("olap_repository.update_dag_statuses.is_saturated", isSaturated),
	)

	return isSaturated, rows, nil
}

func (r *OLAPRepositoryImpl) writeTaskBatch(ctx context.Context, tenantId uuid.UUID, tasks []*V1TaskWithPayload) (*StatusUpdateResult, map[uuid.UUID]struct{}, error) {
	db := r.pool.ForTenant(tenantId)

	workflowRunIds := make([]uuid.UUID, 0, len(tasks))
	for _, task := range tasks {
		if task.IsOperatorRun {
			// we don't need to acquire any locks for workflow runs (and their tasks)
			// that are part of an operator-orchestrated DAG
			continue
		}

		workflowRunIds = append(workflowRunIds, task.WorkflowRunID)
	}

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, db, r.l)
	if err != nil {
		return nil, nil, err
	}
	defer rollback()

	workflowRunIdsOfLocksNotAcquired, err := r.tryAcquireAdvisoryLocksForWorkflowRuns(ctx, tx, workflowRunIds)
	if err != nil {
		return nil, nil, err
	}

	params := sqlcv1.CreateTasksOLAPParams{}
	inputCopiesToStore := make([]StoreOLAPPayloadOpts, 0)

	var initiallyWrittenAsTerminalRows []UpdateTaskStatusRow
	cutoff := r.oldestRetainedPartitionStart()
	skipped := 0

	for _, task := range tasks {
		if _, notAcquired := workflowRunIdsOfLocksNotAcquired[task.WorkflowRunID]; notAcquired {
			continue
		}

		if task.InsertedAt.Time.Before(cutoff) || (task.DagID.Valid && task.DagInsertedAt.Time.Before(cutoff)) {
			skipped++
			continue
		}

		if len(task.Payload) > 0 {
			inputCopiesToStore = append(inputCopiesToStore, StoreOLAPPayloadOpts{
				ExternalId: task.ExternalID,
				InsertedAt: task.InsertedAt,
				Payload:    NewPayload[TaskInputShape](task.Payload),
			})
		}

		params.Tenantids = append(params.Tenantids, task.TenantID)
		params.Ids = append(params.Ids, task.ID)
		params.Insertedats = append(params.Insertedats, task.InsertedAt)
		params.Queues = append(params.Queues, task.Queue)
		params.Actionids = append(params.Actionids, task.ActionID)
		params.Stepids = append(params.Stepids, task.StepID)
		params.Workflowids = append(params.Workflowids, task.WorkflowID)
		params.Workflowversionids = append(params.Workflowversionids, task.WorkflowVersionID)
		params.Scheduletimeouts = append(params.Scheduletimeouts, task.ScheduleTimeout)
		params.Steptimeouts = append(params.Steptimeouts, task.StepTimeout)
		params.Priorities = append(params.Priorities, task.Priority)
		params.Stickies = append(params.Stickies, string(sqlcv1.V1StickyStrategyOlap(task.Sticky)))
		params.Desiredworkerids = append(params.Desiredworkerids, task.DesiredWorkerID)
		params.Externalids = append(params.Externalids, task.ExternalID)
		params.Displaynames = append(params.Displaynames, task.DisplayName)
		params.Additionalmetadatas = append(params.Additionalmetadatas, task.AdditionalMetadata)
		params.Dagids = append(params.Dagids, task.DagID)
		params.Daginsertedats = append(params.Daginsertedats, task.DagInsertedAt)
		params.Parenttaskexternalids = append(params.Parenttaskexternalids, task.ParentTaskExternalID)
		params.Workflowrunids = append(params.Workflowrunids, task.WorkflowRunID)
		params.Isdurables = append(params.Isdurables, task.IsDurable)
		params.IdempotencyKeys = append(params.IdempotencyKeys, task.IdempotencyKey)
		params.PayloadReferenceIds = append(params.PayloadReferenceIds, task.PayloadReferenceID)

		initialStatus := initialStateToReadableStatus(task.InitialState)
		params.ReadableStatuses = append(params.ReadableStatuses, string(initialStatus))

		// A row initially written as terminal is a status outcome in its own right: the trailing
		// status event becomes a same-priority no-op against it, so nothing downstream would
		// otherwise report it. Record it like any reconciled status change; it flows into
		// notifications and the DAG rollup below.
		if initialStatus != enums.V1ReadableStatusOlapQUEUED {
			initiallyWrittenAsTerminalRows = append(initiallyWrittenAsTerminalRows, UpdateTaskStatusRow{
				TenantId:       task.TenantID,
				TaskId:         task.ID,
				TaskInsertedAt: task.InsertedAt,
				ReadableStatus: initialStatus,
				ExternalId:     task.ExternalID,
				WorkflowId:     task.WorkflowID,
				IsDAGTask:      task.DagID.Valid,
				DagID:          task.DagID,
				DagInsertedAt:  task.DagInsertedAt,
			})
		}
	}

	if skipped > 0 {
		r.l.Warn().Ctx(ctx).Str("tenant_id", tenantId.String()).Int("skipped", skipped).Msg("skipping olap tasks whose partitions are no longer retained")
	}

	if len(params.Ids) == 0 {
		return nil, workflowRunIdsOfLocksNotAcquired, nil
	}

	err = r.queries.CreateTasksOLAP(ctx, tx, params)
	if err != nil {
		return nil, nil, err
	}

	if err := r.PutPayloads(ctx, tx, tenantId, inputCopiesToStore...); err != nil {
		return nil, nil, err
	}

	taskInsertedAtBounds := sqlchelpers.PartitionPruningTimeBounds(params.Insertedats)

	reconciledTasks, err := r.queries.ReconcileTaskStatusesFromEvents(ctx, tx, sqlcv1.ReconcileTaskStatusesFromEventsParams{
		Taskids:         params.Ids,
		Taskinsertedats: params.Insertedats,
		Mininsertedat:   taskInsertedAtBounds.Min,
		Maxinsertedat:   taskInsertedAtBounds.Max,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to reconcile task statuses from events: %w", err)
	}

	var dagRows []*sqlcv1.UpdateDAGStatusesFromMQRow
	var taskStatusRows []UpdateTaskStatusRow

	for _, rt := range reconciledTasks {
		taskStatusRows = append(taskStatusRows, UpdateTaskStatusRow{
			TenantId:       rt.TenantID,
			TaskId:         rt.ID,
			TaskInsertedAt: rt.InsertedAt,
			ReadableStatus: rt.ReadableStatus,
			ExternalId:     rt.ExternalID,
			WorkflowId:     rt.WorkflowID,
			IsDAGTask:      rt.DagID.Valid,
			DagID:          rt.DagID,
			DagInsertedAt:  rt.DagInsertedAt,
		})
	}

	// Disjoint from the reconciled rows: a task written as terminal never executes, so the only
	// event history it can have is its own trailing status event, which matches the initially
	// written status exactly and so never passes reconcile's strictly-newer guards.
	taskStatusRows = append(taskStatusRows, initiallyWrittenAsTerminalRows...)

	dagStatusUpdates := r.prepareDAGStatusUpdateBatchFromStatusRows(taskStatusRows)

	if len(dagStatusUpdates.Dagids) > 0 {
		dagRows, err = r.queries.UpdateDAGStatusesFromMQ(ctx, tx, dagStatusUpdates)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to update DAG statuses after reconcile: %w", err)
		}
	}

	if err := commit(ctx); err != nil {
		return nil, nil, err
	}

	result := &StatusUpdateResult{
		TaskRows: taskStatusRows,
	}

	for _, row := range dagRows {
		result.DAGRows = append(result.DAGRows, UpdateDAGStatusRow{
			TenantId:       row.TenantID,
			DagId:          row.DagID,
			DagInsertedAt:  row.DagInsertedAt,
			ReadableStatus: row.ReadableStatus,
			ExternalId:     row.ExternalID,
			WorkflowId:     row.WorkflowID,
		})
	}

	return result, workflowRunIdsOfLocksNotAcquired, nil
}

func (r *OLAPRepositoryImpl) writeDAGBatch(ctx context.Context, tenantId uuid.UUID, dags []*DAGWithData) (map[uuid.UUID]struct{}, error) {
	db := r.pool.ForTenant(tenantId)

	dagIds := make([]uuid.UUID, 0, len(dags))
	for _, dag := range dags {
		// we don't need to acquire any locks for workflow runs (and their DAGs)
		// that are part of an operator-orchestrated DAG
		if dag.IsOperatorRun {
			continue
		}

		dagIds = append(dagIds, dag.ExternalID)
	}

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, db, r.l)
	if err != nil {
		return nil, err
	}
	defer rollback()

	workflowRunIdsOfLocksNotAcquired, err := r.tryAcquireAdvisoryLocksForWorkflowRuns(ctx, tx, dagIds)
	if err != nil {
		return nil, err
	}

	params := sqlcv1.CreateDAGsOLAPOverwriteParams{}
	inputCopiesToStore := make([]StoreOLAPPayloadOpts, 0)
	selfMappingParams := sqlcv1.CreateDagToTaskOLAPSelfMappingsParams{}
	cutoff := r.oldestRetainedPartitionStart()
	skipped := 0

	for _, dag := range dags {
		if _, notAcquired := workflowRunIdsOfLocksNotAcquired[dag.ExternalID]; notAcquired {
			continue
		}

		if dag.InsertedAt.Time.Before(cutoff) {
			skipped++
			continue
		}

		if len(dag.Input) > 0 {
			inputCopiesToStore = append(inputCopiesToStore, StoreOLAPPayloadOpts{
				ExternalId: dag.ExternalID,
				InsertedAt: dag.InsertedAt,
				Payload:    NewPayload[DAGInputShape](dag.Input),
			})
		}

		if dag.IsOperatorRun {
			selfMappingParams.Dagids = append(selfMappingParams.Dagids, dag.ID)
			selfMappingParams.Daginsertedats = append(selfMappingParams.Daginsertedats, dag.InsertedAt)
		}

		params.Tenantids = append(params.Tenantids, dag.TenantID)
		params.Ids = append(params.Ids, dag.ID)
		params.Insertedats = append(params.Insertedats, dag.InsertedAt)
		params.Externalids = append(params.Externalids, dag.ExternalID)
		params.Displaynames = append(params.Displaynames, dag.DisplayName)
		params.Workflowids = append(params.Workflowids, dag.WorkflowID)
		params.Workflowversionids = append(params.Workflowversionids, dag.WorkflowVersionID)
		params.Additionalmetadatas = append(params.Additionalmetadatas, dag.AdditionalMetadata)
		params.Parenttaskexternalids = append(params.Parenttaskexternalids, dag.ParentTaskExternalID)
		params.Totaltasks = append(params.Totaltasks, int32(dag.TotalTasks)) // nolint: gosec
		params.IdempotencyKeys = append(params.IdempotencyKeys, dag.IdempotencyKey)
		params.IsDagOperators = append(params.IsDagOperators, dag.IsOperatorRun)
		params.PayloadReferenceIds = append(params.PayloadReferenceIds, dag.PayloadReferenceID)
	}

	if skipped > 0 {
		r.l.Warn().Ctx(ctx).Str("tenant_id", tenantId.String()).Int("skipped", skipped).Msg("skipping olap dags whose partitions are no longer retained")
	}

	if len(params.Ids) == 0 {
		return workflowRunIdsOfLocksNotAcquired, nil
	}

	err = r.queries.CreateDAGsOLAP(ctx, tx, params)
	if err != nil {
		return nil, err
	}

	if err := r.PutPayloads(ctx, tx, tenantId, inputCopiesToStore...); err != nil {
		return nil, err
	}

	if len(selfMappingParams.Dagids) > 0 {
		err = r.queries.CreateDagToTaskOLAPSelfMappings(ctx, tx, selfMappingParams)
		if err != nil {
			return nil, err
		}

		dagInsertedAtBounds := sqlchelpers.PartitionPruningTimeBounds(selfMappingParams.Daginsertedats)

		err = r.queries.ReconcileOperatorDAGStatusesOnCreate(ctx, tx, sqlcv1.ReconcileOperatorDAGStatusesOnCreateParams{
			Dagids:           selfMappingParams.Dagids,
			Daginsertedats:   selfMappingParams.Daginsertedats,
			Mindaginsertedat: dagInsertedAtBounds.Min,
			Maxdaginsertedat: dagInsertedAtBounds.Max,
		})
		if err != nil {
			return nil, err
		}
	}

	if err := commit(ctx); err != nil {
		return nil, err
	}

	return workflowRunIdsOfLocksNotAcquired, nil
}

func (r *OLAPRepositoryImpl) CreateTaskEvents(ctx context.Context, tenantId uuid.UUID, events []sqlcv1.CreateTaskEventsOLAPParams, eventExternalIdToWorkflowRunId map[uuid.UUID]uuid.UUID, retriedEventIds map[uuid.UUID]struct{}, orchestratorUpdates []OrchestratorDAGStatusUpdateOpt, operatorRunIds map[uuid.UUID]struct{}) (*StatusUpdateResult, map[uuid.UUID]struct{}, error) {
	return r.writeTaskEventBatch(ctx, tenantId, events, eventExternalIdToWorkflowRunId, retriedEventIds, orchestratorUpdates, operatorRunIds)
}

func (r *OLAPRepositoryImpl) CreateTasks(ctx context.Context, tenantId uuid.UUID, tasks []*V1TaskWithPayload) (*StatusUpdateResult, map[uuid.UUID]struct{}, error) {
	return r.writeTaskBatch(ctx, tenantId, tasks)
}

func (r *OLAPRepositoryImpl) CreateDAGs(ctx context.Context, tenantId uuid.UUID, dags []*DAGWithData) (map[uuid.UUID]struct{}, error) {
	return r.writeDAGBatch(ctx, tenantId, dags)
}

type OrchestratorDAGStatusUpdateOpt struct {
	DagInsertedAt      pgtype.Timestamptz
	ReadableStatus     enums.V1ReadableStatusOlap
	ExternalId         uuid.UUID
	DisplayName        string
	WorkflowId         uuid.UUID
	WorkflowVersionId  uuid.UUID
	AdditionalMetadata []byte
	DagId              int64
	RetryCount         int32
}

// Picks one update per DAG like prepareStatusUpdateBatch does for tasks: highest retry count wins, then
// highest status priority. Going by arrival order would let a stale RUNNING discard a terminal outcome.
func dedupeOrchestratorUpdates(updates []OrchestratorDAGStatusUpdateOpt) []OrchestratorDAGStatusUpdateOpt {
	winners := make(map[IdInsertedAt]OrchestratorDAGStatusUpdateOpt, len(updates))
	order := make([]IdInsertedAt, 0, len(updates))

	for _, update := range updates {
		key := IdInsertedAt{ID: update.DagId, InsertedAtUnixMicros: update.DagInsertedAt.Time.UnixMicro()}

		existing, seen := winners[key]

		if !seen {
			order = append(order, key)
		}

		if !seen ||
			update.RetryCount > existing.RetryCount ||
			(update.RetryCount == existing.RetryCount && compareStatuses(update.ReadableStatus, existing.ReadableStatus)) {
			winners[key] = update
		}
	}

	deduped := make([]OrchestratorDAGStatusUpdateOpt, 0, len(order))

	for _, key := range order {
		deduped = append(deduped, winners[key])
	}

	return deduped
}

func (r *OLAPRepositoryImpl) oldestRetainedPartitionStart() time.Time {
	return time.Now().UTC().Add(-1 * r.olapRetentionPeriod).Truncate(24 * time.Hour)
}

func (r *OLAPRepositoryImpl) applyOrchestratorEventsToDAGs(ctx context.Context, tx sqlcv1.DBTX, tenantId uuid.UUID, updates []OrchestratorDAGStatusUpdateOpt) ([]UpdateDAGStatusRow, error) {
	if len(updates) == 0 {
		return nil, nil
	}

	params := sqlcv1.UpdateDAGStatusesFromOrchestratorEventsParams{
		Tenantid: tenantId,
	}

	oldestRetainedPartitionStart := r.oldestRetainedPartitionStart()

	for _, update := range dedupeOrchestratorUpdates(updates) {
		if update.DagInsertedAt.Time.Before(oldestRetainedPartitionStart) {
			continue
		}

		params.Dagids = append(params.Dagids, update.DagId)
		params.Daginsertedats = append(params.Daginsertedats, update.DagInsertedAt)
		params.Statuses = append(params.Statuses, update.ReadableStatus)
		params.Retrycounts = append(params.Retrycounts, update.RetryCount)
		params.Externalids = append(params.Externalids, update.ExternalId)
		params.Displaynames = append(params.Displaynames, update.DisplayName)
		params.Workflowids = append(params.Workflowids, update.WorkflowId)
		params.Workflowversionids = append(params.Workflowversionids, update.WorkflowVersionId)
		params.Additionalmetadatas = append(params.Additionalmetadatas, update.AdditionalMetadata)
	}

	rows, err := r.queries.UpdateDAGStatusesFromOrchestratorEvents(ctx, tx, params)

	if err != nil {
		return nil, fmt.Errorf("failed to update DAG statuses from orchestrator events: %w", err)
	}

	dagRows := make([]UpdateDAGStatusRow, 0, len(rows))

	for _, row := range rows {
		dagRows = append(dagRows, UpdateDAGStatusRow{
			TenantId:       row.TenantID,
			DagId:          row.DagID,
			DagInsertedAt:  row.DagInsertedAt,
			ReadableStatus: row.ReadableStatus,
			ExternalId:     row.ExternalID,
			WorkflowId:     row.WorkflowID,
		})
	}

	return dagRows, nil
}

func (r *OLAPRepositoryImpl) GetTaskPointMetrics(ctx context.Context, tenantId uuid.UUID, startTimestamp *time.Time, endTimestamp *time.Time, bucketInterval time.Duration) ([]*sqlcv1.GetTaskPointMetricsRow, error) {
	readDB := r.readPool.ForTenant(tenantId)

	aggregatesCompleteFrom, err := r.aggregatesCompleteFrom(ctx, readDB)

	if err != nil {
		return nil, fmt.Errorf("could not read when the OLAP aggregates became complete: %w", err)
	}

	rows, err := r.queries.GetTaskPointMetrics(ctx, readDB, sqlcv1.GetTaskPointMetricsParams{
		Interval:               durationToPgInterval(bucketInterval),
		Tenantid:               tenantId,
		Createdafter:           sqlchelpers.TimestamptzFromTime(roundDownToMinute(*startTimestamp)),
		Createdbefore:          sqlchelpers.TimestamptzFromTime(roundUpToMinute(*endTimestamp)),
		Aggregatescompletefrom: aggregatesCompleteFrom,
	})

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return []*sqlcv1.GetTaskPointMetricsRow{}, nil
		}

		return nil, err
	}

	return rows, nil
}

func (r *OLAPRepositoryImpl) ReadDAG(ctx context.Context, dagExternalId uuid.UUID) (*sqlcv1.V1DagsOlap, error) {
	return r.queries.ReadDAGByExternalID(ctx, r.readPool.ForShared(), dagExternalId)
}

func (r *OLAPRepositoryImpl) ListTasksByExternalIds(ctx context.Context, tenantId uuid.UUID, externalIds []uuid.UUID) ([]*sqlcv1.FlattenTasksByExternalIdsRow, error) {
	readDB := r.readPool.ForTenant(tenantId)

	return r.queries.FlattenTasksByExternalIds(ctx, readDB, sqlcv1.FlattenTasksByExternalIdsParams{
		Tenantid:    tenantId,
		Externalids: externalIds,
	})
}

func durationToPgInterval(d time.Duration) pgtype.Interval {
	// Convert the time.Duration to microseconds
	microseconds := d.Microseconds()

	return pgtype.Interval{
		Microseconds: microseconds,
		Valid:        true,
	}
}

func (r *OLAPRepositoryImpl) ListWorkflowRunDisplayNames(ctx context.Context, tenantId uuid.UUID, externalIds []uuid.UUID) ([]*sqlcv1.ListWorkflowRunDisplayNamesRow, error) {
	readDB := r.readPool.ForTenant(tenantId)

	return r.queries.ListWorkflowRunDisplayNames(ctx, readDB, sqlcv1.ListWorkflowRunDisplayNamesParams{
		Tenantid:    tenantId,
		Externalids: externalIds,
	})
}

func (r *OLAPRepositoryImpl) GetTaskTimings(ctx context.Context, tenantId uuid.UUID, workflowRunId uuid.UUID, depth int32) ([]*sqlcv1.PopulateTaskRunDataRow, map[uuid.UUID]int32, error) {
	readDB := r.readPool.ForTenant(tenantId)

	ctx, span := telemetry.NewSpan(ctx, "get-task-timings-olap")
	defer span.End()

	if depth > 10 {
		return nil, nil, fmt.Errorf("depth too large")
	}

	// start out by getting a list of task external ids for the workflow run id
	rootTaskExternalIds := make([]uuid.UUID, 0)
	sevenDaysAgo := time.Now().Add(-time.Hour * 24 * 7)
	minInsertedAt := time.Now()

	rootTasks, err := r.queries.FlattenTasksByExternalIds(ctx, readDB, sqlcv1.FlattenTasksByExternalIdsParams{
		Externalids: []uuid.UUID{workflowRunId},
		Tenantid:    tenantId,
	})

	if err != nil {
		return nil, nil, err
	}

	for _, task := range rootTasks {
		rootTaskExternalIds = append(rootTaskExternalIds, task.ExternalID)

		if task.InsertedAt.Time.Before(minInsertedAt) {
			minInsertedAt = task.InsertedAt.Time
		}
	}

	// Setting the maximum lookback period to 7 days
	// to prevent scanning a zillion partitions on the tasks,
	// runs, and dags tables.
	if minInsertedAt.Before(sevenDaysAgo) {
		minInsertedAt = sevenDaysAgo
	}

	runsList, err := r.queries.GetRunsListRecursive(ctx, readDB, sqlcv1.GetRunsListRecursiveParams{
		Taskexternalids: rootTaskExternalIds,
		Tenantid:        tenantId,
		Depth:           depth,
		Createdafter:    sqlchelpers.TimestamptzFromTime(minInsertedAt),
	})

	if err != nil {
		return nil, nil, err
	}

	// associate each run external id with a depth
	idsToDepth := make(map[uuid.UUID]int32)
	idsInsertedAts := make([]IdInsertedAt, 0, len(runsList))

	for _, row := range runsList {
		idsToDepth[row.ExternalID] = row.Depth
		idsInsertedAts = append(idsInsertedAts, IdInsertedAt{
			ID:                   row.ID,
			InsertedAtUnixMicros: row.InsertedAt.Time.UnixMicro(),
		})
	}

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, readDB, r.l)

	if err != nil {
		return nil, nil, fmt.Errorf("error beginning transaction: %v", err)
	}

	defer rollback()

	tasksWithData, err := r.populateTaskRunData(ctx, tx, tenantId, idsInsertedAts, false)

	if err != nil {
		return nil, nil, err
	}

	if err := commit(ctx); err != nil {
		return nil, nil, fmt.Errorf("error committing transaction: %v", err)
	}

	return tasksWithData, idsToDepth, nil
}

type EventTriggersFromExternalId struct {
	RunID           int64              `json:"run_id"`
	RunInsertedAt   pgtype.Timestamptz `json:"run_inserted_at"`
	EventExternalId uuid.UUID          `json:"event_external_id"`
	EventSeenAt     pgtype.Timestamptz `json:"event_seen_at"`
	FilterId        *uuid.UUID         `json:"filter_id"`
}

func (r *OLAPRepositoryImpl) BulkCreateEventsAndTriggers(ctx context.Context, events sqlcv1.BulkCreateEventsOLAPParams, eventPayloadCopies []StoreOLAPPayloadOpts, triggers []EventTriggersFromExternalId) error {
	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, r.pool.ForShared(), r.l)

	if err != nil {
		return fmt.Errorf("error beginning transaction: %v", err)
	}

	defer rollback()

	insertedEvents, err := r.queries.BulkCreateEventsOLAP(ctx, tx, events)

	if err != nil {
		return fmt.Errorf("error creating events: %v", err)
	}

	eventExternalIdToId := enumerables.ToMap(
		insertedEvents,
		func(event *sqlcv1.V1EventsOlap) uuid.UUID { return event.ExternalID },
		func(event *sqlcv1.V1EventsOlap) int64 { return event.ID },
	)

	bulkCreateTriggersParams := sqlcv1.BulkCreateEventTriggersParams{
		Runids:         make([]int64, 0, len(triggers)),
		Runinsertedats: make([]pgtype.Timestamptz, 0, len(triggers)),
		Eventids:       make([]int64, 0, len(triggers)),
		Eventseenats:   make([]pgtype.Timestamptz, 0, len(triggers)),
		Filterids:      make([]uuid.UUID, 0, len(triggers)),
	}

	for _, trigger := range triggers {
		eventId, ok := eventExternalIdToId[trigger.EventExternalId]

		if !ok {
			return fmt.Errorf("event external id %s not found in events", trigger.EventExternalId.String())
		}

		filterId := uuid.UUID{}

		if trigger.FilterId != nil {
			filterId = *trigger.FilterId
		}

		bulkCreateTriggersParams.Runids = append(bulkCreateTriggersParams.Runids, trigger.RunID)
		bulkCreateTriggersParams.Runinsertedats = append(bulkCreateTriggersParams.Runinsertedats, trigger.RunInsertedAt)
		bulkCreateTriggersParams.Eventids = append(bulkCreateTriggersParams.Eventids, eventId)
		bulkCreateTriggersParams.Eventseenats = append(bulkCreateTriggersParams.Eventseenats, trigger.EventSeenAt)
		bulkCreateTriggersParams.Filterids = append(bulkCreateTriggersParams.Filterids, filterId)
	}

	err = r.queries.BulkCreateEventTriggers(ctx, tx, bulkCreateTriggersParams)

	if err != nil {
		return fmt.Errorf("error creating event triggers: %v", err)
	}

	eventPayloadCopiesByExternalId := make(map[uuid.UUID]StoreOLAPPayloadOpts, len(eventPayloadCopies))

	for _, payloadCopy := range eventPayloadCopies {
		if payloadCopy.Payload != nil {
			eventPayloadCopiesByExternalId[payloadCopy.ExternalId] = payloadCopy
		}
	}

	eventPayloadCopiesByTenant := make(map[uuid.UUID][]StoreOLAPPayloadOpts)

	for _, event := range insertedEvents {
		if event == nil {
			continue
		}

		if payloadCopy, ok := eventPayloadCopiesByExternalId[event.ExternalID]; ok {
			eventPayloadCopiesByTenant[event.TenantID] = append(eventPayloadCopiesByTenant[event.TenantID], payloadCopy)
		}
	}

	for tenantId, copies := range eventPayloadCopiesByTenant {
		if err := r.PutPayloads(ctx, tx, tenantId, copies...); err != nil {
			return fmt.Errorf("error storing event payload copies: %v", err)
		}
	}

	if err := commit(ctx); err != nil {
		return fmt.Errorf("error committing transaction: %v", err)
	}

	return nil
}

func (r *OLAPRepositoryImpl) GetEvent(ctx context.Context, externalId uuid.UUID) (*sqlcv1.V1EventsOlap, error) {
	return r.queries.GetEventByExternalId(ctx, r.readPool.ForShared(), externalId)
}

func (r *OLAPRepositoryImpl) PopulateEventData(ctx context.Context, tenantId uuid.UUID, eventExternalIds []uuid.UUID, minSeenAt pgtype.Timestamptz) (map[uuid.UUID]sqlcv1.PopulateEventDataRow, error) {
	readDB := r.readPool.ForTenant(tenantId)

	eventData, err := r.queries.PopulateEventData(ctx, readDB, sqlcv1.PopulateEventDataParams{
		Eventexternalids: eventExternalIds,
		Tenantid:         tenantId,
		Minseenat:        minSeenAt,
	})

	if err != nil {
		return nil, fmt.Errorf("error populating event data: %v", err)
	}

	return enumerables.ToMap(
		eventData,
		func(data *sqlcv1.PopulateEventDataRow) uuid.UUID { return data.ExternalID },
		func(data *sqlcv1.PopulateEventDataRow) sqlcv1.PopulateEventDataRow { return *data },
	), nil
}

func (r *OLAPRepositoryImpl) GetEventWithPayload(ctx context.Context, externalId, tenantId uuid.UUID) (*EventWithPayload, error) {
	readDB := r.readPool.ForTenant(tenantId)

	event, err := r.queries.GetEventByExternalIdUsingTenantId(ctx, readDB, sqlcv1.GetEventByExternalIdUsingTenantIdParams{
		Tenantid:        tenantId,
		Eventexternalid: externalId,
	})

	if err != nil {
		return nil, err
	}

	payload, err := r.ReadPayload(ctx, tenantId, ReadOLAPPayloadOpts{
		ExternalId:         event.ExternalID,
		InsertedAt:         event.SeenAt,
		PayloadReferenceId: event.PayloadReferenceID,
		Kind:               PayloadKindUserEventInput,
	})

	if err != nil {
		return nil, fmt.Errorf("error reading event payload: %v", err)
	}

	eventExternalIdToData, err := r.PopulateEventData(ctx, event.TenantID, []uuid.UUID{event.ExternalID}, event.SeenAt)

	if err != nil {
		return nil, fmt.Errorf("error populating event data: %v", err)
	}

	eventData, exists := eventExternalIdToData[event.ExternalID]
	var triggeredRuns []byte
	var queuedCount, runningCount, completedCount, cancelledCount, failedCount int64

	if exists {
		triggeredRuns = eventData.TriggeredRuns
		queuedCount = eventData.QueuedCount
		runningCount = eventData.RunningCount
		completedCount = eventData.CompletedCount
		cancelledCount = eventData.CancelledCount
		failedCount = eventData.FailedCount
	}

	var eventScope *string

	if event.Scope.Valid && event.Scope.String != "" {
		eventScope = &event.Scope.String
	}

	return &EventWithPayload{
		ListEventsRow: &ListEventsRow{
			TenantID:                event.TenantID,
			EventID:                 event.ID,
			EventExternalID:         event.ExternalID,
			EventSeenAt:             event.SeenAt,
			EventKey:                event.Key,
			EventPayload:            payload,
			EventAdditionalMetadata: event.AdditionalMetadata,
			EventScope:              eventScope,
			QueuedCount:             queuedCount,
			RunningCount:            runningCount,
			CompletedCount:          completedCount,
			CancelledCount:          cancelledCount,
			FailedCount:             failedCount,
			TriggeredRuns:           triggeredRuns,
			TriggeringWebhookName:   &event.TriggeringWebhookName.String,
		},
		Payload: payload,
	}, nil
}

type ListEventsRow struct {
	TenantID                uuid.UUID          `json:"tenant_id"`
	EventID                 int64              `json:"event_id"`
	EventExternalID         uuid.UUID          `json:"event_external_id"`
	EventSeenAt             pgtype.Timestamptz `json:"event_seen_at"`
	EventKey                string             `json:"event_key"`
	EventPayload            []byte             `json:"event_payload"`
	EventAdditionalMetadata []byte             `json:"event_additional_metadata"`
	EventScope              *string            `json:"event_scope,omitempty,omitzero"`
	QueuedCount             int64              `json:"queued_count"`
	RunningCount            int64              `json:"running_count"`
	CompletedCount          int64              `json:"completed_count"`
	CancelledCount          int64              `json:"cancelled_count"`
	FailedCount             int64              `json:"failed_count"`
	TriggeredRuns           []byte             `json:"triggered_runs"`
	TriggeringWebhookName   *string            `json:"triggering_webhook_name,omitempty"`
}

type EventWithPayload struct {
	*ListEventsRow
	Payload []byte `json:"payload"`
}

func (r *OLAPRepositoryImpl) ListEvents(ctx context.Context, opts sqlcv1.ListEventsParams) ([]*EventWithPayload, *int64, error) {
	var (
		events     []*sqlcv1.V1EventsOlap
		eventCount int64
	)

	db := r.readPool.ForTenant(opts.Tenantid)

	g, gctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		c, err := r.queries.CountEvents(gctx, db, sqlcv1.CountEventsParams{
			Tenantid:           opts.Tenantid,
			Keys:               opts.Keys,
			Since:              opts.Since,
			Until:              opts.Until,
			WorkflowIds:        opts.WorkflowIds,
			EventIds:           opts.EventIds,
			AdditionalMetadata: opts.AdditionalMetadata,
			Statuses:           opts.Statuses,
			Scopes:             opts.Scopes,
		})

		if err != nil {
			return err
		}

		eventCount = c
		return nil
	})

	// We need the events list to proceed; keep it in-line while the count runs in the background.
	var err error
	events, err = r.queries.ListEvents(gctx, db, opts)
	if err != nil {
		return nil, nil, err
	}

	eventExternalIds := make([]uuid.UUID, len(events))
	readPayloadOpts := make([]ReadOLAPPayloadOpts, len(events))

	for i, event := range events {
		eventExternalIds[i] = event.ExternalID
		readPayloadOpts[i] = ReadOLAPPayloadOpts{
			ExternalId:         event.ExternalID,
			InsertedAt:         event.SeenAt,
			PayloadReferenceId: event.PayloadReferenceID,
			Kind:               PayloadKindUserEventInput,
		}
	}

	eventExternalIdToData, err := r.PopulateEventData(
		ctx,
		opts.Tenantid,
		eventExternalIds,
		opts.Since,
	)

	if err != nil {
		return nil, nil, fmt.Errorf("error populating event data: %v", err)
	}

	externalIdToPayload, err := r.readPayloads(ctx, opts.Tenantid, readPayloadOpts...)

	if err != nil {
		return nil, nil, fmt.Errorf("error reading event payloads: %v", err)
	}

	result := make([]*EventWithPayload, 0)

	for _, event := range events {
		payload, exists := externalIdToPayload[event.ExternalID]

		if !exists {
			payload = event.Payload
		}

		var triggeringWebhookName *string

		if event.TriggeringWebhookName.Valid {
			triggeringWebhookName = &event.TriggeringWebhookName.String
		}

		data, exists := eventExternalIdToData[event.ExternalID]

		var triggeredRuns []byte
		var queuedCount, runningCount, completedCount, cancelledCount, failedCount int64

		if exists {
			triggeredRuns = data.TriggeredRuns
			queuedCount = data.QueuedCount
			runningCount = data.RunningCount
			completedCount = data.CompletedCount
			cancelledCount = data.CancelledCount
			failedCount = data.FailedCount
		}

		var eventScope *string

		if event.Scope.Valid && event.Scope.String != "" {
			eventScope = &event.Scope.String
		}

		result = append(result, &EventWithPayload{
			ListEventsRow: &ListEventsRow{
				TenantID:                event.TenantID,
				EventID:                 event.ID,
				EventExternalID:         event.ExternalID,
				EventSeenAt:             event.SeenAt,
				EventKey:                event.Key,
				EventPayload:            payload,
				EventAdditionalMetadata: event.AdditionalMetadata,
				EventScope:              eventScope,
				QueuedCount:             queuedCount,
				RunningCount:            runningCount,
				CompletedCount:          completedCount,
				CancelledCount:          cancelledCount,
				FailedCount:             failedCount,
				TriggeredRuns:           triggeredRuns,
				TriggeringWebhookName:   triggeringWebhookName,
			},
			Payload: payload,
		})
	}

	// Ensure count is complete (and propagate any count error) before returning.
	if err := g.Wait(); err != nil {
		return nil, nil, err
	}

	return result, &eventCount, nil
}

func (r *OLAPRepositoryImpl) ListEventKeys(ctx context.Context, tenantId uuid.UUID) ([]string, error) {
	db := r.pool.ForTenant(tenantId)

	keys, err := r.queries.ListEventKeys(ctx, db, tenantId)

	if err != nil {
		return nil, err
	}

	return keys, nil
}

func (r *OLAPRepositoryImpl) GetDAGDurations(ctx context.Context, tenantId uuid.UUID, externalIds []uuid.UUID, minInsertedAt pgtype.Timestamptz) (map[string]*sqlcv1.GetDagDurationsRow, error) {
	readDB := r.readPool.ForTenant(tenantId)

	ctx, span := telemetry.NewSpan(ctx, "olap_repository.get_dag_durations")
	defer span.End()

	span.SetAttributes(attribute.KeyValue{
		Key:   "olap_repository.get_dag_durations.batch_size",
		Value: attribute.IntValue(len(externalIds)),
	})

	rows, err := r.queries.GetDagDurations(ctx, readDB, sqlcv1.GetDagDurationsParams{
		Externalids:   externalIds,
		Tenantid:      tenantId,
		Mininsertedat: minInsertedAt,
	})

	if err != nil {
		return nil, err
	}

	return enumerables.KeyBy(rows, func(row *sqlcv1.GetDagDurationsRow) string { return row.ExternalID.String() }), nil
}

func (r *OLAPRepositoryImpl) GetTaskDurationsByTaskIds(ctx context.Context, tenantId uuid.UUID, taskIds []int64, taskInsertedAts []pgtype.Timestamptz, readableStatuses []enums.V1ReadableStatusOlap) (map[int64]*sqlcv1.GetTaskDurationsByTaskIdsRow, error) {
	readDB := r.readPool.ForTenant(tenantId)

	taskInsertedAtBounds := sqlchelpers.PartitionPruningTimeBounds(taskInsertedAts)

	rows, err := r.queries.GetTaskDurationsByTaskIds(ctx, readDB, sqlcv1.GetTaskDurationsByTaskIdsParams{
		Taskids:           taskIds,
		Taskinsertedats:   taskInsertedAts,
		Mintaskinsertedat: taskInsertedAtBounds.Min,
		Maxtaskinsertedat: taskInsertedAtBounds.Max,
		Tenantid:          tenantId,
		Readablestatuses:  readableStatuses,
	})
	if err != nil {
		return nil, err
	}

	// rows come back sorted and drop tasks whose status changed, so they can't be matched to taskIds by index
	return enumerables.KeyBy(rows, func(row *sqlcv1.GetTaskDurationsByTaskIdsRow) int64 { return row.TaskID }), nil
}

func (r *OLAPRepositoryImpl) GetTaskStartedTimestamps(ctx context.Context, tenantId uuid.UUID, taskIds []int64, taskInsertedAts []time.Time, retryCounts []int32) ([]*sqlcv1.GetTaskStartedTimestampsRow, error) {
	readDB := r.readPool.ForTenant(tenantId)

	pgInsertedAts := make([]pgtype.Timestamptz, len(taskInsertedAts))
	for i, t := range taskInsertedAts {
		pgInsertedAts[i] = sqlchelpers.TimestamptzFromTime(t)
	}

	return r.queries.GetTaskStartedTimestamps(ctx, readDB, sqlcv1.GetTaskStartedTimestampsParams{
		Tenantid:          tenantId,
		Taskids:           taskIds,
		Taskinsertedat:    pgInsertedAts,
		Mintaskinsertedat: sqlchelpers.MinTimestamptz(pgInsertedAts),
		Retrycounts:       retryCounts,
	})
}

type CreateIncomingWebhookFailureLogOpts struct {
	WebhookName string
	ErrorText   string
}

func (r *OLAPRepositoryImpl) CreateIncomingWebhookValidationFailureLogs(ctx context.Context, tenantId uuid.UUID, opts []CreateIncomingWebhookFailureLogOpts) error {
	db := r.pool.ForTenant(tenantId)

	incomingWebhookNames := make([]string, len(opts))
	errors := make([]string, len(opts))

	for i, opt := range opts {
		incomingWebhookNames[i] = opt.WebhookName
		errors[i] = opt.ErrorText
	}

	params := sqlcv1.CreateIncomingWebhookValidationFailureLogsParams{
		Tenantid:             tenantId,
		Incomingwebhooknames: incomingWebhookNames,
		Errors:               errors,
	}

	return r.queries.CreateIncomingWebhookValidationFailureLogs(ctx, db, params)
}

type CELEvaluationFailure struct {
	Source       sqlcv1.V1CelEvaluationFailureSource `json:"source"`
	ErrorMessage string                              `json:"error_message"`
}

func (r *OLAPRepositoryImpl) StoreCELEvaluationFailures(ctx context.Context, tenantId uuid.UUID, failures []CELEvaluationFailure) error {
	db := r.pool.ForTenant(tenantId)

	errorMessages := make([]string, len(failures))
	sources := make([]string, len(failures))

	for i, failure := range failures {
		errorMessages[i] = failure.ErrorMessage
		sources[i] = string(failure.Source)
	}

	return r.queries.StoreCELEvaluationFailures(ctx, db, sqlcv1.StoreCELEvaluationFailuresParams{
		Tenantid: tenantId,
		Sources:  sources,
		Errors:   errorMessages,
	})
}

func (r *OLAPRepositoryImpl) PutPayloads(ctx context.Context, tx sqlcv1.DBTX, tenantId uuid.UUID, putPayloadOpts ...StoreOLAPPayloadOpts) error {
	db := r.pool.ForTenant(tenantId)

	ctx, span := telemetry.NewSpan(ctx, "OLAPRepository.PutPayloads")
	defer span.End()

	span.SetAttributes(attribute.Int("olap_repository.put_payloads.batch_size", len(putPayloadOpts)))

	localTx := false
	var (
		commit   func(context.Context) error
		rollback func()
		err      error
	)

	if tx == nil {
		localTx = true
		tx, commit, rollback, err = sqlchelpers.PrepareTx(ctx, db, r.l)

		if err != nil {
			return fmt.Errorf("error beginning transaction in `PutPayload`: %v", err)
		}

		defer rollback()
	}

	insertedAts := make([]pgtype.Timestamptz, 0, len(putPayloadOpts))
	tenantIds := make([]uuid.UUID, 0, len(putPayloadOpts))
	externalIds := make([]uuid.UUID, 0, len(putPayloadOpts))
	payloads := make([][]byte, 0, len(putPayloadOpts))

	for _, opt := range putPayloadOpts {
		if opt.Payload.IsEmpty() {
			continue
		}

		externalIds = append(externalIds, opt.ExternalId)
		insertedAts = append(insertedAts, opt.InsertedAt)
		tenantIds = append(tenantIds, tenantId)
		payloads = append(payloads, opt.Payload.Bytes())
	}

	if len(externalIds) == 0 {
		return nil
	}

	err = r.queries.PutPayloads(ctx, tx, sqlcv1.PutPayloadsParams{
		Externalids: externalIds,
		Insertedats: insertedAts,
		Tenantids:   tenantIds,
		Payloads:    payloads,
	})

	if err != nil {
		return fmt.Errorf("error putting payloads: %w", err)
	}

	if localTx {
		if err := commit(ctx); err != nil {
			return fmt.Errorf("error committing transaction in `PutPayload`: %v", err)
		}
	}

	return nil
}

type ReadOLAPPayloadOpts struct {
	ExternalId uuid.UUID
	InsertedAt pgtype.Timestamptz

	// the shared core payload row to read when the row behind ExternalId references one
	PayloadReferenceId *uuid.UUID

	// which payload row shape backs ExternalId. A task output without a reference only exists in
	// v1_payloads_olap; every other kind also has a row in the core payload store.
	Kind PayloadKind
}

func (o ReadOLAPPayloadOpts) corePayloadExternalId() uuid.UUID {
	if o.PayloadReferenceId != nil {
		return *o.PayloadReferenceId
	}

	return o.ExternalId
}

func (o ReadOLAPPayloadOpts) isStoredOnlyInOLAPStore() bool {
	return o.Kind == PayloadKindTaskOutput && o.PayloadReferenceId == nil
}

// A referenced task output is the core completion event payload, which wraps the output the
// worker returned together with the event metadata.
func (o ReadOLAPPayloadOpts) corePayloadType() sqlcv1.V1PayloadType {
	if o.Kind == PayloadKindTaskOutput {
		return PayloadKindTaskCompletionEvent.V1PayloadType()
	}

	return o.Kind.V1PayloadType()
}

func (o ReadOLAPPayloadOpts) payloadFromCoreRow(raw []byte) ([]byte, error) {
	if o.Kind != PayloadKindTaskOutput {
		return raw, nil
	}

	completionEvent, err := DecodeTaskCompletionEventPayload(NewPayload[TaskCompletionEventShape](raw))

	if err != nil {
		return nil, fmt.Errorf("error decoding referenced completion event payload %s: %w", o.corePayloadExternalId(), err)
	}

	return completionEvent.Output, nil
}

func taskRunPayloadReadOpts(task *sqlcv1.PopulateTaskRunDataRow) []ReadOLAPPayloadOpts {
	opts := []ReadOLAPPayloadOpts{{
		ExternalId:         task.ExternalID,
		InsertedAt:         task.InsertedAt,
		PayloadReferenceId: task.PayloadReferenceID,
		Kind:               PayloadKindTaskInput,
	}}

	if task.OutputEventExternalID != nil {
		opts = append(opts, ReadOLAPPayloadOpts{
			ExternalId:         *task.OutputEventExternalID,
			InsertedAt:         task.OutputEventInsertedAt,
			PayloadReferenceId: task.OutputEventPayloadReferenceID,
			Kind:               PayloadKindTaskOutput,
		})
	}

	return opts
}

func (r *OLAPRepositoryImpl) ReadPayload(ctx context.Context, tenantId uuid.UUID, opt ReadOLAPPayloadOpts) ([]byte, error) {
	payloads, err := r.readPayloads(ctx, tenantId, opt)

	if err != nil {
		return nil, err
	}

	payload, exists := payloads[opt.ExternalId]

	if !exists {
		r.l.Debug().Ctx(ctx).Msgf("payload for external ID %s not found", opt.ExternalId.String())
	}

	return payload, nil
}

// Referenced payloads are read from the core payload store, since OLAP keeps no copy of them. Every other payload
// is read from OLAP's own copy first, because the core rows of older task inputs may still be wrapped in step run
// data. Only payloads with no OLAP copy fall back to the core payload store: engines skip the copy only while
// payload consolidation is on, which always writes task inputs unwrapped, so every core row read here holds just
// the user's input.
func (r *OLAPRepositoryImpl) readPayloads(ctx context.Context, tenantId uuid.UUID, opts ...ReadOLAPPayloadOpts) (map[uuid.UUID][]byte, error) {
	referencedOpts := make([]ReadOLAPPayloadOpts, 0)
	unreferencedOpts := make([]ReadOLAPPayloadOpts, 0)

	for _, opt := range opts {
		if opt.PayloadReferenceId != nil {
			referencedOpts = append(referencedOpts, opt)
		} else {
			unreferencedOpts = append(unreferencedOpts, opt)
		}
	}

	externalIdToPayload := make(map[uuid.UUID][]byte, len(opts))

	if len(unreferencedOpts) > 0 {
		olapPayloads, err := r.readPayloadsFromOLAPStore(ctx, r.readPool.ForTenant(tenantId), tenantId, unreferencedOpts...)

		if err != nil {
			return nil, err
		}

		maps.Copy(externalIdToPayload, olapPayloads)
	}

	coreStoreOpts := referencedOpts

	for _, opt := range unreferencedOpts {
		if _, found := externalIdToPayload[opt.ExternalId]; !found && !opt.isStoredOnlyInOLAPStore() {
			coreStoreOpts = append(coreStoreOpts, opt)
		}
	}

	corePayloads, err := r.readPayloadsFromCoreStore(ctx, tenantId, coreStoreOpts...)

	if err != nil {
		return nil, err
	}

	maps.Copy(externalIdToPayload, corePayloads)

	return externalIdToPayload, nil
}

func (r *OLAPRepositoryImpl) readPayloadsFromCoreStore(ctx context.Context, tenantId uuid.UUID, opts ...ReadOLAPPayloadOpts) (map[uuid.UUID][]byte, error) {
	externalIdToPayload := make(map[uuid.UUID][]byte, len(opts))

	if len(opts) == 0 {
		return externalIdToPayload, nil
	}

	coreOpts := make(map[uuid.UUID]RetrievePayloadOpts, len(opts))

	for _, opt := range opts {
		corePayloadExternalId := opt.corePayloadExternalId()

		coreOpts[opt.ExternalId] = RetrievePayloadOpts{
			TenantId:           tenantId,
			InsertedAt:         opt.InsertedAt,
			Type:               opt.corePayloadType(),
			ExternalId:         corePayloadExternalId,
			PayloadReferenceId: &corePayloadExternalId,
		}
	}

	corePayloads, err := r.payloadStore.Retrieve(ctx, nil, slices.Collect(maps.Values(coreOpts))...)

	if err != nil {
		return nil, fmt.Errorf("error reading payloads from the core payload store: %w", err)
	}

	for _, opt := range opts {
		raw, found := corePayloads[coreOpts[opt.ExternalId]]

		if !found {
			if opt.PayloadReferenceId != nil {
				r.l.Warn().Ctx(ctx).
					Str("tenant_id", tenantId.String()).
					Str("external_id", opt.ExternalId.String()).
					Str("payload_reference_id", opt.PayloadReferenceId.String()).
					Msg("referenced payload not found in core payload store")
			}

			continue
		}

		payload, err := opt.payloadFromCoreRow(raw)

		if err != nil {
			return nil, err
		}

		externalIdToPayload[opt.ExternalId] = payload
	}

	return externalIdToPayload, nil
}

func (r *OLAPRepositoryImpl) readPayloadsFromOLAPStore(ctx context.Context, tx sqlcv1.DBTX, tenantId uuid.UUID, opts ...ReadOLAPPayloadOpts) (map[uuid.UUID][]byte, error) {
	externalIds := make([]uuid.UUID, len(opts))

	for i, opt := range opts {
		externalIds[i] = opt.ExternalId
	}

	payloads, err := r.queries.ReadPayloadsOLAP(ctx, tx, sqlcv1.ReadPayloadsOLAPParams{
		Tenantid:    tenantId,
		Externalids: externalIds,
	})

	if err != nil {
		return nil, err
	}

	externalIdToPayload := enumerables.ToMap(
		payloads,
		func(payload *sqlcv1.V1PayloadsOlap) uuid.UUID { return payload.ExternalID },
		func(payload *sqlcv1.V1PayloadsOlap) []byte { return payload.InlineContent },
	)
	externalIdToRetrieveFromExternalOpt := make(map[uuid.UUID]RetrieveFromExternalOpts)
	retrieveFromExternalOpts := make([]RetrieveFromExternalOpts, 0)

	if r.payloadStore.ExternalStoreEnabled() {
		retrieveIndexBlockExternalIds := make([]uuid.UUID, 0)
		retrieveIndexBlockInsertedAtDates := make([]pgtype.Date, 0)

		for _, opt := range opts {
			if _, found := externalIdToPayload[opt.ExternalId]; found {
				continue
			}
			if _, found := externalIdToRetrieveFromExternalOpt[opt.ExternalId]; found {
				continue
			}

			retrieveIndexBlockExternalIds = append(retrieveIndexBlockExternalIds, opt.ExternalId)
			retrieveIndexBlockInsertedAtDates = append(retrieveIndexBlockInsertedAtDates, pgtype.Date{Time: opt.InsertedAt.Time.UTC(), Valid: true})
		}

		if len(retrieveIndexBlockExternalIds) > 0 {
			indexFileKeys, err := r.queries.GetOLAPOffloadedPayloadIndexBlocks(ctx, tx, sqlcv1.GetOLAPOffloadedPayloadIndexBlocksParams{
				Insertedats: retrieveIndexBlockInsertedAtDates,
				Externalids: retrieveIndexBlockExternalIds,
			})

			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return nil, fmt.Errorf("error getting offloaded payload index block: %v", err)
			}

			for _, k := range indexFileKeys {
				retrieveFromExternalOpt := RetrieveFromExternalOpts{
					IndexFileKey: ExternalIndexFileLocationKey(k.IndexFileKey),
					ExternalId:   k.ExternalID,
				}

				externalIdToRetrieveFromExternalOpt[k.ExternalID] = retrieveFromExternalOpt
				retrieveFromExternalOpts = append(retrieveFromExternalOpts, retrieveFromExternalOpt)
			}
		}
	}

	if len(retrieveFromExternalOpts) > 0 && r.payloadStore.ExternalStoreEnabled() {
		keyToPayload, err := r.payloadStore.RetrieveFromExternal(ctx, retrieveFromExternalOpts...)

		if err != nil {
			return nil, err
		}

		for externalId, opt := range externalIdToRetrieveFromExternalOpt {
			externalIdToPayload[externalId] = keyToPayload[opt]
		}
	}

	return externalIdToPayload, nil
}

func (r *OLAPRepositoryImpl) AnalyzeOLAPTables(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, analyzeTimeout)
	defer cancel()

	leases, err := r.acquirePartitionLease(ctx, r.ddlPool, "analyze-olap-tables", analyzeLeaseDuration)

	if err != nil {
		return fmt.Errorf("error acquiring analyze lease: %w", err)
	}

	if len(leases) == 0 {
		r.l.Info().Ctx(ctx).Msg("analyze already running on another controller instance, skipping OLAP table analysis")
		return nil
	}

	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		if releaseErr := r.releasePartitionLease(releaseCtx, r.ddlPool, leases); releaseErr != nil {
			r.l.Warn().Ctx(ctx).Err(releaseErr).Msg("failed to release analyze lease")
		}
	}()

	// important: these must not run inside of a transaction, see AnalyzeTaskTables
	conn, release, err := sqlchelpers.AcquireConnectionWithStatementTimeout(ctx, r.ddlPool, r.l, 60*60*1000) // 60 minutes

	if err != nil {
		return fmt.Errorf("error acquiring connection from ddlPool: %w", err)
	}

	defer release()

	err = r.queries.AnalyzeV1RunsOLAP(ctx, conn)

	if err != nil {
		return fmt.Errorf("error analyzing v1_runs_olap: %v", err)
	}

	err = r.queries.AnalyzeV1TasksOLAP(ctx, conn)

	if err != nil {
		return fmt.Errorf("error analyzing v1_tasks_olap: %v", err)
	}

	err = r.queries.AnalyzeV1DAGsOLAP(ctx, conn)

	if err != nil {
		return fmt.Errorf("error analyzing v1_dags_olap: %v", err)
	}

	err = r.queries.AnalyzeV1DAGToTaskOLAP(ctx, conn)

	if err != nil {
		return fmt.Errorf("error analyzing v1_dag_to_task_olap: %v", err)
	}

	err = r.queries.AnalyzeV1PayloadsOLAP(ctx, conn)

	if err != nil {
		return fmt.Errorf("error analyzing v1_payloads_olap: %v", err)
	}

	err = r.queries.AnalyzeV1LookupTableOLAP(ctx, conn)

	if err != nil {
		return fmt.Errorf("error analyzing v1_lookup_table_olap: %v", err)
	}

	err = r.queries.AnalyzeV1TaskEventsOLAP(ctx, conn)

	if err != nil {
		return fmt.Errorf("error analyzing v1_task_events_olap: %v", err)
	}

	err = r.queries.AnalyzeV1StatusesOLAP(ctx, conn)

	if err != nil {
		return fmt.Errorf("error analyzing v1_statuses_olap: %v", err)
	}

	err = r.queries.AnalyzeV1EventsOLAP(ctx, conn)

	if err != nil {
		return fmt.Errorf("error analyzing v1_events_olap: %v", err)
	}

	err = r.queries.AnalyzeV1EventLookupTableOLAP(ctx, conn)

	if err != nil {
		return fmt.Errorf("error analyzing v1_event_lookup_table_olap: %v", err)
	}

	err = r.queries.AnalyzeV1EventToRunOLAP(ctx, conn)

	if err != nil {
		return fmt.Errorf("error analyzing v1_event_to_run_olap: %v", err)
	}

	err = r.queries.AnalyzeV1OtelTraceOLAP(ctx, conn)

	if err != nil {
		return fmt.Errorf("error analyzing v1_otel_trace_olap: %v", err)
	}

	err = r.queries.AnalyzeV1OtelTraceLookupOLAP(ctx, conn)

	if err != nil {
		return fmt.Errorf("error analyzing v1_otel_trace_lookup_olap: %v", err)
	}

	err = r.queries.AnalyzeV1AggTaskStatusesMinuteOLAP(ctx, conn)

	if err != nil {
		return fmt.Errorf("error analyzing v1_agg_task_statuses_minute_olap: %v", err)
	}

	err = r.queries.AnalyzeV1AggTaskEventsMinuteOLAP(ctx, conn)

	if err != nil {
		return fmt.Errorf("error analyzing v1_agg_task_events_minute_olap: %v", err)
	}

	err = r.queries.AnalyzeV1AggEventsMinuteOLAP(ctx, conn)

	if err != nil {
		return fmt.Errorf("error analyzing v1_agg_events_minute_olap: %v", err)
	}

	err = r.queries.AnalyzeV1AggTaskStatusesMinuteDeltaOLAP(ctx, conn)

	if err != nil {
		return fmt.Errorf("error analyzing v1_agg_task_statuses_minute_delta_olap: %v", err)
	}

	err = r.queries.AnalyzeV1AggTaskEventsMinuteDeltaOLAP(ctx, conn)

	if err != nil {
		return fmt.Errorf("error analyzing v1_agg_task_events_minute_delta_olap: %v", err)
	}

	err = r.queries.AnalyzeV1AggEventsMinuteDeltaOLAP(ctx, conn)

	if err != nil {
		return fmt.Errorf("error analyzing v1_agg_events_minute_delta_olap: %v", err)
	}

	return nil
}

type IdInsertedAt struct {
	ID                   int64
	InsertedAtUnixMicros int64 // using microseconds because it matches the max precision allowed by `TIMESTAMPTZ` in PG
}

func (r *OLAPRepositoryImpl) populateTaskRunData(ctx context.Context, tx sqlcv1.DBTX, tenantId uuid.UUID, opts []IdInsertedAt, includePayloads bool) ([]*sqlcv1.PopulateTaskRunDataRow, error) {
	ctx, span := telemetry.NewSpan(ctx, "populate-task-run-data-olap")
	defer span.End()

	uniqueTaskIdInsertedAts := make(map[IdInsertedAt]struct{})

	for _, opt := range opts {
		uniqueTaskIdInsertedAts[IdInsertedAt{
			ID:                   opt.ID,
			InsertedAtUnixMicros: opt.InsertedAtUnixMicros,
		}] = struct{}{}
	}

	span.SetAttributes(attribute.KeyValue{
		Key:   "populate-task-run-data-olap.batch_size",
		Value: attribute.IntValue(len(uniqueTaskIdInsertedAts)),
	})

	if len(uniqueTaskIdInsertedAts) == 0 {
		r.l.Debug().Ctx(ctx).Msg("populateTaskRunData called with empty opts, returning empty result")
		return []*sqlcv1.PopulateTaskRunDataRow{}, nil
	}

	taskIds := make([]int64, 0)
	taskInsertedAts := make([]pgtype.Timestamptz, 0)

	for idInsertedAt := range uniqueTaskIdInsertedAts {
		taskIds = append(taskIds, idInsertedAt.ID)
		taskInsertedAts = append(taskInsertedAts, sqlchelpers.TimestamptzFromUnixMicros(idInsertedAt.InsertedAtUnixMicros))
	}

	taskInsertedAtBounds := sqlchelpers.PartitionPruningTimeBounds(taskInsertedAts)

	taskData, err := r.queries.PopulateTaskRunData(ctx, tx, sqlcv1.PopulateTaskRunDataParams{
		Taskids:           taskIds,
		Taskinsertedats:   taskInsertedAts,
		Mintaskinsertedat: taskInsertedAtBounds.Min,
		Maxtaskinsertedat: taskInsertedAtBounds.Max,
		Tenantid:          tenantId,
		Includepayloads:   includePayloads,
	})

	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	sort.Slice(taskData, func(i, j int) bool {
		if taskData[i].InsertedAt.Time.Equal(taskData[j].InsertedAt.Time) {
			return taskData[i].ID < taskData[j].ID
		}

		return taskData[i].InsertedAt.Time.After(taskData[j].InsertedAt.Time)
	})

	return taskData, nil

}

func (r *OLAPRepositoryImpl) StatusUpdateBatchSizeLimits() StatusUpdateBatchSizeLimits {
	return r.statusUpdateBatchSizeLimits
}

func (r *OLAPRepositoryImpl) CountOLAPTempTableSizeForDAGStatusUpdates(ctx context.Context) (int64, error) {
	return r.queries.CountOLAPTempTableSizeForDAGStatusUpdates(ctx, r.readPool.ForShared())
}

func (r *OLAPRepositoryImpl) CountOLAPTempTableSizeForTaskStatusUpdates(ctx context.Context) (int64, error) {
	return r.queries.CountOLAPTempTableSizeForTaskStatusUpdates(ctx, r.readPool.ForShared())
}

func (r *OLAPRepositoryImpl) ListYesterdayRunCountsByStatus(ctx context.Context) (map[enums.V1ReadableStatusOlap]int64, error) {
	rows, err := r.queries.ListYesterdayRunCountsByStatus(ctx, r.readPool.ForShared())

	if err != nil {
		return nil, err
	}

	return enumerables.ToMap(
		rows,
		func(row *sqlcv1.ListYesterdayRunCountsByStatusRow) enums.V1ReadableStatusOlap {
			return row.ReadableStatus
		},
		func(row *sqlcv1.ListYesterdayRunCountsByStatusRow) int64 { return row.Count },
	), nil
}

func DeriveIDBytes(size int, parts ...[]byte) []byte {
	h := sha256.New()
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)[:size]
}

func DeriveWorkflowRunTraceID(workflowRunExternalID uuid.UUID) []byte {
	return DeriveIDBytes(16, []byte("hatchet-engine-wf-trace:"), workflowRunExternalID[:])
}

func DeriveWorkflowRunSpanID(workflowRunExternalID uuid.UUID) []byte {
	return DeriveIDBytes(8, []byte("hatchet-engine-wf-span:"), workflowRunExternalID[:])
}

type SpanData struct {
	WorkflowRunID        *uuid.UUID
	TaskRunExternalID    *uuid.UUID
	Name                 string
	StatusMessage        string
	InstrumentationScope string
	Events               json.RawMessage
	ResourceAttributes   json.RawMessage
	Attributes           json.RawMessage
	Links                json.RawMessage
	TraceID              []byte
	ParentSpanID         []byte
	SpanID               []byte
	EndTimeUnixNano      uint64
	StartTimeUnixNano    uint64
	RetryCount           int32
	StatusCode           tracev1.Status_StatusCode
	Kind                 tracev1.Span_SpanKind
	TenantID             uuid.UUID
}

type CreateSpansOpts struct {
	Spans    []*SpanData
	TenantID uuid.UUID `validate:"required"`
}

type OtelSpanRow struct {
	StartTime          pgtype.Timestamptz
	SpanName           string
	TraceID            string
	SpanKind           enums.V1OtelSpanKind
	ServiceName        string
	StatusCode         enums.V1OtelStatusCode
	SpanID             string
	ParentSpanID       pgtype.Text
	StatusMessage      pgtype.Text
	ResourceAttributes []byte
	SpanAttributes     []byte
	ScopeName          pgtype.Text
	ScopeVersion       pgtype.Text
	DurationNs         int64
	RetryCount         int32
}

type ListSpansResult struct {
	Rows  []*OtelSpanRow
	Total int64
}

func (o *OLAPRepositoryImpl) CreateSpans(ctx context.Context, tenantId uuid.UUID, opts *CreateSpansOpts) error {
	db := o.pool.ForTenant(tenantId)

	if opts == nil {
		return fmt.Errorf("opts cannot be nil")
	}

	if err := o.v.Validate(opts); err != nil {
		return fmt.Errorf("validation error: %w", err)
	}

	if len(opts.Spans) == 0 {
		return nil
	}

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, db, o.l)

	if err != nil {
		return err
	}

	defer rollback()

	tenantIds := make([]uuid.UUID, len(opts.Spans))
	traceIds := make([][]byte, len(opts.Spans))
	spanIds := make([][]byte, len(opts.Spans))
	parentSpanIds := make([]string, len(opts.Spans))
	spanNames := make([]string, len(opts.Spans))
	spanKinds := make([]string, len(opts.Spans))
	serviceNames := make([]string, len(opts.Spans))
	statusCodes := make([]string, len(opts.Spans))
	statusMessages := make([]string, len(opts.Spans))
	durations := make([]int64, len(opts.Spans))
	resourceAttrs := make([][]byte, len(opts.Spans))
	spanAttrs := make([][]byte, len(opts.Spans))
	scopeNames := make([]string, len(opts.Spans))
	scopeVersions := make([]string, len(opts.Spans))
	taskRunExternalIDs := make([]uuid.UUID, len(opts.Spans))
	workflowRunExternalIDs := make([]uuid.UUID, len(opts.Spans))
	retryCounts := make([]int32, len(opts.Spans))
	startTimes := make([]pgtype.Timestamptz, len(opts.Spans))

	for i, sd := range opts.Spans {
		var parentSpanID string
		if len(sd.ParentSpanID) > 0 {
			parentSpanID = hex.EncodeToString(sd.ParentSpanID)
		}

		resourceAttr := []byte(sd.ResourceAttributes)
		if len(resourceAttr) == 0 {
			resourceAttr = []byte("{}")
		}

		spanAttr := []byte(sd.Attributes)
		if len(spanAttr) == 0 {
			spanAttr = []byte("{}")
		}

		var taskRunExternalID uuid.UUID
		if sd.TaskRunExternalID != nil && *sd.TaskRunExternalID != uuid.Nil {
			taskRunExternalID = *sd.TaskRunExternalID
		}

		var workflowRunExternalID uuid.UUID
		if sd.WorkflowRunID != nil && *sd.WorkflowRunID != uuid.Nil {
			workflowRunExternalID = *sd.WorkflowRunID
		}

		startTime := time.Unix(0, int64(sd.StartTimeUnixNano)) //nolint:gosec

		tenantIds[i] = tenantId
		traceIds[i] = sd.TraceID
		spanIds[i] = sd.SpanID
		parentSpanIds[i] = parentSpanID
		spanNames[i] = sd.Name
		spanKinds[i] = string(protoSpanKindToDB(sd.Kind))
		serviceNames[i] = extractServiceName(resourceAttr)
		statusCodes[i] = string(protoStatusCodeToDB(sd.StatusCode))
		statusMessages[i] = sd.StatusMessage
		durations[i] = int64(sd.EndTimeUnixNano - sd.StartTimeUnixNano) //nolint:gosec
		resourceAttrs[i] = resourceAttr
		spanAttrs[i] = spanAttr
		scopeNames[i] = sd.InstrumentationScope
		scopeVersions[i] = sd.InstrumentationScope
		taskRunExternalIDs[i] = taskRunExternalID
		workflowRunExternalIDs[i] = workflowRunExternalID
		retryCounts[i] = sd.RetryCount
		startTimes[i] = pgtype.Timestamptz{Time: startTime, Valid: true}
	}

	err = o.queries.InsertOtelSpans(ctx, tx, sqlcv1.InsertOtelSpansParams{
		Tenantids:              tenantIds,
		Traceids:               traceIds,
		Spanids:                spanIds,
		Parentspanids:          parentSpanIds,
		Spannames:              spanNames,
		Spankinds:              spanKinds,
		Servicenames:           serviceNames,
		Statuscodes:            statusCodes,
		Statusmessages:         statusMessages,
		Durationnss:            durations,
		Resourceattributes:     resourceAttrs,
		Spanattributes:         spanAttrs,
		Scopenames:             scopeNames,
		Scopeversions:          scopeVersions,
		Taskrunexternalids:     taskRunExternalIDs,
		Workflowrunexternalids: workflowRunExternalIDs,
		Retrycounts:            retryCounts,
		Starttimes:             startTimes,
	})

	if err != nil {
		return fmt.Errorf("error inserting otel spans: %w", err)
	}

	if err := commit(ctx); err != nil {
		return fmt.Errorf("error committing transaction: %w", err)
	}

	return nil
}

func (o *OLAPRepositoryImpl) CreateSpanLookupTableEntries(ctx context.Context, tenantId uuid.UUID, opts *CreateSpansOpts) error {
	db := o.pool.ForTenant(tenantId)

	if opts == nil {
		return fmt.Errorf("opts cannot be nil")
	}

	if err := o.v.Validate(opts); err != nil {
		return fmt.Errorf("validation error: %w", err)
	}

	if len(opts.Spans) == 0 {
		return nil
	}

	lookupTenantIds := make([]uuid.UUID, 0)
	lookupExternalIds := make([]uuid.UUID, 0)
	lookupRetryCounts := make([]int32, 0)
	lookupTraceIds := make([][]byte, 0)
	lookupStartTimes := make([]pgtype.Timestamptz, 0)

	seenExternalIds := make(map[uuid.UUID]struct{})

	for _, span := range opts.Spans {
		if span.TaskRunExternalID == nil {
			continue
		}

		if _, seen := seenExternalIds[*span.TaskRunExternalID]; seen {
			continue
		}

		seenExternalIds[*span.TaskRunExternalID] = struct{}{}

		if span.TaskRunExternalID != nil {
			lookupTenantIds = append(lookupTenantIds, tenantId)
			lookupRetryCounts = append(lookupRetryCounts, span.RetryCount)
			lookupTraceIds = append(lookupTraceIds, span.TraceID)
			lookupStartTimes = append(lookupStartTimes, pgtype.Timestamptz{Time: time.Unix(0, int64(span.StartTimeUnixNano)), Valid: true}) //nolint:gosec
			lookupExternalIds = append(lookupExternalIds, *span.TaskRunExternalID)
		}

		// if both the task run and workflow run external ids are present and they're not the same, then we know
		// the task must be part of a DAG, so we should insert a lookup entry for the DAG itself in addition to the task run
		if span.WorkflowRunID != nil && span.TaskRunExternalID != nil && *span.TaskRunExternalID != *span.WorkflowRunID {
			if _, haveSeenWorkflowRunIdAlready := seenExternalIds[*span.WorkflowRunID]; !haveSeenWorkflowRunIdAlready {
				lookupTenantIds = append(lookupTenantIds, tenantId)
				lookupRetryCounts = append(lookupRetryCounts, span.RetryCount)
				lookupTraceIds = append(lookupTraceIds, span.TraceID)
				lookupStartTimes = append(lookupStartTimes, pgtype.Timestamptz{Time: time.Unix(0, int64(span.StartTimeUnixNano)), Valid: true}) //nolint:gosec
				lookupExternalIds = append(lookupExternalIds, *span.WorkflowRunID)

				seenExternalIds[*span.WorkflowRunID] = struct{}{}
			}
		}
	}

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, db, o.l)

	if err != nil {
		return err
	}

	defer rollback()

	err = o.queries.InsertOTelTraceLookup(ctx, tx, sqlcv1.InsertOTelTraceLookupParams{
		Tenantids:   lookupTenantIds,
		Externalids: lookupExternalIds,
		Retrycounts: lookupRetryCounts,
		Traceids:    lookupTraceIds,
		Starttimes:  lookupStartTimes,
	})

	if err != nil {
		return fmt.Errorf("error inserting otel trace lookup entries: %w", err)
	}

	if err := commit(ctx); err != nil {
		return fmt.Errorf("error committing transaction: %w", err)
	}

	return nil
}

func (o *OLAPRepositoryImpl) LookUpTraceId(ctx context.Context, tenantId uuid.UUID, runExternalId uuid.UUID) ([]byte, error) {
	db := o.pool.ForTenant(tenantId)

	return o.queries.LookUpTraceId(ctx, db, sqlcv1.LookUpTraceIdParams{
		Tenantid:   tenantId,
		Externalid: runExternalId,
	})
}

func (o *OLAPRepositoryImpl) ListSpansByTraceId(ctx context.Context, tenantId uuid.UUID, traceId []byte, offset, limit int64) (*ListSpansResult, error) {
	db := o.pool.ForTenant(tenantId)

	rows, err := o.queries.ListSpansByTraceId(ctx, db, sqlcv1.ListSpansByTraceIdParams{
		Tenantid:   tenantId,
		Traceid:    traceId,
		Spanoffset: offset,
		Spanlimit:  limit,
	})

	if err != nil {
		return nil, fmt.Errorf("error listing otel spans: %w", err)
	}

	spans := make([]*OtelSpanRow, 0, len(rows))

	for _, r := range rows {
		spans = append(spans, &OtelSpanRow{
			TraceID:            hex.EncodeToString(r.TraceID),
			SpanID:             hex.EncodeToString(r.SpanID),
			ParentSpanID:       r.ParentSpanID,
			SpanName:           r.SpanName,
			SpanKind:           r.SpanKind,
			ServiceName:        r.ServiceName,
			StatusCode:         r.StatusCode,
			StatusMessage:      r.StatusMessage,
			DurationNs:         r.DurationNs,
			StartTime:          r.StartTime,
			ResourceAttributes: r.ResourceAttributes,
			SpanAttributes:     r.SpanAttributes,
			ScopeName:          r.ScopeName,
			ScopeVersion:       r.ScopeVersion,
			RetryCount:         r.RetryCount,
		})
	}

	return &ListSpansResult{Rows: spans, Total: int64(len(spans))}, nil
}

func extractServiceName(resourceAttrsJSON json.RawMessage) string {
	if len(resourceAttrsJSON) == 0 {
		return "unknown"
	}

	var attrs map[string]interface{}
	if err := json.Unmarshal(resourceAttrsJSON, &attrs); err != nil {
		return "unknown"
	}

	if serviceName, ok := attrs["service.name"].(string); ok {
		return serviceName
	}

	return "unknown"
}

func protoSpanKindToDB(kind tracev1.Span_SpanKind) enums.V1OtelSpanKind {
	//exhaustive:ignore
	switch kind {
	case tracev1.Span_SPAN_KIND_INTERNAL:
		return enums.V1OtelSpanKindINTERNAL
	case tracev1.Span_SPAN_KIND_SERVER:
		return enums.V1OtelSpanKindSERVER
	case tracev1.Span_SPAN_KIND_CLIENT:
		return enums.V1OtelSpanKindCLIENT
	case tracev1.Span_SPAN_KIND_PRODUCER:
		return enums.V1OtelSpanKindPRODUCER
	case tracev1.Span_SPAN_KIND_CONSUMER:
		return enums.V1OtelSpanKindCONSUMER
	default:
		return enums.V1OtelSpanKindUNSPECIFIED
	}
}

func protoStatusCodeToDB(code tracev1.Status_StatusCode) enums.V1OtelStatusCode {
	//exhaustive:ignore
	switch code {
	case tracev1.Status_STATUS_CODE_OK:
		return enums.V1OtelStatusCodeOK
	case tracev1.Status_STATUS_CODE_ERROR:
		return enums.V1OtelStatusCodeERROR
	default:
		return enums.V1OtelStatusCodeUNSET
	}
}

func prunableTimeBounds(minInsertedAt, maxInsertedAt pgtype.Timestamptz) sqlchelpers.TimeBounds {
	if !minInsertedAt.Valid || !maxInsertedAt.Valid {
		return sqlchelpers.TimeBounds{
			Min: pgtype.Timestamptz{InfinityModifier: pgtype.Infinity, Valid: true},
			Max: pgtype.Timestamptz{InfinityModifier: pgtype.NegativeInfinity, Valid: true},
		}
	}

	return sqlchelpers.TimeBounds{Min: minInsertedAt, Max: maxInsertedAt}
}
