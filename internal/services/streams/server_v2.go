package streams

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

var errUnimplemented = connect.NewError(connect.CodeUnimplemented, errors.New("the v2 engine does not serve this RPC yet"))

// ServiceV2 serves the service from the v2 engine: an engine configured for v2 registers it in
// place of ServiceImpl, and the methods it does not override are v1's.
type ServiceV2 struct {
	*ServiceImpl
}

// WithV2 returns the service the v2 engine registers in place of svc.
func WithV2(svc Service) Service {
	return &ServiceV2{svc.(*ServiceImpl)}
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

func (s *ServiceV2) Publish(ctx context.Context, req *contracts.PublishStreamMessageRequest) (*contracts.PublishStreamMessageResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return s.publishV2(ctx, tenant, req)
}

func (s *ServiceV2) PublishBatch(ctx context.Context, req *contracts.PublishStreamMessagesRequest) (*contracts.PublishStreamMessagesResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return s.publishBatchV2(ctx, tenant, req)
}

func (s *ServiceV2) Subscribe(ctx context.Context, req *contracts.SubscribeStreamRequest, connectStream *connect.ServerStream[contracts.StreamMessage]) error {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return s.subscribeV2(ctx, tenant, req, connectStream.Send)
}

func (s *ServiceV2) Reset(ctx context.Context, req *contracts.ResetStreamTopicRequest) (*contracts.ResetStreamTopicResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return s.resetV2(ctx, tenant, req)
}

func (s *ServiceV2) GetTopicMetadata(ctx context.Context, req *contracts.GetStreamTopicMetadataRequest) (*contracts.StreamTopicMetadata, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return s.getTopicMetadataV2(ctx, tenant, req)
}
