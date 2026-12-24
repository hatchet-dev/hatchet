package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/golang-lru/v2/expirable"

	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

type OutboundWebhookRepository interface {
	CreateOutboundWebhook(ctx context.Context, tenantId uuid.UUID, opts CreateOutboundWebhookOpts) (*sqlcv1.V1OutboundWebhook, error)
	ListOutboundWebhooks(ctx context.Context, tenantId uuid.UUID) ([]*sqlcv1.V1OutboundWebhook, error)
	DeleteOutboundWebhook(ctx context.Context, tenantId uuid.UUID, name string) (*sqlcv1.V1OutboundWebhook, error)

	// GetOutboundWebhooks caches its result per process for the configured cache duration, so webhooks created or
	// deleted through another process are not seen immediately. Use ListOutboundWebhooks for current data.
	GetOutboundWebhooks(ctx context.Context, tenantId uuid.UUID) (map[string]sqlcv1.V1OutboundWebhook, error)
}

type outboundWebhookRepository struct {
	*sharedRepository

	tenantIdToOutboundWebhooks *expirable.LRU[uuid.UUID, map[string]sqlcv1.V1OutboundWebhook]
}

func newOutboundWebhookRepository(shared *sharedRepository, cacheDuration time.Duration) OutboundWebhookRepository {
	return &outboundWebhookRepository{
		sharedRepository:           shared,
		tenantIdToOutboundWebhooks: expirable.NewLRU[uuid.UUID, map[string]sqlcv1.V1OutboundWebhook](1000, nil, cacheDuration),
	}
}

type BaseOutboundWebhookPayload struct {
	TaskExternalId uuid.UUID `json:"task_id"`
}

type TaskCompletedOutboundWebhookPayload struct {
	*BaseOutboundWebhookPayload
	WorkflowID uuid.UUID `json:"workflow_id"`
	WorkerID   uuid.UUID `json:"worker_id"`
	RetryCount int32     `json:"retry_count"`
}

type OutboundWebhookPayload struct {
	EventType     enums.V1OutboundWebhookEventType     `json:"event_type"`
	TaskCompleted *TaskCompletedOutboundWebhookPayload `json:"data"`
}

type CreateOutboundWebhookOpts struct {
	Name           string                             `validate:"required"`
	Subscriptions  []enums.V1OutboundWebhookEventType `validate:"required,min=1"`
	DestinationUrl string                             `validate:"required"`
}

func (w *outboundWebhookRepository) CreateOutboundWebhook(ctx context.Context, tenantId uuid.UUID, opts CreateOutboundWebhookOpts) (*sqlcv1.V1OutboundWebhook, error) {
	if err := w.v.Validate(opts); err != nil {
		return nil, err
	}

	webhook, err := w.queries.UpsertOutboundWebhook(ctx, w.pool.ForTenant(tenantId), sqlcv1.UpsertOutboundWebhookParams{
		Tenantid:       tenantId,
		Name:           opts.Name,
		Subscriptions:  opts.Subscriptions,
		Destinationurl: opts.DestinationUrl,
	})

	if err != nil {
		return nil, fmt.Errorf("failed to create outbound webhook: %w", err)
	}

	w.tenantIdToOutboundWebhooks.Remove(tenantId)

	return webhook, nil
}

func (w *outboundWebhookRepository) ListOutboundWebhooks(ctx context.Context, tenantId uuid.UUID) ([]*sqlcv1.V1OutboundWebhook, error) {
	return w.queries.ListOutboundWebhooksForTenant(ctx, w.pool.ForTenant(tenantId), tenantId)
}

func (w *outboundWebhookRepository) DeleteOutboundWebhook(ctx context.Context, tenantId uuid.UUID, name string) (*sqlcv1.V1OutboundWebhook, error) {
	webhook, err := w.queries.DeleteOutboundWebhook(ctx, w.pool.ForTenant(tenantId), sqlcv1.DeleteOutboundWebhookParams{
		Tenantid: tenantId,
		Name:     name,
	})

	if err != nil {
		return nil, fmt.Errorf("failed to delete outbound webhook: %w", err)
	}

	w.tenantIdToOutboundWebhooks.Remove(tenantId)

	return webhook, nil
}

func (w *outboundWebhookRepository) GetOutboundWebhooks(ctx context.Context, tenantId uuid.UUID) (map[string]sqlcv1.V1OutboundWebhook, error) {
	cached, ok := w.tenantIdToOutboundWebhooks.Get(tenantId)

	if ok {
		return cached, nil
	}

	webhooks, err := w.ListOutboundWebhooks(ctx, tenantId)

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
