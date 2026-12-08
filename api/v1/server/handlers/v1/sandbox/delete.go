package sandboxv1

import (
	"errors"
	"fmt"

	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/apierrors"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	transformers "github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v1"
	"github.com/hatchet-dev/hatchet/pkg/analytics"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func (s *V1SandboxService) V1SandboxProviderDelete(ctx echo.Context, request gen.V1SandboxProviderDeleteRequestObject) (gen.V1SandboxProviderDeleteResponseObject, error) {
	provider := ctx.Get("v1-sandbox-provider").(*sqlcv1.V1SandboxProvider)

	deleted, err := s.config.V1.Sandbox().DeleteProvider(ctx.Request().Context(), provider.TenantID, provider.ID)
	if err != nil {
		if errors.Is(err, repository.ErrSandboxNotFound) {
			return gen.V1SandboxProviderDelete404JSONResponse(apierrors.NewAPIErrors("sandbox provider not found")), nil
		}
		return nil, fmt.Errorf("failed to delete sandbox provider: %w", err)
	}

	s.config.Analytics.Enqueue(
		ctx.Request().Context(),
		analytics.SandboxProvider, analytics.Delete,
		deleted.ID.String(),
		analytics.Props("kind", string(deleted.Kind)),
	)

	return gen.V1SandboxProviderDelete200JSONResponse(transformers.ToV1SandboxProvider(deleted)), nil
}
