package workers

import (
	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/apierrors"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

func (t *WorkerService) WorkerUpdate(ctx echo.Context, request gen.WorkerUpdateRequestObject) (gen.WorkerUpdateResponseObject, error) {
	if _, ok := ctx.Get("worker").(*sqlcv2.ListTenantWorkersRow); ok {
		return gen.WorkerUpdate400JSONResponse(apierrors.NewAPIErrors("pausing a worker is not supported by the v2 engine yet")), nil
	}

	worker := ctx.Get("worker").(*sqlcv1.GetWorkerByIdRow)

	// validate the request
	if apiErrors, err := t.config.Validator.ValidateAPI(request.Body); err != nil {
		return nil, err
	} else if apiErrors != nil {
		return gen.WorkerUpdate400JSONResponse(*apiErrors), nil
	}

	update := &v1.UpdateWorkerOpts{}

	if request.Body.IsPaused != nil {
		update.IsPaused = request.Body.IsPaused
	}

	updatedWorker, err := t.config.V1.Workers().UpdateWorker(
		ctx.Request().Context(),
		worker.Worker.TenantId,
		worker.Worker.ID,
		update,
	)

	if err != nil {
		return nil, err
	}

	workerSlotConfig, err := buildWorkerSlotConfig(ctx.Request().Context(), t.config.V1.Workers(), worker.Worker.TenantId, []uuid.UUID{updatedWorker.ID})
	if err != nil {
		return nil, err
	}

	slotConfig := workerSlotConfig[updatedWorker.ID]

	return gen.WorkerUpdate200JSONResponse(*transformers.ToWorkerSqlc(updatedWorker, slotConfig, nil)), nil
}
