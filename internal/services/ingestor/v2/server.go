package v2

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/internal/services/ingestor/contracts"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

var errUnimplemented = connect.NewError(connect.CodeUnimplemented, errors.New("the v2 engine does not serve this RPC yet"))

type Ingestor struct {
	repo repov2.Repository
}

func NewIngestor(repo repov2.Repository) *Ingestor {
	return &Ingestor{repo: repo}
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
