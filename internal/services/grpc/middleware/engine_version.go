package middleware

import (
	"context"
	"fmt"

	"connectrpc.com/connect"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// v2Procedures are the RPCs the v2 engine serves. A tenant on v2 has its tasks in the v2 tables
// only, so any other RPC would run v1 code against v1 tables that hold nothing of that tenant:
// half of a workload on each engine. Those calls are refused instead.
var v2Procedures = map[string]struct{}{
	"/Dispatcher/Register":            {},
	"/Dispatcher/Listen":              {},
	"/Dispatcher/ListenV2":            {},
	"/Dispatcher/Heartbeat":           {},
	"/Dispatcher/SendStepActionEvent": {},
	"/Dispatcher/Unsubscribe":         {},
	"/Dispatcher/GetVersion":          {},
	"/Dispatcher/PutOverridesData":    {},
	"/v1.V1Dispatcher/DurableTask":    {},
	"/EventsService/Push":             {},
	"/EventsService/BulkPush":         {},
	"/v1.AdminService/PutWorkflow":    {},
}

// checkEngineVersion refuses an RPC the tenant's engine version does not serve. Tenants without a
// v2_tenant row are untouched: every RPC keeps reaching the code it always reached.
func checkEngineVersion(ctx context.Context, procedure string, v2 repov2.Repository) error {
	tenant, ok := ctx.Value("tenant").(*sqlcv1.Tenant)

	if !ok || tenant == nil || v2 == nil || !v2.Tenants().IsV2(ctx, tenant.ID) {
		return nil
	}

	if _, ok := v2Procedures[procedure]; ok {
		return nil
	}

	return connect.NewError(connect.CodeUnimplemented, fmt.Errorf("%s is not available for tenants on engine version V2", procedure))
}
