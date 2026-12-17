package workflowruns

import (
	"github.com/labstack/echo/v4"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/apierrors"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func (t *V1WorkflowRunsService) V1DurableTaskBranch(ctx echo.Context, request gen.V1DurableTaskBranchRequestObject) (gen.V1DurableTaskBranchResponseObject, error) {
	tenant := ctx.Get("tenant").(*sqlcv1.Tenant)

	grpcReq := &contracts.BranchDurableTaskRequest{
		TaskExternalId: request.Body.TaskExternalId.String(),
		NodeId:         request.Body.NodeId,
		BranchId:       request.Body.BranchId,
	}

	resp, err := t.proxyBranchDurableTask.Do(
		ctx.Request().Context(),
		tenant,
		grpcReq,
	)

	if err != nil {
		// a v2 engine refuses a reset of a task that is still running, or that was replayed while
		// the request read its log, as a FailedPrecondition: the caller's to retry, not a fault
		if e, ok := status.FromError(err); ok && (e.Code() == codes.InvalidArgument || e.Code() == codes.FailedPrecondition) {
			return gen.V1DurableTaskBranch400JSONResponse(
				apierrors.NewAPIErrors(e.Message()),
			), nil
		}

		return nil, err
	}

	return gen.V1DurableTaskBranch200JSONResponse{
		TaskExternalId: request.Body.TaskExternalId,
		NodeId:         resp.NodeId,
		BranchId:       resp.BranchId,
	}, nil
}
