package otelcol

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	collectortracev1 "go.opentelemetry.io/proto/otlp/collector/trace/v1"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

var errUnimplemented = connect.NewError(connect.CodeUnimplemented, errors.New("the v2 engine does not serve this RPC yet"))

// isV2 reports whether the tenant's calls are served by the v2 engine.
func (oc *otelCollectorImpl) isV2(ctx context.Context, tenant *sqlcv1.Tenant) bool {
	return oc.repov2 != nil && oc.repov2.Tenants().IsV2(ctx, tenant.ID)
}

func (oc *otelCollectorImpl) exportV2(ctx context.Context, tenant *sqlcv1.Tenant, req *collectortracev1.ExportTraceServiceRequest) (*collectortracev1.ExportTraceServiceResponse, error) {
	return nil, errUnimplemented
}
