package dynamicdags

import (
	"encoding/json"

	"github.com/labstack/echo/v4"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/apierrors"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func (s *V1DynamicDagsService) V1DynamicDagCreate(ctx echo.Context, request gen.V1DynamicDagCreateRequestObject) (gen.V1DynamicDagCreateResponseObject, error) {
	tenant := ctx.Get("tenant").(*sqlcv1.Tenant)

	grpcReq, err := toCreateWorkflowVersionRequest(request.Body)

	if err != nil {
		return gen.V1DynamicDagCreate400JSONResponse(apierrors.NewAPIErrors(err.Error())), nil
	}

	resp, err := s.proxyCreateDynamicDag.Do(ctx.Request().Context(), tenant, grpcReq)

	if err != nil {
		if e, ok := status.FromError(err); ok && e.Code() == codes.InvalidArgument {
			return gen.V1DynamicDagCreate400JSONResponse(apierrors.NewAPIErrors(e.Message())), nil
		}

		return nil, err
	}

	dag, err := toV1DynamicDag(resp)

	if err != nil {
		return nil, err
	}

	return gen.V1DynamicDagCreate200JSONResponse(*dag), nil
}

func toCreateWorkflowVersionRequest(body *gen.V1CreateDynamicDagRequest) (*contracts.CreateWorkflowVersionRequest, error) {
	req := &contracts.CreateWorkflowVersionRequest{
		Name:  body.Name,
		Tasks: make([]*contracts.CreateTaskOpts, len(body.Tasks)),
	}

	for i := range body.Tasks {
		task, err := toCreateTaskOpts(&body.Tasks[i])

		if err != nil {
			return nil, err
		}

		req.Tasks[i] = task
	}

	if body.OnFailureTask != nil {
		task, err := toCreateTaskOpts(body.OnFailureTask)

		if err != nil {
			return nil, err
		}

		req.OnFailureTask = task
	}

	if body.InputJsonSchema != nil {
		schema, err := json.Marshal(body.InputJsonSchema)

		if err != nil {
			return nil, err
		}

		req.InputJsonSchema = schema
	}

	return req, nil
}
