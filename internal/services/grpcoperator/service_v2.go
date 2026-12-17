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

// OperatorServiceV2 serves the service from the v2 engine: an engine configured for v2 registers it in
// place of OperatorServiceImpl, and the methods it does not override are v1's.
type OperatorServiceV2 struct {
	*OperatorServiceImpl
}

// WithV2 returns the service the v2 engine registers in place of svc.
func WithV2(svc *OperatorServiceImpl) *OperatorServiceV2 {
	return &OperatorServiceV2{svc}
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

func (s *OperatorServiceV2) Register(ctx context.Context, req *v1contracts.OperatorRegisterRequest) (*v1contracts.OperatorRegisterResponse, error) {
	tenant, ok := tenantFromContext(ctx)

	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("tenant not found in request context"))
	}

	return s.registerV2(ctx, tenant, req)
}

func (s *OperatorServiceV2) SendStepActionEvent(ctx context.Context, req *contracts.StepActionEvent) (*contracts.ActionEventResponse, error) {
	tenant, _, err := s.authorizeOperator(ctx)

	if err != nil {
		return nil, err
	}

	return s.sendStepActionEventV2(ctx, tenant, req)
}

func (s *OperatorServiceV2) DurableTask(ctx context.Context, stream *connect.BidiStream[v1contracts.DurableTaskRequest, v1contracts.DurableTaskResponse]) error {
	tenant, _, err := s.authorizeOperator(ctx)

	if err != nil {
		return err
	}

	return s.durableTaskV2(ctx, tenant, stream)
}

func (s *OperatorServiceV2) Listen(ctx context.Context, stream *connect.BidiStream[v1contracts.OperatorListenRequest, v1contracts.OperatorListenResponse]) error {
	tenant, _, err := s.authorizeOperator(ctx)

	if err != nil {
		return err
	}

	return s.listenV2(ctx, tenant, stream)
}
