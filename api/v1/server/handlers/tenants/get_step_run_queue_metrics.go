package tenants

import (
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func (t *TenantService) TenantGetStepRunQueueMetrics(ctx echo.Context, request gen.TenantGetStepRunQueueMetricsRequestObject) (gen.TenantGetStepRunQueueMetricsResponseObject, error) {
	tenant := ctx.Get("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	// a tenant on the v2 engine has no v1 queue items: its queued runs are counted from the v2
	// active table, per queue
	if t.config.V2 != nil && t.config.V2.Tenants().IsV2(ctx.Request().Context(), tenantId) {
		counts, err := t.config.V2.OLAP().CountQueuedByQueue(ctx.Request().Context(), tenantId)

		if err != nil {
			return nil, err
		}

		queues := make(map[string]interface{}, len(counts))

		for queue, n := range counts {
			queues[queue] = n
		}

		return gen.TenantGetStepRunQueueMetrics200JSONResponse(gen.TenantStepRunQueueMetrics{Queues: &queues}), nil
	}

	stepRunQueueCounts, err := t.config.V1.Tasks().GetQueueCounts(ctx.Request().Context(), tenantId)

	if err != nil {
		return nil, err
	}

	resp := gen.TenantStepRunQueueMetrics{
		Queues: &stepRunQueueCounts,
	}

	return gen.TenantGetStepRunQueueMetrics200JSONResponse(resp), nil
}
