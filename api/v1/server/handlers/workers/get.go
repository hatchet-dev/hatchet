package workers

import (
	"fmt"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	transformersv1 "github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

func (t *WorkerService) WorkerGet(ctx echo.Context, request gen.WorkerGetRequestObject) (gen.WorkerGetResponseObject, error) {
	tenant := ctx.Get("tenant").(*sqlcv1.Tenant)

	if row, ok := ctx.Get("worker").(*sqlcv2.ListTenantWorkersRow); ok {
		return gen.WorkerGet200JSONResponse(workerV2(row)), nil
	}

	return t.workerGetV1(ctx, tenant, request)
}

func (t *WorkerService) workerGetV1(ctx echo.Context, tenant *sqlcv1.Tenant, request gen.WorkerGetRequestObject) (gen.WorkerGetResponseObject, error) {
	reqCtx := ctx.Request().Context()
	workerV0 := ctx.Get("worker").(*sqlcv1.GetWorkerByIdRow)

	worker, err := t.config.V1.Workers().GetWorkerById(reqCtx, workerV0.Worker.ID)

	if err != nil {
		return nil, err
	}

	workerIdToActions, err := t.config.V1.Workers().GetWorkerActionsForWorkers(
		reqCtx,
		worker.Worker.TenantId,
		[]sqlcv1.Worker{worker.Worker},
	)

	if err != nil {
		return nil, err
	}

	workerSlotConfig, err := buildWorkerSlotConfig(ctx.Request().Context(), t.config.V1.Workers(), worker.Worker.TenantId, []uuid.UUID{worker.Worker.ID})
	if err != nil {
		return nil, err
	}

	workerWorkflows, err := t.config.V1.Workers().GetWorkerWorkflowsByWorkerId(reqCtx, tenant.ID, worker.Worker.ID)

	if err != nil {
		return nil, err
	}

	actions, ok := workerIdToActions[worker.Worker.ID.String()]
	if !ok {
		return nil, fmt.Errorf("worker %s has no actions", worker.Worker.ID.String())
	}

	affinity, err := t.config.V1.Workers().ListWorkerLabels(
		reqCtx,
		worker.Worker.TenantId,
		[]uuid.UUID{worker.Worker.ID},
	)

	if err != nil {
		return nil, err
	}

	labels := affinity[worker.Worker.ID]

	slotConfig := workerSlotConfig[worker.Worker.ID]

	workerResp := *transformersv1.ToWorkerSqlc(&worker.Worker, slotConfig, actions, &workerWorkflows, labels)

	respStepRuns := make([]gen.RecentStepRuns, 0)
	workerResp.RecentStepRuns = &respStepRuns

	// Evicted runs hold no slots, so for operator workers the evicted count is the only
	// visible signal of how many runs are in flight but waiting on durable events.
	if worker.Worker.OperatorId != nil {
		evictedCount, err := t.config.V1.Operators().CountEvictedDAGOrchestratorRuns(reqCtx, tenant.ID)
		if err != nil {
			return nil, err
		}

		evictedCountInt := int(evictedCount)
		workerResp.EvictedDurableTaskCount = &evictedCountInt
	}

	return gen.WorkerGet200JSONResponse(workerResp), nil
}
