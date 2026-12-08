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

func (d *Dispatcher) UpsertWorkerLabels(ctx context.Context, tenantID uuid.UUID, request *contracts.UpsertWorkerLabelsRequest) (*contracts.UpsertWorkerLabelsResponse, error) {
	return nil, errUnimplemented
}

func (d *Dispatcher) SubscribeToWorkflowEvents(ctx context.Context, tenantID uuid.UUID, request *contracts.SubscribeToWorkflowEventsRequest, send func(*contracts.WorkflowEvent) error) error {
	return errUnimplemented
}

func (d *Dispatcher) SubscribeToWorkflowRuns(ctx context.Context, tenantID uuid.UUID, receive func() (*contracts.SubscribeToWorkflowRunsRequest, error), send func(*contracts.WorkflowRunEvent) error) error {
	return errUnimplemented
}

func (d *Dispatcher) SendBatchActionEvent(ctx context.Context, tenantID uuid.UUID, request *contracts.BatchActionEvent) (*contracts.ActionEventResponse, error) {
	return nil, errUnimplemented
}

func (d *Dispatcher) SendGroupKeyActionEvent(ctx context.Context, tenantID uuid.UUID, request *contracts.GroupKeyActionEvent) (*contracts.ActionEventResponse, error) {
	return nil, errUnimplemented
}

func (d *Dispatcher) PutOverridesData(ctx context.Context, tenantID uuid.UUID, request *contracts.OverridesData) (*contracts.OverridesDataResponse, error) {
	return nil, errUnimplemented
}

func (d *Dispatcher) RefreshTimeout(ctx context.Context, tenantID uuid.UUID, request *contracts.RefreshTimeoutRequest) (*contracts.RefreshTimeoutResponse, error) {
	return nil, errUnimplemented
}

func (d *Dispatcher) ReleaseSlot(ctx context.Context, tenantID uuid.UUID, req *contracts.ReleaseSlotRequest) (*contracts.ReleaseSlotResponse, error) {
	return nil, errUnimplemented
}

func (d *Dispatcher) RestoreEvictedTask(ctx context.Context, tenantID uuid.UUID, req *contracts.RestoreEvictedTaskRequest) (*contracts.RestoreEvictedTaskResponse, error) {
	return nil, errUnimplemented
}

func (d *Dispatcher) GetVersion(ctx context.Context, tenantID uuid.UUID, req *contracts.GetVersionRequest) (*contracts.GetVersionResponse, error) {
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

func (d *Dispatcher) RegisterDurableEvent(ctx context.Context, tenantID uuid.UUID, req *v1contracts.RegisterDurableEventRequest) (*v1contracts.RegisterDurableEventResponse, error) {
	return nil, errUnimplemented
}

func (d *Dispatcher) ListenForDurableEvent(
	ctx context.Context,
	tenantID uuid.UUID,
	receive func() (*v1contracts.ListenForDurableEventRequest, error),
	send func(*v1contracts.DurableEvent) error,
) error {
	return errUnimplemented
}
