package admin

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	"github.com/hatchet-dev/hatchet/internal/services/admin/contracts"
	v1contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

var errUnimplemented = connect.NewError(connect.CodeUnimplemented, errors.New("the v2 engine does not serve this RPC yet"))

// isV2 reports whether the tenant's calls are served by the v2 engine.
func (a *AdminServiceImpl) isV2(ctx context.Context, tenant *sqlcv1.Tenant) bool {
	return a.repov2 != nil && a.repov2.Tenants().IsV2(ctx, tenant.ID)
}

func (a *AdminServiceImpl) triggerWorkflowV2(ctx context.Context, tenant *sqlcv1.Tenant, req *v1contracts.TriggerWorkflowRequest) (*contracts.TriggerWorkflowResponse, error) {
	return nil, errUnimplemented
}

func (a *AdminServiceImpl) bulkTriggerWorkflowV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.BulkTriggerWorkflowRequest) (*contracts.BulkTriggerWorkflowResponse, error) {
	return nil, errUnimplemented
}

func (a *AdminServiceImpl) putWorkflowV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.PutWorkflowRequest) (*contracts.WorkflowVersion, error) {
	return nil, errUnimplemented
}

func (a *AdminServiceImpl) scheduleWorkflowV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.ScheduleWorkflowRequest) (*contracts.WorkflowVersion, error) {
	return nil, errUnimplemented
}

func (a *AdminServiceImpl) putRateLimitV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.PutRateLimitRequest) (*contracts.PutRateLimitResponse, error) {
	return nil, errUnimplemented
}

func (a *AdminServiceImpl) pauseRateLimitV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.PauseRateLimitRequest) (*contracts.PauseRateLimitResponse, error) {
	return nil, errUnimplemented
}
