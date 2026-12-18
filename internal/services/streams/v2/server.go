package v2

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
)

var errUnimplemented = connect.NewError(connect.CodeUnimplemented, errors.New("the v2 engine does not serve this RPC yet"))

type Service struct{}

func (s *Service) Publish(ctx context.Context, tenantID uuid.UUID, req *contracts.PublishStreamMessageRequest) (*contracts.PublishStreamMessageResponse, error) {
	return nil, errUnimplemented
}

func (s *Service) PublishBatch(ctx context.Context, tenantID uuid.UUID, req *contracts.PublishStreamMessagesRequest) (*contracts.PublishStreamMessagesResponse, error) {
	return nil, errUnimplemented
}

func (s *Service) Subscribe(ctx context.Context, tenantID uuid.UUID, req *contracts.SubscribeStreamRequest, send func(*contracts.StreamMessage) error) error {
	return errUnimplemented
}

func (s *Service) Reset(ctx context.Context, tenantID uuid.UUID, req *contracts.ResetStreamTopicRequest) (*contracts.ResetStreamTopicResponse, error) {
	return nil, errUnimplemented
}

func (s *Service) GetTopicMetadata(ctx context.Context, tenantID uuid.UUID, req *contracts.GetStreamTopicMetadataRequest) (*contracts.StreamTopicMetadata, error) {
	return nil, errUnimplemented
}
