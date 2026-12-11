package dispatcher

import (
	"context"

	"github.com/google/uuid"

	dispatcherv2 "github.com/hatchet-dev/hatchet/internal/services/dispatcher/v2"
)

// withV2 attaches the v2 engine's dispatcher to the V1Dispatcher service, whose durable task
// stream it serves for tenants with a v2_tenant row.
func (d *DispatcherServiceImpl) withV2(v2 *dispatcherv2.Dispatcher) *DispatcherServiceImpl {
	d.v2 = v2
	return d
}

// isV2 reports whether the tenant's calls are served by the v2 engine.
func (d *DispatcherServiceImpl) isV2(ctx context.Context, tenantID uuid.UUID) bool {
	return d.v2 != nil && d.v2.IsV2(ctx, tenantID)
}
