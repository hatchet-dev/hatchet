package repository

import (
	"context"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

type OutboundWebhookRepository interface {
	CreateOutboundWebhook(ctx context.Context, tenantId uuid.UUID, params CreateWebhookOpts) (*sqlcv1.V1IncomingWebhook, error)
	GetOutboundWebhooks(ctx context.Context, tenantId uuid.UUID) error
}

type outboundWebhookRepository struct {
	*sharedRepository
}

func newOutboundWebhookRepository(shared *sharedRepository) OutboundWebhookRepository {
	return &outboundWebhookRepository{
		sharedRepository: shared,
	}
}

func (w *outboundWebhookRepository) CreateOutboundWebhook(ctx context.Context, tenantId uuid.UUID, params CreateWebhookOpts) (*sqlcv1.V1IncomingWebhook, error) {
	return nil, nil
}

func (w *outboundWebhookRepository) GetOutboundWebhooks(ctx context.Context, tenantId uuid.UUID) error {
	return nil
}
