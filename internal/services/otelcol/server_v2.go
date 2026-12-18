package otelcol

import (
	"context"

	collectortracev1 "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/hatchet-dev/hatchet/pkg/analytics"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

// otelCollectorV2 serves the service from the v2 engine: an engine configured for v2 registers it in
// place of otelCollectorImpl, and the methods it does not override are v1's.
type otelCollectorV2 struct {
	*otelCollectorImpl
}

// WithV2 returns the service the v2 engine registers in place of svc.
func WithV2(svc OTelCollector) OTelCollector {
	return &otelCollectorV2{svc.(*otelCollectorImpl)}
}

// exportV2 stores a v2 tenant's spans in the v2 trace tables (section 9 of sql/schema/v2.sql), beside
// the engine spans the OLAP writer derives from the log; the API reads a v2 tenant's traces from there.
func (oc *otelCollectorImpl) exportV2(ctx context.Context, tenant *sqlcv1.Tenant, req *collectortracev1.ExportTraceServiceRequest) (*collectortracev1.ExportTraceServiceResponse, error) {
	spans := oc.convertOTLPToSpanData(req.GetResourceSpans(), tenant.ID)

	if len(spans) == 0 {
		return &collectortracev1.ExportTraceServiceResponse{}, nil
	}

	oc.a.Count(ctx, analytics.OtelSpan, analytics.Create)

	var rejected int64

	if oc.maxBatchSize > 0 && len(spans) > oc.maxBatchSize {
		rejected = int64(len(spans) - oc.maxBatchSize)
		oc.l.Warn().Int("total", len(spans)).Int("max", oc.maxBatchSize).Int64("rejected", rejected).Msg("span batch exceeds max size, truncating")
		spans = spans[:oc.maxBatchSize]
	}

	if err := oc.repov2.OLAP().CreateSpans(ctx, tenant.ID, spans); err != nil {
		oc.l.Error().Err(err).Msg("failed to store spans (v2)")

		return &collectortracev1.ExportTraceServiceResponse{
			PartialSuccess: &collectortracev1.ExportTracePartialSuccess{
				RejectedSpans: int64(len(spans)) + rejected,
				ErrorMessage:  "failed to store spans",
			},
		}, nil
	}

	if oc.o11yUsage != nil {
		oc.o11yUsage.AddOtel(tenant.ID, int64(proto.Size(req)))
	}

	if rejected > 0 {
		return &collectortracev1.ExportTraceServiceResponse{
			PartialSuccess: &collectortracev1.ExportTracePartialSuccess{
				RejectedSpans: rejected,
				ErrorMessage:  "batch size exceeded maximum limit",
			},
		}, nil
	}

	return &collectortracev1.ExportTraceServiceResponse{}, nil
}

func (oc *otelCollectorV2) Export(ctx context.Context, req *collectortracev1.ExportTraceServiceRequest) (*collectortracev1.ExportTraceServiceResponse, error) {
	tenant, ok := ctx.Value("tenant").(*sqlcv1.Tenant)

	if !ok {
		oc.l.Warn().Msg("no tenant in context for trace export")
		return &collectortracev1.ExportTraceServiceResponse{}, nil
	}

	// a tenant on v1 keeps v1's tables; one on v2 the v2 tables the API reads for it
	if oc.repov2 == nil || !oc.repov2.Tenants().IsV2(ctx, tenant.ID) {
		return oc.otelCollectorImpl.Export(ctx, req)
	}

	return oc.exportV2(ctx, tenant, req)
}
