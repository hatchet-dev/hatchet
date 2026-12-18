package streams

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

var errUnimplemented = connect.NewError(connect.CodeUnimplemented, errors.New("the v2 engine does not serve this RPC yet"))

// isV2 reports whether the tenant's calls are served by the v2 engine.
func (s *ServiceImpl) isV2(ctx context.Context, tenant *sqlcv1.Tenant) bool {
	return s.repov2 != nil && s.repov2.Tenants().IsV2(ctx, tenant.ID)
}

func (s *ServiceImpl) publishV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.PublishStreamMessageRequest) (*contracts.PublishStreamMessageResponse, error) {
	return nil, errUnimplemented
}

func (s *ServiceImpl) publishBatchV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.PublishStreamMessagesRequest) (*contracts.PublishStreamMessagesResponse, error) {
	return nil, errUnimplemented
}

func (s *ServiceImpl) subscribeV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.SubscribeStreamRequest, send func(*contracts.StreamMessage) error) error {
	return errUnimplemented
}

func (s *ServiceImpl) resetV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.ResetStreamTopicRequest) (*contracts.ResetStreamTopicResponse, error) {
	return nil, errUnimplemented
}

func (s *ServiceImpl) getTopicMetadataV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.GetStreamTopicMetadataRequest) (*contracts.StreamTopicMetadata, error) {
	return nil, errUnimplemented
}
