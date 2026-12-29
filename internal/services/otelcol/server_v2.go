package otelcol

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	collectortracev1 "go.opentelemetry.io/proto/otlp/collector/trace/v1"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

var errUnimplemented = connect.NewError(connect.CodeUnimplemented, errors.New("the v2 engine does not serve this RPC yet"))

func (oc *otelCollectorImpl) exportV2(ctx context.Context, tenant *sqlcv1.Tenant, req *collectortracev1.ExportTraceServiceRequest) (*collectortracev1.ExportTraceServiceResponse, error) {
	return nil, errUnimplemented
}
