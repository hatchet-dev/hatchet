package tasks

import (
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/authz"
	v1handlers "github.com/hatchet-dev/hatchet/api/v1/server/handlers/v1"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/pkg/analytics"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"

	transformers "github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v1"
	transformersv2 "github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

func (t *TasksService) V1TaskGet(ctx echo.Context, request gen.V1TaskGetRequestObject) (gen.V1TaskGetResponseObject, error) {
	taskInterface := ctx.Get("task")

	if taskInterface == nil {
		return gen.V1TaskGet404JSONResponse{
			Errors: []gen.APIError{
				{
					Description: "task not found",
				},
			},
		}, nil
	}

	if details, ok := taskInterface.(*repov2.RunDetails); ok {
		return gen.V1TaskGet200JSONResponse(transformersv2.RunSummary(details.TenantID, details.Run, authz.CanViewPayloads(ctx))), nil
	}

	task, ok := taskInterface.(*sqlcv1.V1TasksOlap)

	if !ok {
		return nil, echo.NewHTTPError(500, "Task type assertion failed")
	}

	tenant := ctx.Get("tenant").(*sqlcv1.Tenant)
	if ts := task.InsertedAt; ts.Valid && v1handlers.IsBeforeRetention(ts.Time, tenant.DataRetentionPeriod) {
		t.config.Analytics.Count(ctx.Request().Context(), analytics.TaskRun, analytics.Get, analytics.Properties{
			"outside_retention": true,
		})
	}

	attempt := request.Params.Attempt

	var retryCount *int

	if attempt != nil {
		count := *attempt - 1
		retryCount = &count
	}

	if retryCount != nil && *retryCount < 0 {
		return nil, echo.NewHTTPError(400, "Attempt must be greater than 0")
	}

	taskWithData, workflowRunExternalId, err := t.config.V1.OLAP().ReadTaskRunData(
		ctx.Request().Context(),
		task.TenantID,
		task.ID,
		task.InsertedAt,
		retryCount,
	)

	if err != nil {
		return nil, err
	}

	var workflowVersion *sqlcv1.GetWorkflowVersionByIdRow

	workflowVersion, _, _, _, _, _, err = t.config.V1.Workflows().GetWorkflowVersionWithTriggers(ctx.Request().Context(), task.TenantID, taskWithData.WorkflowVersionID)

	// a workflow version or the workflow itself may be deleted but we still want to return the task details
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	result := transformers.ToTask(taskWithData, workflowRunExternalId, workflowVersion, transformers.WithPayloads(authz.CanViewPayloads(ctx)))

	return gen.V1TaskGet200JSONResponse(
		result,
	), nil
}
