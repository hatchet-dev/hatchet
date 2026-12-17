package workflowruns

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/authz"
	v1handlers "github.com/hatchet-dev/hatchet/api/v1/server/handlers/v1"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/pkg/analytics"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"

	transformers "github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v1"
	transformersv2 "github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v2"
)

func (t *V1WorkflowRunsService) V1WorkflowRunGet(ctx echo.Context, request gen.V1WorkflowRunGetRequestObject) (gen.V1WorkflowRunGetResponseObject, error) {
	tenant := ctx.Get("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	if details, ok := ctx.Get("v1-workflow-run").(*repov2.RunDetails); ok {
		out := workflowRunDetailsV2(details, authz.CanViewPayloads(ctx))

		for _, task := range details.Tasks {
			events, err := t.config.V2.Views().ListTaskEvents(ctx.Request().Context(), details.TenantID, task.ID)

			if err != nil {
				return nil, err
			}

			out.TaskEvents = append(out.TaskEvents, transformersv2.TaskEvents(task.DisplayName, events)...)
		}

		return gen.V1WorkflowRunGet200JSONResponse(*out), nil
	}

	rawWorkflowRun := ctx.Get("v1-workflow-run").(*v1.V1WorkflowRunPopulator)

	if ts := rawWorkflowRun.WorkflowRun.CreatedAt; ts.Valid && v1handlers.IsBeforeRetention(ts.Time, tenant.DataRetentionPeriod) {
		t.config.Analytics.Count(ctx.Request().Context(), analytics.WorkflowRun, analytics.Get, analytics.Properties{
			"outside_retention": true,
		})
	}

	requestContext := ctx.Request().Context()

	includeOrchestratorEvents := request.Params.IncludeOrchestratorEvents != nil && *request.Params.IncludeOrchestratorEvents

	details, err := t.getWorkflowRunDetails(
		requestContext,
		tenantId,
		rawWorkflowRun,
		authz.CanViewPayloads(ctx),
		includeOrchestratorEvents,
	)

	if err != nil {
		return nil, err
	}

	return gen.V1WorkflowRunGet200JSONResponse(
		*details,
	), nil
}

func (t *V1WorkflowRunsService) getWorkflowRunDetails(
	ctx context.Context,
	tenantId uuid.UUID,
	rawWorkflowRun *v1.V1WorkflowRunPopulator,
	includePayloads bool,
	includeOrchestratorEvents bool,
) (*gen.V1WorkflowRunDetails, error) {
	workflowRun := rawWorkflowRun.WorkflowRun
	taskMetadata := rawWorkflowRun.TaskMetadata
	workflowRunId := workflowRun.ExternalID

	taskRunEvents, err := t.config.V1.OLAP().ListTaskRunEventsByWorkflowRunId(
		ctx,
		tenantId,
		workflowRunId,
		includeOrchestratorEvents,
	)

	if err != nil {
		return nil, err
	}

	tasks, err := t.config.V1.OLAP().ListTasksByIdAndInsertedAt(
		ctx,
		tenantId,
		taskMetadata,
		includePayloads,
	)

	if err != nil {
		return nil, err
	}

	stepIdToTaskExternalId := make(map[uuid.UUID]uuid.UUID)

	for _, task := range tasks {
		stepIdToTaskExternalId[task.StepID] = task.ExternalID
	}

	shape, err := t.config.V1.Workflows().GetWorkflowShape(
		ctx, workflowRun.WorkflowVersionId,
	)

	if err != nil {
		return nil, err
	}

	var workflowVersion *sqlcv1.GetWorkflowVersionByIdRow

	workflowVersion, _, _, _, _, _, err = t.config.V1.Workflows().GetWorkflowVersionWithTriggers(ctx, tenantId, workflowRun.WorkflowVersionId)

	// a workflow version or the workflow itself may be deleted but we still want to return the workflow run details
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	result, err := transformers.ToWorkflowRunDetails(taskRunEvents, workflowRun, shape, tasks, stepIdToTaskExternalId, workflowVersion, transformers.WithPayloads(includePayloads))

	if err != nil {
		return nil, err
	}

	return &result, nil
}
