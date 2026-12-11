package v1

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

// isV2 reports whether the tenant's calls are served by the v2 engine.
func (a *AdminServiceImpl) isV2(ctx context.Context, tenant *sqlcv1.Tenant) bool {
	return a.repov2 != nil && a.repov2.Tenants().IsV2(ctx, tenant.ID)
}

var errUnimplemented = connect.NewError(connect.CodeUnimplemented, errors.New("the v2 engine does not serve this RPC yet"))

func (a *AdminServiceImpl) putWorkflowV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.CreateWorkflowVersionRequest) (*contracts.CreateWorkflowVersionResponse, error) {
	return nil, errUnimplemented
}

func (a *AdminServiceImpl) cancelTasksV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.CancelTasksRequest) (*contracts.CancelTasksResponse, error) {
	return nil, errUnimplemented
}

func (a *AdminServiceImpl) replayTasksV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.ReplayTasksRequest) (*contracts.ReplayTasksResponse, error) {
	return nil, errUnimplemented
}

func (a *AdminServiceImpl) triggerWorkflowRunV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.TriggerWorkflowRunRequest) (*contracts.TriggerWorkflowRunResponse, error) {
	return nil, errUnimplemented
}

func (a *AdminServiceImpl) branchDurableTaskV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.BranchDurableTaskRequest) (*contracts.BranchDurableTaskResponse, error) {
	return nil, errUnimplemented
}

func (a *AdminServiceImpl) getRunDetailsV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.GetRunDetailsRequest) (*contracts.GetRunDetailsResponse, error) {
	return nil, errUnimplemented
}
