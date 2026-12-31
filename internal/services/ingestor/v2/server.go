package v2

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/internal/services/ingestor/contracts"
)

var errUnimplemented = connect.NewError(connect.CodeUnimplemented, errors.New("the v2 engine does not serve this RPC yet"))

type Ingestor struct{}

func (i *Ingestor) Push(ctx context.Context, tenantID uuid.UUID, req *contracts.PushEventRequest) (*contracts.Event, error) {
	return nil, errUnimplemented
}

func (i *Ingestor) BulkPush(ctx context.Context, tenantID uuid.UUID, req *contracts.BulkPushEventRequest) (*contracts.Events, error) {
	return nil, errUnimplemented
}

func (i *Ingestor) ReplaySingleEvent(ctx context.Context, tenantID uuid.UUID, req *contracts.ReplayEventRequest) (*contracts.Event, error) {
	return nil, errUnimplemented
}

func (i *Ingestor) PutStreamEvent(ctx context.Context, tenantID uuid.UUID, req *contracts.PutStreamEventRequest) (*contracts.PutStreamEventResponse, error) {
	return nil, errUnimplemented
}

func (i *Ingestor) PutLog(ctx context.Context, tenantID uuid.UUID, req *contracts.PutLogRequest) (*contracts.PutLogResponse, error) {
	return nil, errUnimplemented
}
