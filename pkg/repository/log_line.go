package repository

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/internal/enumerables"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

type ListLogsOpts struct {
	// (optional) number of logs to skip
	Offset *int

	// (optional) number of logs to return
	Limit *int `validate:"omitnil,min=1,max=10000"`

	// (optional) a list of log levels to filter by
	Levels []string `validate:"omitnil,dive,oneof=INFO ERROR WARN DEBUG"`

	// (optional) a search query
	Search *string

	// (optional) the start time to get logs for
	Since *time.Time

	// (optional) the end time to get logs for
	Until *time.Time

	// (optional) the attempt number to filter for
	Attempt *int32

	// (optional) Order by direction
	OrderByDirection *string `validate:"omitempty,oneof=ASC DESC"`

	// (optional) a list of task external ids to filter by
	TaskExternalIds []uuid.UUID

	// (optional) a list of workflow ids to filter by
	WorkflowIds []uuid.UUID

	// (optional) a list of step ids to filter by
	StepIds []uuid.UUID
}

type CreateLogLineOpts struct {
	TaskExternalId uuid.UUID `validate:"required"`

	TaskId int64

	TaskInsertedAt pgtype.Timestamptz

	// (optional) The time when the log line was created.
	CreatedAt *time.Time

	// (required) The message of the log line.
	Message string `validate:"required,min=1,max=10000"`

	// (optional) The level of the log line.
	Level *string `validate:"omitnil,oneof=INFO ERROR WARN DEBUG"`

	// (optional) The metadata of the log line.
	Metadata []byte

	// The retry count of the log line.
	RetryCount int

	// the workflow id associated with the log line, used for partitioning logs
	WorkflowId uuid.UUID

	// the step id associated with the log line, used for partitioning logs
	StepId uuid.UUID
}

type ListLogLineRow struct {
	*sqlcv1.V1LogLine
	TaskDisplayName string
	TaskExternalId  uuid.UUID
}

type GetLogLinePointMetricsOpts struct {
	StartTimestamp  time.Time `validate:"required"`
	EndTimestamp    time.Time `validate:"required"`
	Search          *string
	Levels          []string `validate:"omitnil,dive,oneof=INFO ERROR WARN DEBUG"`
	TaskExternalIds []uuid.UUID
	StepIds         []uuid.UUID
	WorkflowIds     []uuid.UUID
	BucketInterval  time.Duration `validate:"required"`
}

type LogLineRepository interface {
	ListLogLines(ctx context.Context, tenantId uuid.UUID, opts *ListLogsOpts) ([]*ListLogLineRow, error)

	PutLog(ctx context.Context, tenantId uuid.UUID, opts *CreateLogLineOpts) error

	GetLogLinePointMetrics(ctx context.Context, tenantId uuid.UUID, opts *GetLogLinePointMetricsOpts) ([]*sqlcv1.GetLogLinePointMetricsRow, error)
}

// BulkLogLineRepository is implemented by log stores that can write many lines in one call.
// Callers fall back to LogLineRepository.PutLog per line for stores that do not implement it.
type BulkLogLineRepository interface {
	// PutLogs writes all lines or none of them.
	PutLogs(ctx context.Context, tenantId uuid.UUID, opts []*CreateLogLineOpts) error
}

type logLineRepositoryImpl struct {
	*sharedRepository
}

var _ BulkLogLineRepository = (*logLineRepositoryImpl)(nil)

func newLogLineRepository(s *sharedRepository) LogLineRepository {
	return &logLineRepositoryImpl{
		sharedRepository: s,
	}
}

func (r *logLineRepositoryImpl) ListLogLines(ctx context.Context, tenantId uuid.UUID, opts *ListLogsOpts) ([]*ListLogLineRow, error) {
	db := r.pool.ForTenant(tenantId)

	if err := r.v.Validate(opts); err != nil {
		return nil, err
	}

	queryParams := sqlcv1.ListLogLinesParams{
		Tenantid:         tenantId,
		Orderbydirection: "ASC",
		WorkflowIds:      opts.WorkflowIds,
		StepIds:          opts.StepIds,
	}

	if opts.Search != nil {
		queryParams.Search = sqlchelpers.TextFromStr(*opts.Search)
	}

	if opts.Limit != nil {
		queryParams.Limit = pgtype.Int8{
			Int64: int64(*opts.Limit),
			Valid: true,
		}
	}

	if opts.Offset != nil {
		queryParams.Offset = pgtype.Int8{
			Int64: int64(*opts.Offset),
			Valid: true,
		}
	}

	if opts.Since != nil {
		queryParams.Since = pgtype.Timestamptz{
			Time:  *opts.Since,
			Valid: true,
		}
	}

	if opts.Until != nil {
		queryParams.Until = pgtype.Timestamptz{
			Time:  *opts.Until,
			Valid: true,
		}
	}

	if opts.Levels != nil {
		levels := make([]enums.V1LogLineLevel, len(opts.Levels))
		for i, level := range opts.Levels {
			levels[i] = enums.V1LogLineLevel(level)
		}

		queryParams.Levels = levels
	}

	if opts.OrderByDirection != nil {
		queryParams.Orderbydirection = *opts.OrderByDirection
	}

	if opts.Attempt != nil {
		queryParams.Attempt = pgtype.Int4{
			Int32: *opts.Attempt,
			Valid: true,
		}
	}

	if len(opts.TaskExternalIds) > 0 {
		internalIds, err := r.resolveTaskExternalIds(ctx, tenantId, opts.TaskExternalIds)
		if err != nil {
			return nil, err
		}
		queryParams.TaskIds = internalIds
	}

	logLines, err := r.queries.ListLogLines(ctx, db, queryParams)
	if err != nil {
		return nil, err
	}

	// gather unique task ids, inserted ats to look up associated task external ids
	uniqueTaskIds := enumerables.ToSet(logLines, func(logLine *sqlcv1.V1LogLine) int64 { return logLine.TaskID })

	taskIds := make([]int64, 0, len(uniqueTaskIds))
	for taskId := range uniqueTaskIds {
		taskIds = append(taskIds, taskId)
	}

	// look up associated task external ids
	tasks, err := r.listTasks(ctx, db, tenantId, taskIds)

	if err != nil {
		return nil, err
	}

	// create a map of task id to external id
	taskIdToTask := enumerables.KeyBy(tasks, func(task *sqlcv1.V1Task) int64 { return task.ID })

	// attach task external ids to log lines
	res := make([]*ListLogLineRow, len(logLines))

	for i, logLine := range logLines {
		task, ok := taskIdToTask[logLine.TaskID]

		if !ok {
			continue
		}

		res[i] = &ListLogLineRow{
			V1LogLine:       logLine,
			TaskExternalId:  task.ExternalID,
			TaskDisplayName: task.DisplayName,
		}
	}

	return res, nil
}

func (r *logLineRepositoryImpl) PutLog(ctx context.Context, tenantId uuid.UUID, opts *CreateLogLineOpts) error {
	return r.PutLogs(ctx, tenantId, []*CreateLogLineOpts{opts})
}

func (r *logLineRepositoryImpl) PutLogs(ctx context.Context, tenantId uuid.UUID, opts []*CreateLogLineOpts) error {
	db := r.pool.ForTenant(tenantId)

	// lines without a timestamp share one, so they keep their write order through the id tiebreak
	now := time.Now()
	params := make([]sqlcv1.InsertLogLineParams, 0, len(opts))

	for _, opt := range opts {
		if err := r.v.Validate(opt); err != nil {
			return err
		}

		createdAt := now

		if opt.CreatedAt != nil {
			createdAt = *opt.CreatedAt
		}

		level := enums.V1LogLineLevel("INFO")

		if opt.Level != nil {
			level = enums.V1LogLineLevel(*opt.Level)
		}

		params = append(params, sqlcv1.InsertLogLineParams{
			CreatedAt:      sqlchelpers.TimestamptzFromTime(createdAt),
			TenantID:       tenantId,
			TaskID:         opt.TaskId,
			TaskInsertedAt: opt.TaskInsertedAt,
			Message:        opt.Message,
			RetryCount:     int32(opt.RetryCount), // #nosec G115 -- retry count is engine-bounded, never near int32 range
			Level:          level,
			Metadata:       opt.Metadata,
			WorkflowID:     &opt.WorkflowId,
			StepID:         &opt.StepId,
		})
	}

	_, err := r.queries.InsertLogLine(ctx, db, params)

	return err
}

func (r *logLineRepositoryImpl) GetLogLinePointMetrics(ctx context.Context, tenantId uuid.UUID, opts *GetLogLinePointMetricsOpts) ([]*sqlcv1.GetLogLinePointMetricsRow, error) {
	db := r.pool.ForTenant(tenantId)

	if err := r.v.Validate(opts); err != nil {
		return nil, err
	}

	params := sqlcv1.GetLogLinePointMetricsParams{
		Interval:      durationToPgInterval(opts.BucketInterval),
		Tenantid:      tenantId,
		Createdafter:  sqlchelpers.TimestamptzFromTime(opts.StartTimestamp),
		Createdbefore: sqlchelpers.TimestamptzFromTime(opts.EndTimestamp),
		WorkflowIds:   opts.WorkflowIds,
		StepIds:       opts.StepIds,
	}

	if opts.Search != nil {
		params.Search = sqlchelpers.TextFromStr(*opts.Search)
	}

	if len(opts.Levels) > 0 {
		lvls := make([]enums.V1LogLineLevel, len(opts.Levels))
		for i, l := range opts.Levels {
			lvls[i] = enums.V1LogLineLevel(l)
		}
		params.Levels = lvls
	}

	if len(opts.TaskExternalIds) > 0 {
		internalIds, err := r.resolveTaskExternalIds(ctx, tenantId, opts.TaskExternalIds)
		if err != nil {
			return nil, err
		}
		params.TaskIds = internalIds
	}

	rows, err := r.queries.GetLogLinePointMetrics(ctx, db, params)
	if err != nil {
		return nil, err
	}

	return rows, nil
}

func (r *logLineRepositoryImpl) resolveTaskExternalIds(ctx context.Context, tenantId uuid.UUID, externalIds []uuid.UUID) ([]int64, error) {
	db := r.pool.ForTenant(tenantId)

	tasks, err := r.queries.FlattenExternalIds(ctx, db, sqlcv1.FlattenExternalIdsParams{
		Tenantid:    tenantId,
		Externalids: externalIds,
	})
	if err != nil {
		return nil, err
	}

	ids := make([]int64, len(tasks))
	for i, t := range tasks {
		ids[i] = t.ID
	}
	return ids, nil
}
