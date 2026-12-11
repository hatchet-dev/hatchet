package dispatcher

import (
	"context"

	"connectrpc.com/connect"

	"github.com/hatchet-dev/hatchet/internal/services/dispatcher/contracts"
	dispatcherv2 "github.com/hatchet-dev/hatchet/internal/services/dispatcher/v2"
	"github.com/hatchet-dev/hatchet/internal/services/shared/rpcstream"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

// withV2 attaches the v2 engine's dispatcher, which DispatcherServiceV2 serves from.
func (d *DispatcherServiceImpl) withV2(v2 *dispatcherv2.Dispatcher) *DispatcherServiceImpl {
	d.v2 = v2
	return d
}

// DispatcherV2 serves the Dispatcher service from the v2 engine: an engine configured for v2
// registers it in place of DispatcherImpl, and the methods it does not override are v1's.
type DispatcherV2 struct {
	*DispatcherImpl
}

// DispatcherServiceV2 is DispatcherV2's V1Dispatcher service.
type DispatcherServiceV2 struct {
	*DispatcherServiceImpl
}

// WithV2 returns the services the v2 engine registers in place of d's.
func WithV2(d *DispatcherImpl) (*DispatcherV2, *DispatcherServiceV2) {
	return &DispatcherV2{d}, &DispatcherServiceV2{d.serviceV1}
}

func (s *DispatcherV2) Register(ctx context.Context, request *contracts.WorkerRegisterRequest) (*contracts.WorkerRegisterResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	return s.v2.Register(ctx, tenantId, request)
}

func (s *DispatcherV2) UpsertWorkerLabels(ctx context.Context, request *contracts.UpsertWorkerLabelsRequest) (*contracts.UpsertWorkerLabelsResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return s.v2.UpsertWorkerLabels(ctx, tenant.ID, request)
}

func (s *DispatcherV2) Listen(ctx context.Context, request *contracts.WorkerListenRequest, connectStream *connect.ServerStream[contracts.AssignedAction]) error {
	// other goroutines send on this stream; Close runs after every other deferred call and
	// before the handler returns, so no send can reach the stream once the handler is done
	stream := rpcstream.NewSender[contracts.AssignedAction](ctx, connectStream)
	defer stream.Close()

	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	return s.v2.Listen(ctx, tenantId, request, stream.Send)
}

func (s *DispatcherV2) ListenV2(ctx context.Context, request *contracts.WorkerListenRequest, connectStream *connect.ServerStream[contracts.AssignedAction]) error {
	// other goroutines send on this stream; Close runs after every other deferred call and
	// before the handler returns, so no send can reach the stream once the handler is done
	stream := rpcstream.NewSender[contracts.AssignedAction](ctx, connectStream)
	defer stream.Close()

	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	return s.v2.Listen(ctx, tenantId, request, stream.Send)
}

func (s *DispatcherV2) Heartbeat(ctx context.Context, req *contracts.HeartbeatRequest) (*contracts.HeartbeatResponse, error) {
	ctx, span := telemetry.NewSpan(ctx, "update-worker-heartbeat")
	defer span.End()

	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	return s.v2.Heartbeat(ctx, tenantId, req)
}

func (s *DispatcherV2) ReleaseSlot(ctx context.Context, req *contracts.ReleaseSlotRequest) (*contracts.ReleaseSlotResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return s.v2.ReleaseSlot(ctx, tenant.ID, req)
}

func (s *DispatcherV2) RestoreEvictedTask(ctx context.Context, req *contracts.RestoreEvictedTaskRequest) (*contracts.RestoreEvictedTaskResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return s.v2.RestoreEvictedTask(ctx, tenant.ID, req)
}

func (s *DispatcherV2) SubscribeToWorkflowRuns(ctx context.Context, connectStream *connect.BidiStream[contracts.SubscribeToWorkflowRunsRequest, contracts.WorkflowRunEvent]) error {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	// registered as the v1 session is, so that shutdown cancels it
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer s.streamSessions.Register(cancel)()

	return s.v2.SubscribeToWorkflowRuns(ctx, tenant.ID, connectStream.Receive, connectStream.Send)
}

func (s *DispatcherV2) SendStepActionEvent(ctx context.Context, request *contracts.StepActionEvent) (*contracts.ActionEventResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return s.v2.SendStepActionEvent(ctx, tenant.ID, request)
}

func (s *DispatcherV2) SendBatchActionEvent(ctx context.Context, request *contracts.BatchActionEvent) (*contracts.ActionEventResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return s.v2.SendBatchActionEvent(ctx, tenant.ID, request)
}

func (s *DispatcherV2) SendGroupKeyActionEvent(ctx context.Context, request *contracts.GroupKeyActionEvent) (*contracts.ActionEventResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return s.v2.SendGroupKeyActionEvent(ctx, tenant.ID, request)
}

func (s *DispatcherV2) PutOverridesData(ctx context.Context, request *contracts.OverridesData) (*contracts.OverridesDataResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return s.v2.PutOverridesData(ctx, tenant.ID, request)
}

func (s *DispatcherV2) Unsubscribe(ctx context.Context, request *contracts.WorkerUnsubscribeRequest) (*contracts.WorkerUnsubscribeResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	return s.v2.Unsubscribe(ctx, tenantId, request)
}

func (d *DispatcherV2) RefreshTimeout(ctx context.Context, request *contracts.RefreshTimeoutRequest) (*contracts.RefreshTimeoutResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return d.v2.RefreshTimeout(ctx, tenant.ID, request)
}

func (s *DispatcherV2) GetVersion(ctx context.Context, req *contracts.GetVersionRequest) (*contracts.GetVersionResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return s.v2.GetVersion(ctx, tenant.ID, req)
}

func (s *DispatcherV2) SubscribeToWorkflowEvents(ctx context.Context, request *contracts.SubscribeToWorkflowEventsRequest, connectStream *connect.ServerStream[contracts.WorkflowEvent]) error {
	tenant, ok := ctx.Value("tenant").(*sqlcv1.Tenant)

	if !ok {
		return s.DispatcherImpl.SubscribeToWorkflowEvents(ctx, request, connectStream)
	}

	// registered as the v1 session is, so that shutdown cancels it
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer s.streamSessions.Register(cancel)()

	return s.v2.SubscribeToWorkflowEvents(ctx, tenant.ID, request, connectStream.Send)
}
