package otelcol

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	collectortracev1 "go.opentelemetry.io/proto/otlp/collector/trace/v1"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

var errUnimplemented = connect.NewError(connect.CodeUnimplemented, errors.New("the v2 engine does not serve this RPC yet"))

// otelCollectorV2 serves the service from the v2 engine: an engine configured for v2 registers it in
// place of otelCollectorImpl, and the methods it does not override are v1's.
type otelCollectorV2 struct {
	*otelCollectorImpl
}

// WithV2 returns the service the v2 engine registers in place of svc.
func WithV2(svc OTelCollector) OTelCollector {
	return &otelCollectorV2{svc.(*otelCollectorImpl)}
}

func (oc *otelCollectorImpl) exportV2(ctx context.Context, tenant *sqlcv1.Tenant, req *collectortracev1.ExportTraceServiceRequest) (*collectortracev1.ExportTraceServiceResponse, error) {
	return nil, errUnimplemented
}

func (oc *otelCollectorV2) Export(ctx context.Context, req *collectortracev1.ExportTraceServiceRequest) (*collectortracev1.ExportTraceServiceResponse, error) {
	tenant, ok := ctx.Value("tenant").(*sqlcv1.Tenant)
	if !ok {
		oc.l.Warn().Msg("no tenant in context for trace export")
		return &collectortracev1.ExportTraceServiceResponse{}, nil
	}

	return oc.exportV2(ctx, tenant, req)
}
