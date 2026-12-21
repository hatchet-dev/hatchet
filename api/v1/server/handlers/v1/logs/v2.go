package logs

import (
	"context"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/authz"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/pkg/analytics"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"

	transformers "github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v1"
)

// The v2 path of the tenant log handlers (docs/plans/v2-phase1/05b-olap-core.md "Log lines"): a
// tenant on the v2 engine reads v2_log_line and its minute aggregate through the v2 OLAP
// repository, in v1's response shapes. Each handler splits after it parsed v1's filters; the v1
// path is unchanged. workflow_ids and step_ids both name task versions in v2 (a step's version is
// its task version); the repository expands a workflow to its DAG's steps and applies both.

func (t *LogsService) isV2(ctx context.Context, tenantID uuid.UUID) bool {
	return t.config.V2 != nil && t.config.V2.Tenants().IsV2(ctx, tenantID)
}

func (t *LogsService) listV2(ctx echo.Context, reqCtx context.Context, tenantID uuid.UUID, opts *v1.ListLogsOpts) (gen.V1TenantLogLineListResponseObject, error) {
	v2opts := repov2.ListLogLinesOpts{
		TaskIDs:     opts.TaskExternalIds,
		WorkflowIDs: opts.WorkflowIds,
		StepIDs:     opts.StepIds,
		Levels:      opts.Levels,
		Search:      opts.Search,
		Since:       opts.Since,
		Until:       opts.Until,
		Attempt:     opts.Attempt,
		Descending:  opts.OrderByDirection != nil && *opts.OrderByDirection == "DESC",
	}

	t.config.Analytics.Count(reqCtx, analytics.Log, analytics.List, analytics.Properties{
		"has_search":            opts.Search != nil,
		"has_levels":            len(opts.Levels) > 0,
		"has_task_external_ids": len(opts.TaskExternalIds) > 0,
		"has_workflow_ids":      len(opts.WorkflowIds) > 0,
		"has_step_ids":          len(opts.StepIds) > 0,
	})

	if opts.Limit != nil {
		v2opts.Limit = int64(*opts.Limit)
	}

	lines, err := t.config.V2.OLAP().ListLogLines(reqCtx, tenantID, v2opts)

	if err != nil {
		return nil, err
	}

	rows := make([]gen.V1LogLine, 0, len(lines))
	payloads := transformers.WithPayloads(authz.CanViewPayloads(ctx))

	for _, line := range lines {
		rows = append(rows, *transformers.V2LogLineToGen(line, payloads))
	}

	var zero int64

	return gen.V1TenantLogLineList200JSONResponse(gen.V1LogLineList{
		Rows:       &rows,
		Pagination: &gen.PaginationResponse{NumPages: &zero, CurrentPage: &zero, NextPage: &zero},
	}), nil
}

func (t *LogsService) pointMetricsV2(ctx context.Context, tenantID uuid.UUID, opts *v1.GetLogLinePointMetricsOpts) (gen.V1TenantLogLineGetPointMetricsResponseObject, error) {
	t.config.Analytics.Count(ctx, analytics.Log, analytics.Get, analytics.Properties{
		"has_search":            opts.Search != nil,
		"has_levels":            len(opts.Levels) > 0,
		"has_task_external_ids": len(opts.TaskExternalIds) > 0,
		"has_workflow_ids":      len(opts.WorkflowIds) > 0,
		"has_step_ids":          len(opts.StepIds) > 0,
	})

	points, err := t.config.V2.OLAP().LogPointMetrics(ctx, tenantID, repov2.LogPointMetricsOpts{
		Since:       opts.StartTimestamp,
		Until:       opts.EndTimestamp,
		Bucket:      opts.BucketInterval,
		Levels:      opts.Levels,
		Search:      opts.Search,
		TaskIDs:     opts.TaskExternalIds,
		WorkflowIDs: opts.WorkflowIds,
		StepIDs:     opts.StepIds,
	})

	if err != nil {
		return nil, err
	}

	metrics := make([]gen.V1LogsPointMetric, 0, len(points))

	for _, p := range points {
		metrics = append(metrics, gen.V1LogsPointMetric{Time: p.Time, DEBUG: int(p.Debug), INFO: int(p.Info), WARN: int(p.Warn), ERROR: int(p.Error)})
	}

	filled := fillMissingLogBuckets(opts.StartTimestamp, opts.EndTimestamp, metrics, opts.BucketInterval)

	return gen.V1TenantLogLineGetPointMetrics200JSONResponse{Results: &filled}, nil
}
