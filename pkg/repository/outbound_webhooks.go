package repository

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/golang-lru/v2/expirable"
	"golang.org/x/sync/errgroup"

	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

type OutboundWebhookRepository interface {
	CreateOutboundWebhook(ctx context.Context, tenantId uuid.UUID, opts CreateOutboundWebhookOpts) (*sqlcv1.V1OutboundWebhook, error)
	ListOutboundWebhooks(ctx context.Context, tenantId uuid.UUID) ([]*sqlcv1.V1OutboundWebhook, error)
	DeleteOutboundWebhook(ctx context.Context, tenantId uuid.UUID, name string) (*sqlcv1.V1OutboundWebhook, error)

	// GetOutboundWebhooks caches its result per process for the configured cache duration, so webhooks created or
	// deleted through another process are not seen immediately. Use ListOutboundWebhooks for current data.
	GetOutboundWebhooks(ctx context.Context, tenantId uuid.UUID) (map[string]sqlcv1.V1OutboundWebhook, error)
	SendOutboundWebhooks(ctx context.Context, tenantId uuid.UUID, events []OutboundWebhookPayload) error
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

type TaskCompletedCancelledOutboundWebhookPayload struct {
	*BaseOutboundWebhookPayload
	WorkflowID uuid.UUID `json:"workflow_id"`
	RetryCount int32     `json:"retry_count"`
}

type TaskStartedOutboundWebhookPayload struct {
	*BaseOutboundWebhookPayload
	WorkflowID uuid.UUID  `json:"workflow_id"`
	RetryCount int32      `json:"retry_count"`
	WorkerID   *uuid.UUID `json:"worker_id"`
	AckedAt    time.Time  `json:"acked_at"`
	AssignedAt *time.Time `json:"assigned_at"`
}

type OutboundWebhookPayload struct {
	EventType enums.V1OutboundWebhookEventType

	TaskCompleted *TaskCompletedCancelledOutboundWebhookPayload
	TaskStarted   *TaskStartedOutboundWebhookPayload
	TaskCancelled *TaskCompletedCancelledOutboundWebhookPayload
}

func (p OutboundWebhookPayload) MarshalJSON() ([]byte, error) {
	var data any

	switch p.EventType {
	case enums.V1OutboundWebhookEventTypeTaskCompleted:
		data = p.TaskCompleted
	case enums.V1OutboundWebhookEventTypeTaskStarted:
		data = p.TaskStarted
	case enums.V1OutboundWebhookEventTypeTaskCancelled:
		data = p.TaskCancelled
	default:
		return nil, fmt.Errorf("unsupported outbound webhook event type: %s", p.EventType)
	}

	return json.Marshal(struct {
		EventType enums.V1OutboundWebhookEventType `json:"event_type"`
		Data      any                              `json:"data"`
	}{p.EventType, data})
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

func (s *outboundWebhookRepository) SendOutboundWebhooks(ctx context.Context, tenantId uuid.UUID, events []OutboundWebhookPayload) error {
	// todo: this whole thing probably needs to run non-blocking, and also maybe just log on failure
	// instead of erroring and blocking

	ctx, span := telemetry.NewSpan(ctx, "OLAPSignaler.SendOutboundWebhooks")
	defer span.End()

	telemetry.WithAttributes(span, telemetry.AttributeKV{Key: "tenant.id", Value: tenantId})

	if len(events) == 0 {
		return nil
	}

	webhooks, err := s.GetOutboundWebhooks(ctx, tenantId)

	if err != nil {
		return fmt.Errorf("failed to look up outbound webhooks: %w", err)
	}

	eg := &errgroup.Group{}
	client := &http.Client{Timeout: 10 * time.Second}

	for _, webhook := range webhooks {
		for _, event := range events {
			if !slices.Contains(webhook.Subscriptions, event.EventType) {
				continue
			}

			eg.Go(func() error {
				data, err := event.MarshalJSON()

				if err != nil {
					return fmt.Errorf("failed to marshal outbound webhook payload: %w", err)
				}

				req, err := http.NewRequest(http.MethodPost, webhook.DestinationUrl, bytes.NewReader(data))

				if err != nil {
					return fmt.Errorf("failed to create http request for outbound webhook: %w", err)
				}

				req.Header.Set("Content-Type", "application/json")

				resp, err := client.Do(req)

				if err != nil {
					return err
				}

				defer resp.Body.Close()

				return nil
			})
		}
	}

	return eg.Wait()
}
