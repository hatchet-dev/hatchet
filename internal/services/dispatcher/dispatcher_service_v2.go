package dispatcher

import (
	"context"

	"connectrpc.com/connect"

	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/internal/services/shared/rpcstream"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

func (d *DispatcherServiceV2) RegisterDurableEvent(ctx context.Context, req *contracts.RegisterDurableEventRequest) (*contracts.RegisterDurableEventResponse, error) {
	ctx, span := telemetry.NewSpan(ctx, "dispatcher.register-durable-event")
	defer span.End()

	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	return d.v2.RegisterDurableEvent(ctx, tenantId, req)
}

func (d *DispatcherServiceV2) ListenForDurableEvent(ctx context.Context, server *connect.BidiStream[contracts.ListenForDurableEventRequest, contracts.DurableEvent]) error {
	// other goroutines send on this stream; Close runs after every other deferred call and
	// before the handler returns, so no send can reach the stream once the handler is done
	sender := rpcstream.NewSender[contracts.DurableEvent](ctx, server)
	defer sender.Close()

	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return d.v2.ListenForDurableEvent(ctx, tenant.ID, server.Receive, sender.Send)
}

func (d *DispatcherServiceV2) DurableTask(ctx context.Context, server *connect.BidiStream[contracts.DurableTaskRequest, contracts.DurableTaskResponse]) error {
	// other goroutines send on this stream; Close runs after durableTask has torn the session
	// down and before the handler returns, so no send can reach the stream once the handler is done
	sender := rpcstream.NewSender[contracts.DurableTaskResponse](ctx, server)
	defer sender.Close()

	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return d.v2.DurableTask(ctx, tenant.ID, server.Receive, sender.Send)
}
