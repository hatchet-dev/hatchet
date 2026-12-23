package tasks

import (
	"github.com/labstack/echo/v4"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/apierrors"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	transformers "github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v1"
	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func (t *TasksService) V1TaskCancel(ctx echo.Context, request gen.V1TaskCancelRequestObject) (gen.V1TaskCancelResponseObject, error) {
	tenant := ctx.Get("tenant").(*sqlcv1.Tenant)

	var err error

	grpcReq := &contracts.CancelTasksRequest{}

	if request.Body.ExternalIds != nil {
		externalIds := make([]string, 0)

		for _, id := range *request.Body.ExternalIds {
			externalIds = append(externalIds, id.String())
		}

		grpcReq.ExternalIds = externalIds
	}

	if request.Body.Filter != nil {
		grpcReq.Filter = toTasksFilter(request.Body.Filter)
	}

	resp, err := t.proxyCancel.Do(
		ctx.Request().Context(),
		tenant,
		grpcReq,
	)

	if err != nil {
		if e, ok := status.FromError(err); ok && e.Code() == codes.InvalidArgument {
			return gen.V1TaskCancel400JSONResponse(
				apierrors.NewAPIErrors(e.Message()),
			), nil
		}

		return nil, err
	}

	ids, err := transformers.ToCancelledOrReplayedTaskResponse(resp.CancelledTasks, resp.BulkActionRunExternalId)

	if err != nil {
		return nil, err
	}

	return gen.V1TaskCancel200JSONResponse(
		ids,
	), nil
}
