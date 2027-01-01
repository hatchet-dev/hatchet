package v2

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	collectortracev1 "go.opentelemetry.io/proto/otlp/collector/trace/v1"
)

var errUnimplemented = connect.NewError(connect.CodeUnimplemented, errors.New("the v2 engine does not serve this RPC yet"))

type Collector struct{}

func (c *Collector) Export(ctx context.Context, tenantID uuid.UUID, req *collectortracev1.ExportTraceServiceRequest) (*collectortracev1.ExportTraceServiceResponse, error) {
	return nil, errUnimplemented
}
