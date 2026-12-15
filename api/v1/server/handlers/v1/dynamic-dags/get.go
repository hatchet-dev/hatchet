package dynamicdags

import (
	"github.com/labstack/echo/v4"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/apierrors"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func (s *V1DynamicDagsService) V1DynamicDagGet(ctx echo.Context, request gen.V1DynamicDagGetRequestObject) (gen.V1DynamicDagGetResponseObject, error) {
	tenant := ctx.Get("tenant").(*sqlcv1.Tenant)

	resp, err := s.proxyGetDynamicDag.Do(ctx.Request().Context(), tenant, &contracts.GetDynamicDagRequest{
		WorkflowId: request.DynamicDag.String(),
	})

	if err != nil {
		if e, ok := status.FromError(err); ok {
			//exhaustive:ignore
			switch e.Code() {
			case codes.InvalidArgument:
				return gen.V1DynamicDagGet400JSONResponse(apierrors.NewAPIErrors(e.Message())), nil
			case codes.NotFound:
				return gen.V1DynamicDagGet404JSONResponse(apierrors.NewAPIErrors(e.Message())), nil
			}
		}

		return nil, err
	}

	dag, err := toV1DynamicDag(resp)

	if err != nil {
		return nil, err
	}

	return gen.V1DynamicDagGet200JSONResponse(*dag), nil
}
