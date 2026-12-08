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

func (d *Dispatcher) Register(ctx context.Context, tenantID uuid.UUID, request *contracts.WorkerRegisterRequest) (*contracts.WorkerRegisterResponse, error) {
	return nil, errUnimplemented
}

func (d *Dispatcher) Listen(ctx context.Context, tenantID uuid.UUID, request *contracts.WorkerListenRequest, send func(*contracts.AssignedAction) error) error {
	return errUnimplemented
}

func (d *Dispatcher) Heartbeat(ctx context.Context, tenantID uuid.UUID, req *contracts.HeartbeatRequest) (*contracts.HeartbeatResponse, error) {
	return nil, errUnimplemented
}

func (d *Dispatcher) SendStepActionEvent(ctx context.Context, tenantID uuid.UUID, request *contracts.StepActionEvent) (*contracts.ActionEventResponse, error) {
	return nil, errUnimplemented
}

func (d *Dispatcher) Unsubscribe(ctx context.Context, tenantID uuid.UUID, request *contracts.WorkerUnsubscribeRequest) (*contracts.WorkerUnsubscribeResponse, error) {
	return nil, errUnimplemented
}

func (d *Dispatcher) DurableTask(
	ctx context.Context,
	tenantID uuid.UUID,
	receive func() (*v1contracts.DurableTaskRequest, error),
	send func(*v1contracts.DurableTaskResponse) error,
) error {
	return errUnimplemented
}
