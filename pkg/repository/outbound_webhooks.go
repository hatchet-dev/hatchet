package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/golang-lru/v2/expirable"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

type OutboundWebhookRepository interface {
	CreateOutboundWebhook(ctx context.Context, tenantId uuid.UUID, params CreateWebhookOpts) (*sqlcv1.V1IncomingWebhook, error)
	GetOutboundWebhooks(ctx context.Context, tenantId uuid.UUID) (map[string]sqlcv1.V1OutboundWebhook, error)
}

type outboundWebhookRepository struct {
	*sharedRepository

	tenantIdToOutboundWebhooks *expirable.LRU[uuid.UUID, map[string]sqlcv1.V1OutboundWebhook]
}

func newOutboundWebhookRepository(shared *sharedRepository) OutboundWebhookRepository {
	return &outboundWebhookRepository{
		sharedRepository:           shared,
		tenantIdToOutboundWebhooks: expirable.NewLRU[uuid.UUID, map[string]sqlcv1.V1OutboundWebhook](1000, nil, time.Minute),
	}
}

func (w *outboundWebhookRepository) CreateOutboundWebhook(ctx context.Context, tenantId uuid.UUID, params CreateWebhookOpts) (*sqlcv1.V1IncomingWebhook, error) {
	return nil, nil
}

func (w *outboundWebhookRepository) GetOutboundWebhooks(ctx context.Context, tenantId uuid.UUID) (map[string]sqlcv1.V1OutboundWebhook, error) {
	cached, ok := w.tenantIdToOutboundWebhooks.Get(tenantId)

	if ok {
		return cached, nil
	}

	webhooks, err := w.queries.ListOutboundWebhooksForTenant(ctx, w.pool.ForTenant(tenantId), tenantId)

	if err != nil {
		return nil, fmt.Errorf("failed to list outbound webhooks: %w", err)
	}

	webhookNameToWebhook := make(map[string]sqlcv1.V1OutboundWebhook)

	for _, webhook := range webhooks {
		webhookNameToWebhook[webhook.Name] = *webhook
	}

	w.tenantIdToOutboundWebhooks.Add(tenantId, webhookNameToWebhook)

	return webhookNameToWebhook, nil
}
