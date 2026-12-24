package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/golang-lru/v2/expirable"
	"golang.org/x/sync/errgroup"

	"github.com/hatchet-dev/hatchet/pkg/encryption"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/operator/safeclient"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/serverlessoperator/contract"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

// OutboundWebhookSigningSecretDataId is bound to the encrypted secrets, so changing it makes existing ones undecryptable.
const OutboundWebhookSigningSecretDataId = "v1_outbound_webhook_signing_secret" // #nosec G101 -- not a credential

type OutboundWebhookRepository interface {
	CreateOutboundWebhook(ctx context.Context, tenantId uuid.UUID, opts CreateOutboundWebhookOpts) (*sqlcv1.V1OutboundWebhook, error)
	ListOutboundWebhooks(ctx context.Context, tenantId uuid.UUID) ([]*sqlcv1.V1OutboundWebhook, error)
	DeleteOutboundWebhook(ctx context.Context, tenantId uuid.UUID, name string) (*sqlcv1.V1OutboundWebhook, error)

	SendOutboundWebhooks(ctx context.Context, tenantId uuid.UUID, events []OutboundWebhookPayload) error
}

type outboundWebhookRepository struct {
	*sharedRepository

	enc    encryption.EncryptionService
	sender *safeclient.Sender

	tenantIdToOutboundWebhooks *expirable.LRU[uuid.UUID, []outboundWebhookWithSecret]
}

type outboundWebhookWithSecret struct {
	*sqlcv1.V1OutboundWebhook

	decryptedSigningSecret string
}

// ConfigureOutboundWebhookSending installs the service that decrypts signing secrets and the client that sends
// requests. Both depend on config that is loaded after the repositories, so they can't be passed to the constructor.
func ConfigureOutboundWebhookSending(repo OutboundWebhookRepository, enc encryption.EncryptionService, sender *safeclient.Sender) {
	outboundRepo, ok := repo.(*outboundWebhookRepository)

	if !ok || enc == nil || sender == nil {
		return
	}

	outboundRepo.enc = enc
	outboundRepo.sender = sender
}

func newOutboundWebhookRepository(shared *sharedRepository, cacheDuration time.Duration) OutboundWebhookRepository {
	return &outboundWebhookRepository{
		sharedRepository:           shared,
		tenantIdToOutboundWebhooks: expirable.NewLRU[uuid.UUID, []outboundWebhookWithSecret](1000, nil, cacheDuration),
	}
}

type BaseOutboundWebhookPayload struct {
	TaskExternalId uuid.UUID `json:"task_id"`
	RetryCount     int32     `json:"retry_count"`
}

type TaskFinishedOutboundWebhookPayload struct {
	*BaseOutboundWebhookPayload
}

type OutboundWebhookTaskFailedReason string

const (
	OutboundWebhookTaskFailedReasonError             OutboundWebhookTaskFailedReason = "error"
	OutboundWebhookTaskFailedReasonExecutionTimeout  OutboundWebhookTaskFailedReason = "execution-timed-out"
	OutboundWebhookTaskFailedReasonSchedulingTimeout OutboundWebhookTaskFailedReason = "scheduling-timed-out"
)

type TaskFailedOutboundWebhookPayload struct {
	*BaseOutboundWebhookPayload
	Reason OutboundWebhookTaskFailedReason `json:"reason"`
}

type TaskStartedOutboundWebhookPayload struct {
	*BaseOutboundWebhookPayload
	WorkerID   *uuid.UUID `json:"worker_id"`
	AckedAt    time.Time  `json:"acked_at"`
	AssignedAt *time.Time `json:"assigned_at"`
}

type OutboundWebhookPayload struct {
	EventType  enums.V1OutboundWebhookEventType
	WorkflowID uuid.UUID

	TaskStarted  *TaskStartedOutboundWebhookPayload
	TaskFinished *TaskFinishedOutboundWebhookPayload
	TaskFailed   *TaskFailedOutboundWebhookPayload
}

func (p OutboundWebhookPayload) toRequestBody(sentAtUnixSeconds int64) ([]byte, error) {
	var data any

	switch p.EventType {
	case enums.V1OutboundWebhookEventTypeTaskCompleted, enums.V1OutboundWebhookEventTypeTaskCancelled:
		data = p.TaskFinished
	case enums.V1OutboundWebhookEventTypeTaskFailed:
		data = p.TaskFailed
	case enums.V1OutboundWebhookEventTypeTaskStarted:
		data = p.TaskStarted
	default:
		return nil, fmt.Errorf("unsupported outbound webhook event type: %s", p.EventType)
	}

	return json.Marshal(struct {
		EventType            enums.V1OutboundWebhookEventType `json:"event_type"`
		TimestampUnixSeconds int64                            `json:"timestamp_unix_seconds"`
		WorkflowID           uuid.UUID                        `json:"workflow_id"`
		Data                 any                              `json:"data"`
	}{p.EventType, sentAtUnixSeconds, p.WorkflowID, data})
}

type CreateOutboundWebhookOpts struct {
	Name                   string                             `validate:"required"`
	WorkflowId             uuid.UUID                          `validate:"required"`
	Subscriptions          []enums.V1OutboundWebhookEventType `validate:"required,min=1"`
	DestinationUrl         string                             `validate:"required"`
	EncryptedSigningSecret []byte                             `validate:"required"`
}

func (w *outboundWebhookRepository) CreateOutboundWebhook(ctx context.Context, tenantId uuid.UUID, opts CreateOutboundWebhookOpts) (*sqlcv1.V1OutboundWebhook, error) {
	if err := w.v.Validate(opts); err != nil {
		return nil, err
	}

	webhook, err := w.queries.UpsertOutboundWebhook(ctx, w.pool.ForTenant(tenantId), sqlcv1.UpsertOutboundWebhookParams{
		Tenantid:               tenantId,
		Name:                   opts.Name,
		Workflowid:             opts.WorkflowId,
		Subscriptions:          opts.Subscriptions,
		Destinationurl:         opts.DestinationUrl,
		Encryptedsigningsecret: opts.EncryptedSigningSecret,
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

// getOutboundWebhooksWithSecrets caches the decrypted secrets because decrypting with Cloud KMS is a network call,
// which is too expensive to make for every event. Webhooks created or deleted through another process are not seen
// until the cache entry expires.
func (w *outboundWebhookRepository) getOutboundWebhooksWithSecrets(ctx context.Context, tenantId uuid.UUID) ([]outboundWebhookWithSecret, error) {
	cached, ok := w.tenantIdToOutboundWebhooks.Get(tenantId)

	if ok {
		return cached, nil
	}

	if w.enc == nil {
		return nil, fmt.Errorf("outbound webhook sending is not configured")
	}

	webhooks, err := w.ListOutboundWebhooks(ctx, tenantId)

	if err != nil {
		return nil, fmt.Errorf("failed to list outbound webhooks: %w", err)
	}

	webhooksWithSecrets := make([]outboundWebhookWithSecret, 0, len(webhooks))

	for _, webhook := range webhooks {
		secret, err := w.enc.Decrypt(webhook.EncryptedSigningSecret, OutboundWebhookSigningSecretDataId)

		if err != nil {
			// returning an error would redeliver the task message, which can't fix a secret that doesn't decrypt
			w.l.Error().Ctx(ctx).Err(err).Str("tenant_id", tenantId.String()).Str("webhook", webhook.Name).Msg("skipping outbound webhook because its signing secret could not be decrypted")
			continue
		}

		webhooksWithSecrets = append(webhooksWithSecrets, outboundWebhookWithSecret{
			V1OutboundWebhook:      webhook,
			decryptedSigningSecret: string(secret),
		})
	}

	w.tenantIdToOutboundWebhooks.Add(tenantId, webhooksWithSecrets)

	return webhooksWithSecrets, nil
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

	webhooks, err := s.getOutboundWebhooksWithSecrets(ctx, tenantId)

	if err != nil {
		return fmt.Errorf("failed to look up outbound webhooks: %w", err)
	}

	eg := &errgroup.Group{}

	for _, webhook := range webhooks {
		for _, event := range events {
			if webhook.WorkflowID != event.WorkflowID || !slices.Contains(webhook.Subscriptions, event.EventType) {
				continue
			}

			eg.Go(func() error {
				sentAt := time.Now().Unix()
				body, err := event.toRequestBody(sentAt)

				if err != nil {
					return fmt.Errorf("failed to marshal outbound webhook payload: %w", err)
				}

				signature, err := contract.Sign(string(body), webhook.decryptedSigningSecret)

				if err != nil {
					return fmt.Errorf("failed to sign outbound webhook payload: %w", err)
				}

				headers := http.Header{}
				headers.Set(contract.SignatureHeader, signature)
				headers.Set(contract.TimestampHeader, strconv.FormatInt(sentAt, 10))

				deliverCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()

				_, err = s.sender.Deliver(deliverCtx, http.MethodPost, webhook.DestinationUrl, body, headers)

				// the destination already received the request, and we don't use its response
				if errors.Is(err, safeclient.ErrResponseTooLarge) {
					return nil
				}

				// returning an error would redeliver the task message, which can't fix a blocked destination
				if errors.Is(err, safeclient.ErrBlockedDestination) || errors.Is(err, safeclient.ErrBadScheme) || errors.Is(err, safeclient.ErrBadPort) {
					s.l.Warn().Ctx(ctx).Err(err).Str("tenant_id", tenantId.String()).Str("webhook", webhook.Name).Msg("outbound webhook destination is not allowed")
					return nil
				}

				return err
			})
		}
	}

	return eg.Wait()
}
