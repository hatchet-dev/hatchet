package sandboxv1

import (
	"fmt"

	"github.com/labstack/echo/v4"

	v1handlers "github.com/hatchet-dev/hatchet/api/v1/server/handlers/v1"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	transformers "github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func (s *V1SandboxService) V1SandboxProviderEventsList(ctx echo.Context, request gen.V1SandboxProviderEventsListRequestObject) (gen.V1SandboxProviderEventsListResponseObject, error) {
	tenant := ctx.Get("tenant").(*sqlcv1.Tenant)
	provider := ctx.Get("v1-sandbox-provider").(*sqlcv1.V1SandboxProvider)

	var limit int64
	if request.Params.Limit != nil {
		limit = *request.Params.Limit
	}

	events, err := s.config.V1.Sandbox().ListEvents(ctx.Request().Context(), provider.TenantID, provider.ID, v1handlers.RetentionBoundary(tenant.DataRetentionPeriod), request.Params.Since, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to list sandbox provider events: %w", err)
	}

	return gen.V1SandboxProviderEventsList200JSONResponse(transformers.ToV1SandboxProviderEventList(events)), nil
}
