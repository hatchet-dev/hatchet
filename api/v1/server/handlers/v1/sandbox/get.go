package sandboxv1

import (
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	transformers "github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func (s *V1SandboxService) V1SandboxProviderGet(ctx echo.Context, request gen.V1SandboxProviderGetRequestObject) (gen.V1SandboxProviderGetResponseObject, error) {
	provider := ctx.Get("v1-sandbox-provider").(*sqlcv1.V1SandboxProvider)

	return gen.V1SandboxProviderGet200JSONResponse(transformers.ToV1SandboxProvider(provider)), nil
}
