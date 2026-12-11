package grpcoperator

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	"github.com/hatchet-dev/hatchet/internal/services/dispatcher/contracts"
	v1contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

var errUnimplemented = connect.NewError(connect.CodeUnimplemented, errors.New("the v2 engine does not serve this RPC yet"))

// isV2 reports whether the tenant's calls are served by the v2 engine.
func (s *OperatorServiceImpl) isV2(ctx context.Context, tenant *sqlcv1.Tenant) bool {
	return s.repov2 != nil && s.repov2.Tenants().IsV2(ctx, tenant.ID)
}

func (s *OperatorServiceImpl) registerV2(ctx context.Context, tenant *sqlcv1.Tenant, req *v1contracts.OperatorRegisterRequest) (*v1contracts.OperatorRegisterResponse, error) {
	return nil, errUnimplemented
}

func (s *OperatorServiceImpl) listenV2(ctx context.Context, tenant *sqlcv1.Tenant, stream listenStream) error {
	return errUnimplemented
}

func (s *OperatorServiceImpl) sendStepActionEventV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.StepActionEvent) (*contracts.ActionEventResponse, error) {
	return nil, errUnimplemented
}

func (s *OperatorServiceImpl) durableTaskV2(ctx context.Context, tenant *sqlcv1.Tenant, stream durableStream) error {
	return errUnimplemented
}
