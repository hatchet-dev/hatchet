package workflowruns

import (
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/authz"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"

	transformers "github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v1"
)

func (t *V1WorkflowRunsService) V1WorkflowRunTaskEventsList(ctx echo.Context, request gen.V1WorkflowRunTaskEventsListRequestObject) (gen.V1WorkflowRunTaskEventsListResponseObject, error) {
	tenant := ctx.Get("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	if run := v2Run(ctx); run != nil {
		return t.taskEventsV2(ctx, run)
	}

	rawWorkflowRun := ctx.Get("v1-workflow-run").(*v1.V1WorkflowRunPopulator)

	workflowRun := rawWorkflowRun.WorkflowRun

	taskRunEvents, err := t.config.V1.OLAP().ListTaskRunEventsByWorkflowRunId(
		ctx.Request().Context(),
		tenantId,
		workflowRun.ExternalID,
		false,
	)

	if err != nil {
		return nil, err
	}

	result := transformers.ToWorkflowRunTaskRunEventsMany(taskRunEvents, transformers.WithPayloads(authz.CanViewPayloads(ctx)))

	// Search for api errors to see how we handle errors in other cases
	return gen.V1WorkflowRunTaskEventsList200JSONResponse(
		result,
	), nil
}
