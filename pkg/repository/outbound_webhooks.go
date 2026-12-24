package repository

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/golang-lru/v2/expirable"
	"golang.org/x/sync/errgroup"

	"github.com/hatchet-dev/hatchet/pkg/encryption"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/operator/safeclient"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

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

	// decryptedSecret is the basic auth password, API key or HMAC signing secret, depending on AuthMethod
	decryptedSecret []byte
}

// ConfigureOutboundWebhookSending installs the service that decrypts webhook credentials and the client that sends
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
}

type TaskFinishedOutboundWebhookPayload struct {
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

	TaskStarted  *TaskStartedOutboundWebhookPayload
	TaskFinished *TaskFinishedOutboundWebhookPayload
}

func (p OutboundWebhookPayload) MarshalJSON() ([]byte, error) {
	var data any

	switch p.EventType {
	case enums.V1OutboundWebhookEventTypeTaskCompleted, enums.V1OutboundWebhookEventTypeTaskFailed, enums.V1OutboundWebhookEventTypeTaskCancelled:
		data = p.TaskFinished
	case enums.V1OutboundWebhookEventTypeTaskStarted:
		data = p.TaskStarted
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
	AuthConfig     AuthConfig
}

func (w *outboundWebhookRepository) CreateOutboundWebhook(ctx context.Context, tenantId uuid.UUID, opts CreateOutboundWebhookOpts) (*sqlcv1.V1OutboundWebhook, error) {
	if err := w.v.Validate(opts); err != nil {
		return nil, err
	}

	if err := opts.AuthConfig.Validate(); err != nil {
		return nil, err
	}

	params := sqlcv1.UpsertOutboundWebhookParams{
		Tenantid:       tenantId,
		Name:           opts.Name,
		Subscriptions:  opts.Subscriptions,
		Destinationurl: opts.DestinationUrl,
		Authmethod:     opts.AuthConfig.Type,
	}

	switch opts.AuthConfig.Type {
	case enums.V1IncomingWebhookAuthTypeBASIC:
		params.AuthBasicUsername = sqlchelpers.TextFromStr(opts.AuthConfig.BasicAuth.Username)
		params.Authbasicpassword = opts.AuthConfig.BasicAuth.EncryptedPassword
	case enums.V1IncomingWebhookAuthTypeAPIKEY:
		params.AuthApiKeyHeaderName = sqlchelpers.TextFromStr(opts.AuthConfig.APIKeyAuth.HeaderName)
		params.Authapikeykey = opts.AuthConfig.APIKeyAuth.EncryptedKey
	case enums.V1IncomingWebhookAuthTypeHMAC:
		params.AuthHmacAlgorithm = &opts.AuthConfig.HMACAuth.Algorithm
		params.AuthHmacEncoding = &opts.AuthConfig.HMACAuth.Encoding
		params.AuthHmacSignatureHeaderName = sqlchelpers.TextFromStr(opts.AuthConfig.HMACAuth.SignatureHeaderName)
		params.Authhmacwebhooksigningsecret = opts.AuthConfig.HMACAuth.EncryptedWebhookSigningSecret
	default:
		return nil, fmt.Errorf("unsupported auth type: %s", opts.AuthConfig.Type)
	}

	webhook, err := w.queries.UpsertOutboundWebhook(ctx, w.pool.ForTenant(tenantId), params)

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

	webhooks, err := w.ListOutboundWebhooks(ctx, tenantId)

	if err != nil {
		return nil, fmt.Errorf("failed to list outbound webhooks: %w", err)
	}

	webhooksWithSecrets := make([]outboundWebhookWithSecret, 0, len(webhooks))

	for _, webhook := range webhooks {
		secret, err := w.decryptSecret(webhook)

		if err != nil {
			// returning an error would redeliver the task message, which can't fix a credential that doesn't decrypt
			w.l.Error().Ctx(ctx).Err(err).Str("tenant_id", tenantId.String()).Str("webhook", webhook.Name).Msg("skipping outbound webhook because its credentials could not be decrypted")
			continue
		}

		webhooksWithSecrets = append(webhooksWithSecrets, outboundWebhookWithSecret{
			V1OutboundWebhook: webhook,
			decryptedSecret:   secret,
		})
	}

	w.tenantIdToOutboundWebhooks.Add(tenantId, webhooksWithSecrets)

	return webhooksWithSecrets, nil
}

func (w *outboundWebhookRepository) decryptSecret(webhook *sqlcv1.V1OutboundWebhook) ([]byte, error) {
	if w.enc == nil {
		return nil, fmt.Errorf("outbound webhook sending is not configured")
	}

	switch webhook.AuthMethod {
	case enums.V1IncomingWebhookAuthTypeBASIC:
		return w.enc.Decrypt(webhook.AuthBasicPassword, WebhookBasicAuthPasswordDataId)
	case enums.V1IncomingWebhookAuthTypeAPIKEY:
		return w.enc.Decrypt(webhook.AuthApiKeyKey, WebhookAPIKeyDataId)
	case enums.V1IncomingWebhookAuthTypeHMAC:
		return w.enc.Decrypt(webhook.AuthHmacWebhookSigningSecret, WebhookHMACSigningSecretDataId)
	default:
		return nil, fmt.Errorf("unsupported auth type: %s", webhook.AuthMethod)
	}
}

func (w outboundWebhookWithSecret) authHeaders(body []byte) (http.Header, error) {
	headers := http.Header{}

	switch w.AuthMethod {
	case enums.V1IncomingWebhookAuthTypeBASIC:
		credentials := w.AuthBasicUsername.String + ":" + string(w.decryptedSecret)
		headers.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(credentials)))
	case enums.V1IncomingWebhookAuthTypeAPIKEY:
		headers.Set(w.AuthApiKeyHeaderName.String, string(w.decryptedSecret))
	case enums.V1IncomingWebhookAuthTypeHMAC:
		signature, err := encryption.ComputeHMACSignature(body, w.decryptedSecret, *w.AuthHmacAlgorithm, *w.AuthHmacEncoding)

		if err != nil {
			return nil, err
		}

		headers.Set(w.AuthHmacSignatureHeaderName.String, signature)
	default:
		return nil, fmt.Errorf("unsupported auth type: %s", w.AuthMethod)
	}

	return headers, nil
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
			if !slices.Contains(webhook.Subscriptions, event.EventType) {
				continue
			}

			eg.Go(func() error {
				data, err := event.MarshalJSON()

				if err != nil {
					return fmt.Errorf("failed to marshal outbound webhook payload: %w", err)
				}

				headers, err := webhook.authHeaders(data)

				if err != nil {
					return fmt.Errorf("failed to create auth headers for outbound webhook: %w", err)
				}

				deliverCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()

				_, err = s.sender.Deliver(deliverCtx, http.MethodPost, webhook.DestinationUrl, data, headers)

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
