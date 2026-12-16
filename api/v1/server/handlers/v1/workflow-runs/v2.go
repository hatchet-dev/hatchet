package workflowruns

import (
	"cmp"
	"context"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/authz"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/apierrors"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"

	transformers "github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v1"
)

// The v2 path of the workflow run handlers (docs/plans/v2-phase1/05b-olap-core.md): a tenant on the
// v2 engine is served from the v2 OLAP repository, which reads the core views and the log for a GET
// and the OLAP core tables plus the log's tail for a LIST. Each handler splits at its top, after
// auth; the v1 path is unchanged.

// isV2 reports whether the tenant is served by the v2 engine.
func (t *V1WorkflowRunsService) isV2(ctx context.Context, tenantID uuid.UUID) bool {
	return t.config.V2 != nil && t.config.V2.Tenants().IsV2(ctx, tenantID)
}

// v2Statuses maps the v1 readable statuses of a filter to the v2 OLAP statuses; EVICTED has no v2
// counterpart. ok is false when the filter named only statuses v2 cannot match.
func v2Statuses(statuses []enums.V1ReadableStatusOlap) (out []sqlcv2.V2OlapRunStatus, ok bool) {
	for _, s := range statuses {
		if s == enums.V1ReadableStatusOlapEVICTED {
			continue
		}

		out = append(out, sqlcv2.V2OlapRunStatus(s))
	}

	return out, len(statuses) == 0 || len(out) > 0
}

// v2Metadata is the key:value filters as a map (the v1 parsing, additionalMetadataFromFilters).
func v2Metadata(filters *[]string) map[string]string {
	if filters == nil {
		return nil
	}

	out := make(map[string]string)

	for _, v := range *filters {
		kv := strings.SplitN(v, ":", 2)

		if len(kv) == 2 {
			out[kv[0]] = kv[1]
		}
	}

	return out
}

// v2ListOpts is the v2 list options of the v1 filters; ok is false when nothing can match.
func v2ListOpts(filters workflowRunFilters, onlyTasks bool, limit, offset int64) (repov2.ListRunsOpts, bool) {
	statuses, ok := v2Statuses(filters.Statuses)
	metadata := v2Metadata(filters.AdditionalMetadata)
	// v1 defaults to OR past one pair unless the operator says AND
	anyOf := len(metadata) > 1 && (filters.AdditionalMetadataOperator == nil || *filters.AdditionalMetadataOperator != gen.AND)

	opts := repov2.ListRunsOpts{
		Since:                 filters.Since,
		Until:                 filters.Until,
		OnlyTasks:             onlyTasks,
		Statuses:              statuses,
		TaskVersionIDs:        workflowIdsFromFilters(filters),
		AdditionalMetadata:    metadata,
		AdditionalMetadataAny: anyOf,
		TriggeringEventID:     filters.TriggeringEventExternalId,
		Limit:                 limit,
		Offset:                offset,
	}

	if filters.IdempotencyKeys != nil {
		opts.IdempotencyKeys = *filters.IdempotencyKeys
	}

	// as v1: the worker filter is the task list's, the parent filter the run list's
	if onlyTasks {
		opts.WorkerID = filters.WorkerId
	} else {
		opts.ParentTaskID = filters.ParentTaskExternalId
	}

	return opts, ok
}

func (t *V1WorkflowRunsService) listV2(ctx context.Context, request gen.V1WorkflowRunListRequestObject, tenantID uuid.UUID, includePayloads, canViewPayloads bool) (gen.V1WorkflowRunListResponseObject, error) {
	var (
		limit  int64 = 50
		offset int64
	)

	if request.Params.Limit != nil {
		limit = *request.Params.Limit
	}

	if request.Params.Offset != nil {
		offset = *request.Params.Offset
	}

	filters, err := workflowRunFiltersFromListParams(request.Params)

	if err != nil {
		return gen.V1WorkflowRunList400JSONResponse(apierrors.NewAPIErrors(err.Error())), nil
	}

	if includePayloads && limit > v1.MaxTasksWithPayloads {
		return gen.V1WorkflowRunList400JSONResponse(apierrors.NewAPIErrors(v1.ErrTooManyTasksWithPayloads.Error())), nil
	}

	opts, ok := v2ListOpts(filters, request.Params.OnlyTasks, limit, offset)
	opts.IncludeTotal = includeNumPages(request.Params)
	olap := t.config.V2.OLAP()

	var (
		runs  []*repov2.RunRow
		total int64
	)

	if ok {
		runs, total, err = olap.ListRuns(ctx, tenantID, opts)

		if err != nil {
			return nil, err
		}
	}

	// a DAG run's tasks ride along as its children, as the v1 run list nests them, and roll its
	// status up
	children := make(map[uuid.UUID][]gen.V1TaskSummary)
	steps := make(map[uuid.UUID][]*repov2.RunRow)

	if !request.Params.OnlyTasks {
		var dagIDs []uuid.UUID

		for _, run := range runs {
			if run.IsDAG {
				dagIDs = append(dagIDs, run.ID)
			}
		}

		if len(dagIDs) > 0 {
			rows, err := olap.ListChildren(ctx, tenantID, dagIDs)

			if err != nil {
				return nil, err
			}

			if includePayloads {
				if err := olap.ReadPayloads(ctx, rows, true, true); err != nil {
					return nil, err
				}
			}

			for _, row := range rows {
				steps[*row.ParentTaskID] = append(steps[*row.ParentTaskID], row)
				children[*row.ParentTaskID] = append(children[*row.ParentTaskID], transformers.V2RunToTaskSummary(row, nil, 0, transformers.WithPayloads(canViewPayloads)))
			}
		}

		for _, run := range runs {
			repov2.RollupDAGStatus(run, steps[run.ID])
		}
	}

	if includePayloads {
		if err := olap.ReadPayloads(ctx, runs, true, true); err != nil {
			return nil, err
		}
	}

	// how many children each run spawned (the dashboard expands a run on it)
	ids := make([]uuid.UUID, 0, len(runs))

	for _, run := range runs {
		ids = append(ids, run.ID)
	}

	spawned, err := olap.CountChildren(ctx, tenantID, ids)

	if err != nil {
		return nil, err
	}

	rows := make([]gen.V1TaskSummary, 0, len(runs))

	for _, run := range runs {
		rows = append(rows, transformers.V2RunToTaskSummary(run, children[run.ID], spawned[run.ID], transformers.WithPayloads(canViewPayloads)))
	}

	return gen.V1WorkflowRunList200JSONResponse(gen.V1TaskSummaryList{
		Rows:       rows,
		Pagination: transformers.V2Pagination(total, limit, offset),
	}), nil
}

func (t *V1WorkflowRunsService) countV2(ctx context.Context, tenantID uuid.UUID, filters workflowRunFilters, onlyTasks bool) (int, error) {
	opts, ok := v2ListOpts(filters, onlyTasks, 1, 0)
	opts.IncludeTotal = true

	if !ok {
		return 0, nil
	}

	_, total, err := t.config.V2.OLAP().ListRuns(ctx, tenantID, opts)

	return int(total), err
}

func (t *V1WorkflowRunsService) displayNamesV2(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) (gen.V1WorkflowRunDisplayNamesListResponseObject, error) {
	runs, err := t.config.V2.OLAP().ListRunsByIDs(ctx, tenantID, ids)

	if err != nil {
		return nil, err
	}

	rows := make([]gen.V1WorkflowRunDisplayName, 0, len(runs))

	for _, run := range runs {
		createdAt := run.CreatedAt()
		rows = append(rows, gen.V1WorkflowRunDisplayName{
			DisplayName: run.APIDisplayName(),
			Metadata:    gen.APIResourceMeta{Id: run.ID.String(), CreatedAt: createdAt, UpdatedAt: createdAt},
		})
	}

	return gen.V1WorkflowRunDisplayNamesList200JSONResponse(gen.V1WorkflowRunDisplayNameList{
		Rows:       rows,
		Pagination: gen.PaginationResponse{},
	}), nil
}

func (t *V1WorkflowRunsService) externalIDsV2(ctx context.Context, tenantID uuid.UUID, request gen.V1WorkflowRunExternalIdsListRequestObject) (gen.V1WorkflowRunExternalIdsListResponseObject, error) {
	statuses, err := olapStatuses(request.Params.Statuses, request.Params.RunningFilter)

	if err != nil {
		return gen.V1WorkflowRunExternalIdsList400JSONResponse(apierrors.NewAPIErrors(err.Error())), nil
	}

	v2s, ok := v2Statuses(statuses)

	if !ok {
		return gen.V1WorkflowRunExternalIdsList200JSONResponse([]uuid.UUID{}), nil
	}

	opts := repov2.ListRunsOpts{
		Since:              request.Params.Since,
		Until:              request.Params.Until,
		Statuses:           v2s,
		AdditionalMetadata: v2Metadata(request.Params.AdditionalMetadata),
	}

	if request.Params.WorkflowIds != nil {
		opts.TaskVersionIDs = *request.Params.WorkflowIds
	}

	ids, err := t.config.V2.OLAP().ListRunIDs(ctx, tenantID, opts)

	if err != nil {
		return nil, err
	}

	if ids == nil {
		ids = []uuid.UUID{}
	}

	return gen.V1WorkflowRunExternalIdsList200JSONResponse(ids), nil
}

// v2Run is the run the populator put in the context when the tenant is on v2, nil otherwise.
func v2Run(ctx echo.Context) *repov2.RunRow {
	run, _ := ctx.Get("v1-workflow-run").(*repov2.RunRow)
	return run
}

// tasksOf is the tasks of a run as the details list them: the run itself for a task, the children
// for a DAG (whose status they roll up); with the payloads when asked.
func (t *V1WorkflowRunsService) tasksOf(ctx context.Context, run *repov2.RunRow, payloads bool) ([]*repov2.RunRow, error) {
	olap := t.config.V2.OLAP()
	tasks := []*repov2.RunRow{run}

	if run.IsDAG {
		children, err := olap.ListChildren(ctx, run.TenantID, []uuid.UUID{run.ID})

		if err != nil {
			return nil, err
		}

		tasks = children
		repov2.RollupDAGStatus(run, children)
	}

	if payloads {
		if err := olap.ReadPayloads(ctx, tasks, true, true); err != nil {
			return nil, err
		}
	}

	return tasks, nil
}

// taskEventsOf is the run's activity: the timelines of its tasks merged by log id, and for a DAG
// run its own topic too (the run is a task whose steps are its children; the union of their topics
// is what the run did, in the order the log has it).
func (t *V1WorkflowRunsService) taskEventsOf(ctx context.Context, run *repov2.RunRow, tasks []*repov2.RunRow, payloads bool) ([]gen.V1TaskEvent, error) {
	var out []gen.V1TaskEvent

	if run.IsDAG {
		tasks = append([]*repov2.RunRow{run}, tasks...)
	}

	for _, task := range tasks {
		events, err := t.config.V2.OLAP().ListTaskEvents(ctx, task, payloads)

		if err != nil {
			return nil, err
		}

		out = append(out, transformers.V2TaskEventsToGen(events, task, transformers.WithPayloads(payloads))...)
	}

	sort.SliceStable(out, func(i, j int) bool { return out[i].Id < out[j].Id })

	if out == nil {
		out = []gen.V1TaskEvent{}
	}

	return out, nil
}

// shapeOf is the run's shape: its DAG version's steps bound to its tasks, or the one item of a
// single task.
func (t *V1WorkflowRunsService) shapeOf(ctx context.Context, run *repov2.RunRow, tasks []*repov2.RunRow) ([]gen.WorkflowRunShapeItemForWorkflowRunDetails, error) {
	if !run.IsDAG {
		return []gen.WorkflowRunShapeItemForWorkflowRunDetails{{
			StepId:          run.TaskVersionID,
			TaskExternalId:  run.ID,
			TaskName:        cmp.Or(run.TaskName, run.DisplayName),
			ChildrenStepIds: []uuid.UUID{},
		}}, nil
	}

	steps, err := t.config.V2.OLAP().GetShape(ctx, run.TaskVersionID)

	if err != nil {
		return nil, err
	}

	byVersion := make(map[uuid.UUID]uuid.UUID, len(tasks))

	for _, task := range tasks {
		byVersion[task.TaskVersionID] = task.ID
	}

	children := make(map[uuid.UUID][]uuid.UUID)

	for _, step := range steps {
		for _, parent := range step.ParentIDs {
			children[parent] = append(children[parent], step.TaskVersionID)
		}
	}

	out := make([]gen.WorkflowRunShapeItemForWorkflowRunDetails, 0, len(steps))

	for _, step := range steps {
		ids := children[step.TaskVersionID]

		if ids == nil {
			ids = []uuid.UUID{}
		}

		out = append(out, gen.WorkflowRunShapeItemForWorkflowRunDetails{
			StepId:          step.TaskVersionID,
			TaskExternalId:  byVersion[step.TaskVersionID],
			TaskName:        step.ReadableID,
			ChildrenStepIds: ids,
		})
	}

	return out, nil
}

func (t *V1WorkflowRunsService) getV2(ctx echo.Context, run *repov2.RunRow) (gen.V1WorkflowRunGetResponseObject, error) {
	reqCtx := ctx.Request().Context()
	payloads := authz.CanViewPayloads(ctx)

	if payloads {
		if err := t.config.V2.OLAP().ReadPayloads(reqCtx, []*repov2.RunRow{run}, true, true); err != nil {
			return nil, err
		}
	}

	tasks, err := t.tasksOf(reqCtx, run, payloads)

	if err != nil {
		return nil, err
	}

	taskEvents, err := t.taskEventsOf(reqCtx, run, tasks, payloads)

	if err != nil {
		return nil, err
	}

	shape, err := t.shapeOf(reqCtx, run, tasks)

	if err != nil {
		return nil, err
	}

	ids := make([]uuid.UUID, 0, len(tasks))

	for _, task := range tasks {
		ids = append(ids, task.ID)
	}

	spawned, err := t.config.V2.OLAP().CountChildren(reqCtx, run.TenantID, ids)

	if err != nil {
		return nil, err
	}

	rows := make([]gen.V1TaskSummary, 0, len(tasks))

	for _, task := range tasks {
		rows = append(rows, transformers.V2RunToTaskSummary(task, nil, spawned[task.ID], transformers.WithPayloads(payloads)))
	}

	workflowConfig := make(map[string]interface{})

	return gen.V1WorkflowRunGet200JSONResponse(gen.V1WorkflowRunDetails{
		Run:            transformers.V2RunToWorkflowRun(run, transformers.WithPayloads(payloads)),
		Shape:          shape,
		TaskEvents:     taskEvents,
		Tasks:          rows,
		WorkflowConfig: &workflowConfig,
	}), nil
}

func (t *V1WorkflowRunsService) taskEventsV2(ctx echo.Context, run *repov2.RunRow) (gen.V1WorkflowRunTaskEventsListResponseObject, error) {
	reqCtx := ctx.Request().Context()
	payloads := authz.CanViewPayloads(ctx)

	tasks, err := t.tasksOf(reqCtx, run, false)

	if err != nil {
		return nil, err
	}

	events, err := t.taskEventsOf(reqCtx, run, tasks, payloads)

	if err != nil {
		return nil, err
	}

	return gen.V1WorkflowRunTaskEventsList200JSONResponse(gen.V1TaskEventList{
		Rows:       &events,
		Pagination: &gen.PaginationResponse{},
	}), nil
}

func (t *V1WorkflowRunsService) timingsV2(ctx echo.Context, run *repov2.RunRow, depth int32) (gen.V1WorkflowRunGetTimingsResponseObject, error) {
	reqCtx := ctx.Request().Context()

	type level struct {
		depth int
		row   *repov2.RunRow
	}

	all := []level{{0, run}}
	byParent := make(map[uuid.UUID][]*repov2.RunRow)
	parents := []uuid.UUID{run.ID}
	listed := 0

	// the spawn tree, one level per depth, through the children index
	for d := 1; d <= int(depth) && len(parents) > 0; d++ {
		children, err := t.config.V2.OLAP().ListChildren(reqCtx, run.TenantID, parents)

		if err != nil {
			return nil, err
		}

		listed = d
		parents = parents[:0]

		for _, child := range children {
			all = append(all, level{d, child})
			byParent[*child.ParentTaskID] = append(byParent[*child.ParentTaskID], child)
			parents = append(parents, child.ID)
		}
	}

	// a DAG's status is its steps' (RollupDAGStatus): the level below it, listed for the status alone
	// when the tree stops at the DAG
	var boundary []uuid.UUID

	for _, l := range all {
		if l.depth == listed && l.row.IsDAG {
			boundary = append(boundary, l.row.ID)
		}
	}

	if len(boundary) > 0 {
		steps, err := t.config.V2.OLAP().ListChildren(reqCtx, run.TenantID, boundary)

		if err != nil {
			return nil, err
		}

		for _, step := range steps {
			byParent[*step.ParentTaskID] = append(byParent[*step.ParentTaskID], step)
		}
	}

	rows := make([]gen.V1TaskTiming, 0, len(all))

	for _, l := range all {
		repov2.RollupDAGStatus(l.row, byParent[l.row.ID])
		rows = append(rows, transformers.V2RunToTaskTiming(l.row, l.depth))
	}

	return gen.V1WorkflowRunGetTimings200JSONResponse(gen.V1TaskTimingList{Rows: DFSOrder(rows)}), nil
}
