package v2

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/internal/services/dispatcher/contracts"
	v1contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
)

var errUnimplemented = connect.NewError(connect.CodeUnimplemented, errors.New("the v2 engine does not serve this RPC yet"))

type OperatorService struct{}

func (s *OperatorService) Register(ctx context.Context, tenantID uuid.UUID, req *v1contracts.OperatorRegisterRequest) (*v1contracts.OperatorRegisterResponse, error) {
	return nil, errUnimplemented
}

func (s *OperatorService) Listen(ctx context.Context, tenantID uuid.UUID, receive func() (*v1contracts.OperatorListenRequest, error), send func(*v1contracts.OperatorListenResponse) error) error {
	return errUnimplemented
}

func (s *OperatorService) SendStepActionEvent(ctx context.Context, tenantID uuid.UUID, req *contracts.StepActionEvent) (*contracts.ActionEventResponse, error) {
	return nil, errUnimplemented
}

func (s *OperatorService) DurableTask(ctx context.Context, tenantID uuid.UUID, receive func() (*v1contracts.DurableTaskRequest, error), send func(*v1contracts.DurableTaskResponse) error) error {
	return errUnimplemented
}
