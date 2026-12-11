package ingestor

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	"github.com/hatchet-dev/hatchet/internal/services/ingestor/contracts"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

var errUnimplemented = connect.NewError(connect.CodeUnimplemented, errors.New("the v2 engine does not serve this RPC yet"))

// isV2 reports whether the tenant's calls are served by the v2 engine.
func (i *IngestorImpl) isV2(ctx context.Context, tenant *sqlcv1.Tenant) bool {
	return i.repov2 != nil && i.repov2.Tenants().IsV2(ctx, tenant.ID)
}

func (i *IngestorImpl) pushV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.PushEventRequest) (*contracts.Event, error) {
	return nil, errUnimplemented
}

func (i *IngestorImpl) bulkPushV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.BulkPushEventRequest) (*contracts.Events, error) {
	return nil, errUnimplemented
}

func (i *IngestorImpl) replaySingleEventV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.ReplayEventRequest) (*contracts.Event, error) {
	return nil, errUnimplemented
}

func (i *IngestorImpl) putStreamEventV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.PutStreamEventRequest) (*contracts.PutStreamEventResponse, error) {
	return nil, errUnimplemented
}

func (i *IngestorImpl) putLogV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.PutLogRequest) (*contracts.PutLogResponse, error) {
	return nil, errUnimplemented
}
