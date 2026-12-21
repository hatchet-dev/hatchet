package workers

import (
	"context"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/apierrors"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"

	transformersv1 "github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v1"
)

// The v2 path of the worker handlers (docs/plans/v2-phase1/05b-olap-core.md, REST reads): a tenant
// on the v2 engine has no v0 Worker rows; its workers are read from v2_worker and its children, with
// liveness from v2_process. Each handler splits at its top, after auth; the v1 path is unchanged.
// A pause goes through the view controller's worker write path, as the SDK's own pause does: the
// WORKER_ACTIONS_PUT that withdraws (or restores) the worker's actions, with v2_worker.is_paused
// as its projection.

func (t *WorkerService) isV2(ctx context.Context, tenantID uuid.UUID) bool {
	return t.config.V2 != nil && t.config.V2.Tenants().IsV2(ctx, tenantID)
}

// v2Worker is the worker the populator put in the context when it is a v2 tenant's, nil otherwise.
func v2Worker(ctx echo.Context) *repov2.WorkerRow {
	w, _ := ctx.Get("worker").(*repov2.WorkerRow)
	return w
}

func (t *WorkerService) listV2(ctx echo.Context, tenantID uuid.UUID, request gen.WorkerListRequestObject) (gen.WorkerListResponseObject, error) {
	// v1's defaults: 10k rows, for the callers that predate the limit
	opts := repov2.ListWorkersOpts{Limit: 10000}

	if request.Params.Limit != nil {
		opts.Limit = *request.Params.Limit
	}

	if request.Params.Offset != nil {
		opts.Offset = *request.Params.Offset
	}

	if request.Params.Statuses != nil {
		for _, s := range *request.Params.Statuses {
			opts.Statuses = append(opts.Statuses, string(s))
		}
	}

	labelKeys, labelValues, err := parseLabelFilters(request.Params.Labels)

	if err != nil {
		return gen.WorkerList400JSONResponse(apierrors.NewAPIErrors(err.Error())), nil
	}

	opts.LabelKeys, opts.LabelValues = labelKeys, labelValues

	if request.Params.IncludeOperators != nil {
		opts.IncludeOperators = *request.Params.IncludeOperators
	}

	workers, total, err := t.config.V2.OLAP().ListWorkers(ctx.Request().Context(), tenantID, opts)

	if err != nil {
		return nil, err
	}

	rows := make([]gen.Worker, 0, len(workers))

	for _, w := range workers {
		rows = append(rows, transformersv1.V2WorkerToGen(w))
	}

	pagination := transformersv1.V1Pagination(total, opts.Limit, opts.Offset)

	return gen.WorkerList200JSONResponse(gen.WorkerList{Rows: &rows, Pagination: &pagination}), nil
}

func (t *WorkerService) getV2(w *repov2.WorkerRow) (gen.WorkerGetResponseObject, error) {
	resp := transformersv1.V2WorkerToGen(w)
	recent := make([]gen.RecentStepRuns, 0)
	resp.RecentStepRuns = &recent

	return gen.WorkerGet200JSONResponse(resp), nil
}

func (t *WorkerService) updateV2(ctx echo.Context, w *repov2.WorkerRow, request gen.WorkerUpdateRequestObject) (gen.WorkerUpdateResponseObject, error) {
	reqCtx := ctx.Request().Context()

	if request.Body.IsPaused != nil {
		if err := t.config.V2.Views().PauseWorker(reqCtx, w.TenantID, w.Namespace, w.ID, *request.Body.IsPaused); err != nil {
			return nil, err
		}
	}

	updated, err := t.config.V2.OLAP().GetWorker(reqCtx, w.ID)

	if err != nil {
		return nil, err
	}

	if updated == nil {
		return gen.WorkerUpdate400JSONResponse(apierrors.NewAPIErrors("worker not found")), nil
	}

	return gen.WorkerUpdate200JSONResponse(transformersv1.V2WorkerToGen(updated)), nil
}
