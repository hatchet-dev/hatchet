package tasks

import (
	"context"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/authz"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"

	transformers "github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v1"
)

// The v2 path of the task handlers (docs/plans/v2-phase1/05b-olap-core.md): the task comes from
// the core views through the populator, its timeline from its topic, the metrics from the OLAP core
// tables plus the tail. Each handler splits at its top, after auth; the v1 path is unchanged.

func (t *TasksService) isV2(ctx context.Context, tenantID uuid.UUID) bool {
	return t.config.V2 != nil && t.config.V2.Tenants().IsV2(ctx, tenantID)
}

// v2Task is the task the populator put in the context when the tenant is on v2, nil otherwise.
func v2Task(ctx echo.Context) *repov2.RunRow {
	run, _ := ctx.Get("task").(*repov2.RunRow)
	return run
}

func (t *TasksService) getV2(ctx echo.Context, run *repov2.RunRow) (gen.V1TaskGetResponseObject, error) {
	payloads := authz.CanViewPayloads(ctx)

	if payloads {
		if err := t.config.V2.OLAP().ReadPayloads(ctx.Request().Context(), []*repov2.RunRow{run}, true, true); err != nil {
			return nil, err
		}
	}

	spawned, err := t.config.V2.OLAP().CountChildren(ctx.Request().Context(), run.TenantID, []uuid.UUID{run.ID})

	if err != nil {
		return nil, err
	}

	return gen.V1TaskGet200JSONResponse(transformers.V2RunToTaskSummary(run, nil, spawned[run.ID], transformers.WithPayloads(payloads))), nil
}

func (t *TasksService) eventsV2(ctx echo.Context, run *repov2.RunRow, limit, offset *int64) (gen.V1TaskEventListResponseObject, error) {
	events, err := t.config.V2.OLAP().ListTaskEvents(ctx.Request().Context(), run, false)

	if err != nil {
		return nil, err
	}

	rows := transformers.V2TaskEventsToGen(events, run)

	// v1 orders the timeline newest first and pages it
	slices.Reverse(rows)

	var (
		lim int64 = 50
		off int64
	)

	if limit != nil && *limit > 0 {
		lim = *limit
	}

	if offset != nil && *offset > 0 {
		off = *offset
	}

	if int(off) < len(rows) {
		rows = rows[off:]
	} else {
		rows = []gen.V1TaskEvent{}
	}

	if int(lim) < len(rows) {
		rows = rows[:lim]
	}

	return gen.V1TaskEventList200JSONResponse(gen.V1TaskEventList{
		Rows:       &rows,
		Pagination: &gen.PaginationResponse{},
	}), nil
}

func (t *TasksService) statusMetricsV2(ctx context.Context, tenantID uuid.UUID, request gen.V1TaskListStatusMetricsRequestObject) (gen.V1TaskListStatusMetricsResponseObject, error) {
	opts := repov2.ListRunsOpts{Since: request.Params.Since, Until: request.Params.Until}

	if request.Params.WorkflowIds != nil {
		opts.TaskVersionIDs = *request.Params.WorkflowIds
	}

	counts, err := t.config.V2.OLAP().StatusCounts(ctx, tenantID, opts)

	if err != nil {
		return nil, err
	}

	statuses := []gen.V1TaskStatus{
		enums.V1TaskStatusCANCELLED,
		enums.V1TaskStatusCOMPLETED,
		enums.V1TaskStatusFAILED,
		enums.V1TaskStatusQUEUED,
		enums.V1TaskStatusRUNNING,
	}

	out := make([]gen.V1TaskRunMetric, 0, len(statuses))

	for _, status := range statuses {
		count := int(counts[sqlcv2.V2OlapRunStatus(status)])
		metric := gen.V1TaskRunMetric{Count: count, Status: status}

		// as v1: RUNNING counts the evicted tasks too, told apart in the detail
		if status == enums.V1TaskStatusRUNNING {
			evicted := int(counts[sqlcv2.V2OlapRunStatusEVICTED])
			metric.Count = count + evicted
			metric.RunningDetailCount = &gen.V1RunningDetailCount{Evicted: evicted, OnWorker: count}
		}

		out = append(out, metric)
	}

	return gen.V1TaskListStatusMetrics200JSONResponse(out), nil
}

func (t *TasksService) pointMetricsV2(ctx context.Context, tenantID uuid.UUID, lowerBound, upperBound time.Time, bucket time.Duration) (gen.V1TaskGetPointMetricsResponseObject, error) {
	points, err := t.config.V2.OLAP().PointMetrics(ctx, tenantID, lowerBound, upperBound, bucket)

	if err != nil {
		return nil, err
	}

	metrics := make([]gen.V1TaskPointMetric, 0, len(points))

	for _, p := range points {
		metrics = append(metrics, gen.V1TaskPointMetric{Time: p.Time, SUCCEEDED: int(p.Succeeded), FAILED: int(p.Failed)})
	}

	converted := fillMissingMinutesWithZero(lowerBound, upperBound, metrics, bucket)

	return gen.V1TaskGetPointMetrics200JSONResponse{Results: &converted}, nil
}

// listLogsV2 is the task's log page from v2_log_line (05b-olap-core.md "Log lines"), v1's filters
// and response shape; the page is not counted (v1 returns zero pages too).
func (t *TasksService) listLogsV2(ctx echo.Context, run *repov2.RunRow, request gen.V1LogLineListRequestObject) (gen.V1LogLineListResponseObject, error) {
	opts := repov2.ListLogLinesOpts{TaskIDs: []uuid.UUID{run.ID}, Since: request.Params.Since, Until: request.Params.Until, Search: request.Params.Search, Limit: 50}

	if request.Params.Limit != nil {
		opts.Limit = *request.Params.Limit
	}

	if request.Params.Levels != nil {
		for _, level := range *request.Params.Levels {
			opts.Levels = append(opts.Levels, string(level))
		}
	}

	if request.Params.OrderByDirection != nil && *request.Params.OrderByDirection == gen.V1LogLineOrderByDirectionDESC {
		opts.Descending = true
	}

	if request.Params.Attempt != nil {
		attempt := int32(*request.Params.Attempt) // nolint:gosec
		opts.Attempt = &attempt
	}

	lines, err := t.config.V2.OLAP().ListLogLines(ctx.Request().Context(), run.TenantID, opts)

	if err != nil {
		return nil, err
	}

	rows := make([]gen.V1LogLine, 0, len(lines))
	payloads := transformers.WithPayloads(authz.CanViewPayloads(ctx))

	for _, line := range lines {
		rows = append(rows, *transformers.V2LogLineToGen(line, payloads))
	}

	var zero int64

	return gen.V1LogLineList200JSONResponse(gen.V1LogLineList{
		Rows:       &rows,
		Pagination: &gen.PaginationResponse{NumPages: &zero, CurrentPage: &zero, NextPage: &zero},
	}), nil
}

func (t *TasksService) dagChildrenV2(ctx echo.Context, tenantID uuid.UUID, dagIDs []uuid.UUID) (gen.V1DagListTasksResponseObject, error) {
	rows, err := t.config.V2.OLAP().ListChildren(ctx.Request().Context(), tenantID, dagIDs)

	if err != nil {
		return nil, err
	}

	payloads := authz.CanViewPayloads(ctx)
	byDAG := make(map[uuid.UUID][]gen.V1TaskSummary)

	for _, row := range rows {
		byDAG[*row.ParentTaskID] = append(byDAG[*row.ParentTaskID], transformers.V2RunToTaskSummary(row, nil, 0, transformers.WithPayloads(payloads)))
	}

	out := make([]gen.V1DagChildren, 0, len(dagIDs))

	for _, id := range dagIDs {
		dagID := id
		children := byDAG[id]

		if children == nil {
			children = []gen.V1TaskSummary{}
		}

		out = append(out, gen.V1DagChildren{DagId: &dagID, Children: &children})
	}

	return gen.V1DagListTasks200JSONResponse(out), nil
}
