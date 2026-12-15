package sandboxv1

import (
	"fmt"

	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	transformers "github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

const defaultListLimit int64 = 50

func (s *V1SandboxService) V1SandboxProviderList(ctx echo.Context, request gen.V1SandboxProviderListRequestObject) (gen.V1SandboxProviderListResponseObject, error) {
	tenant := ctx.Get("tenant").(*sqlcv1.Tenant)

	limit := defaultListLimit
	offset := int64(0)
	if request.Params.Limit != nil && *request.Params.Limit > 0 {
		limit = *request.Params.Limit
	}
	if request.Params.Offset != nil && *request.Params.Offset > 0 {
		offset = *request.Params.Offset
	}

	providers, total, err := s.config.V1.Sandbox().ListProviders(ctx.Request().Context(), tenant.ID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("failed to list sandbox providers: %w", err)
	}

	return gen.V1SandboxProviderList200JSONResponse(transformers.ToV1SandboxProviderList(providers, total, limit, offset)), nil
}
