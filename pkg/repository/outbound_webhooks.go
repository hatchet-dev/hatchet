package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/golang-lru/v2/expirable"

	"github.com/hatchet-dev/hatchet/pkg/encryption"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/operator/safeclient"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/serverlessoperator/contract"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

// OutboundWebhookSigningSecretDataId is bound to the encrypted secrets, so changing it makes existing ones undecryptable.
const OutboundWebhookSigningSecretDataId = "v1_outbound_webhook_signing_secret" // #nosec G101 -- not a credential

const (
	outboundWebhookRequestTimeout = 10 * time.Second

	maxConcurrentDeliveriesPerOutboundWebhook = 10
)

type OutboundWebhookDeliveryError struct {
	Message     string
	IsRetryable bool
}

func (e *OutboundWebhookDeliveryError) Error() string {
	return e.Message
}

type OutboundWebhookRepository interface {
	CreateOutboundWebhook(ctx context.Context, tenantId uuid.UUID, opts CreateOutboundWebhookOpts) (*sqlcv1.V1OutboundWebhook, error)
	ListOutboundWebhooks(ctx context.Context, tenantId uuid.UUID) ([]*sqlcv1.V1OutboundWebhook, error)
	DeleteOutboundWebhook(ctx context.Context, tenantId uuid.UUID, name string) (*sqlcv1.V1OutboundWebhook, error)

	TenantHasOutboundWebhooks(ctx context.Context, tenantId uuid.UUID) (bool, error)
	MatchEventsToOutboundWebhooks(ctx context.Context, tenantId uuid.UUID, events []OutboundWebhookPayload) ([]OutboundWebhookToSend, error)
	DeliverOutboundWebhook(ctx context.Context, tenantId uuid.UUID, delivery OutboundWebhookToSend) error

	PutOutboundWebhookWorkflow(ctx context.Context, tenantId uuid.UUID) error
}

type outboundWebhookRepository struct {
	*sharedRepository

	workflows WorkflowRepository

	enc    encryption.EncryptionService
	sender *safeclient.Sender

	tenantIdToOutboundWebhooks *expirable.LRU[uuid.UUID, []cachedOutboundWebhook]
}

type cachedOutboundWebhook struct {
	*sqlcv1.V1OutboundWebhook

	decryptSigningSecret func() (string, error)
}

func (w cachedOutboundWebhook) isSubscribedTo(event OutboundWebhookPayload) bool {
	return w.WorkflowID == event.WorkflowID && slices.Contains(w.Subscriptions, event.EventType)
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

func newOutboundWebhookRepository(shared *sharedRepository, workflows WorkflowRepository, cacheDuration time.Duration) OutboundWebhookRepository {
	return &outboundWebhookRepository{
		sharedRepository:           shared,
		workflows:                  workflows,
		tenantIdToOutboundWebhooks: expirable.NewLRU[uuid.UUID, []cachedOutboundWebhook](1000, nil, cacheDuration),
	}
}

type TaskOutboundWebhookData struct {
	TaskExternalId uuid.UUID `json:"task_external_id"`
	RetryCount     int32     `json:"retry_count"`
	TaskName       string    `json:"task_name"`
	StepID         uuid.UUID `json:"step_id"`
	WorkflowRunID  uuid.UUID `json:"workflow_run_id"`
}

type OutboundWebhookTaskFailedReason string

const (
	OutboundWebhookTaskFailedReasonError                OutboundWebhookTaskFailedReason = "error"
	OutboundWebhookTaskFailedReasonExecutionTimeout     OutboundWebhookTaskFailedReason = "execution-timed-out"
	OutboundWebhookTaskFailedReasonSchedulingTimeout    OutboundWebhookTaskFailedReason = "scheduling-timed-out"
	OutboundWebhookTaskFailedReasonMaxReassignments     OutboundWebhookTaskFailedReason = "max-reassignments-reached"
	OutboundWebhookTaskFailedReasonExpressionEvaluation OutboundWebhookTaskFailedReason = "expression-evaluation-failed"
)

type TaskFailedOutboundWebhookData struct {
	TaskOutboundWebhookData
	Reason OutboundWebhookTaskFailedReason `json:"reason"`
}

type TaskStartedOutboundWebhookData struct {
	TaskOutboundWebhookData
	WorkerID   *uuid.UUID `json:"worker_id"`
	AckedAt    time.Time  `json:"acked_at"`
	AssignedAt *time.Time `json:"assigned_at"`
}

type OutboundWebhookPayload struct {
	EventType  enums.V1OutboundWebhookEventType `json:"event_type"`
	WorkflowID uuid.UUID                        `json:"workflow_id"`
	Data       any                              `json:"data"`
}

type OutboundWebhookToSend struct {
	WebhookName string                 `json:"webhook_name"`
	Event       OutboundWebhookPayload `json:"event"`
}

func (p OutboundWebhookPayload) toRequestBody(sentAtUnixSeconds int64) ([]byte, error) {
	return json.Marshal(struct {
		OutboundWebhookPayload
		TimestampUnixSeconds int64 `json:"timestamp_unix_seconds"`
	}{p, sentAtUnixSeconds})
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

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, w.pool.ForTenant(tenantId), w.l)

	if err != nil {
		return nil, err
	}

	defer rollback()

	webhook, err := w.queries.UpsertOutboundWebhook(ctx, tx, sqlcv1.UpsertOutboundWebhookParams{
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

	if _, err := w.createOperatorTxs(ctx, tx, tenantId, CreateOperatorOpts{
		Name:           OutboundWebhookOperatorName,
		Kind:           sqlcv1.V1OperatorKindOUTBOUNDWEBHOOK,
		LeasingManager: sqlcv1.V1OperatorLeasingManagerDISPATCHER,
		Config:         []byte("{}"),
	}); err != nil {
		return nil, fmt.Errorf("failed to create outbound webhook operator: %w", err)
	}

	if err := commit(ctx); err != nil {
		return nil, fmt.Errorf("failed to commit outbound webhook: %w", err)
	}

	w.tenantIdToOutboundWebhooks.Remove(tenantId)

	return webhook, nil
}

func (w *outboundWebhookRepository) PutOutboundWebhookWorkflow(ctx context.Context, tenantId uuid.UUID) error {
	description := "Sends events to outbound webhooks"
	timeout := "30s"
	scheduleTimeout := "5m"
	retries := 5
	backoffFactor := 4.0
	backoffMaxSeconds := 300
	maxRuns := int32(maxConcurrentDeliveriesPerOutboundWebhook)
	limitStrategy := string(sqlcv1.ConcurrencyLimitStrategyGROUPROUNDROBIN)

	_, err := w.workflows.PutWorkflowVersion(ctx, tenantId, &CreateWorkflowVersionOpts{
		Name:        OutboundWebhookWorkflowName,
		Description: &description,
		Tasks: []CreateStepOpts{{
			ReadableId:             OutboundWebhookWorkflowName,
			Action:                 OutboundWebhookActionId,
			Timeout:                &timeout,
			ScheduleTimeout:        &scheduleTimeout,
			Retries:                &retries,
			RetryBackoffFactor:     &backoffFactor,
			RetryBackoffMaxSeconds: &backoffMaxSeconds,
			Concurrency: []CreateConcurrencyOpts{{
				Expression:    "input.webhook_name",
				MaxRuns:       &maxRuns,
				LimitStrategy: &limitStrategy,
			}},
		}},
	})

	if err != nil {
		return fmt.Errorf("failed to register outbound webhook workflow: %w", err)
	}

	return nil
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

func (w *outboundWebhookRepository) getCachedOutboundWebhooks(ctx context.Context, tenantId uuid.UUID) ([]cachedOutboundWebhook, error) {
	cached, ok := w.tenantIdToOutboundWebhooks.Get(tenantId)

	if ok {
		return cached, nil
	}

	webhooks, err := w.ListOutboundWebhooks(ctx, tenantId)

	if err != nil {
		return nil, fmt.Errorf("failed to list outbound webhooks: %w", err)
	}

	cached = make([]cachedOutboundWebhook, len(webhooks))

	for i, webhook := range webhooks {
		cached[i] = cachedOutboundWebhook{
			V1OutboundWebhook: webhook,
			decryptSigningSecret: sync.OnceValues(func() (string, error) {
				secret, err := w.enc.Decrypt(webhook.EncryptedSigningSecret, OutboundWebhookSigningSecretDataId)

				return string(secret), err
			}),
		}
	}

	w.tenantIdToOutboundWebhooks.Add(tenantId, cached)

	return cached, nil
}

func (w *outboundWebhookRepository) TenantHasOutboundWebhooks(ctx context.Context, tenantId uuid.UUID) (bool, error) {
	webhooks, err := w.getCachedOutboundWebhooks(ctx, tenantId)

	return len(webhooks) > 0, err
}

func (w *outboundWebhookRepository) MatchEventsToOutboundWebhooks(ctx context.Context, tenantId uuid.UUID, events []OutboundWebhookPayload) ([]OutboundWebhookToSend, error) {
	if len(events) == 0 {
		return nil, nil
	}

	webhooks, err := w.getCachedOutboundWebhooks(ctx, tenantId)

	if err != nil {
		return nil, fmt.Errorf("failed to look up outbound webhooks: %w", err)
	}

	var toSend []OutboundWebhookToSend

	for _, webhook := range webhooks {
		for _, event := range events {
			if !webhook.isSubscribedTo(event) {
				continue
			}

			toSend = append(toSend, OutboundWebhookToSend{WebhookName: webhook.Name, Event: event})
		}
	}

	return toSend, nil
}

func (w *outboundWebhookRepository) getCachedOutboundWebhook(ctx context.Context, tenantId uuid.UUID, name string) (*cachedOutboundWebhook, error) {
	hasName := func(webhook cachedOutboundWebhook) bool { return webhook.Name == name }

	webhooks, err := w.getCachedOutboundWebhooks(ctx, tenantId)

	if err != nil {
		return nil, err
	}

	if i := slices.IndexFunc(webhooks, hasName); i != -1 {
		return &webhooks[i], nil
	}

	w.tenantIdToOutboundWebhooks.Remove(tenantId)

	webhooks, err = w.getCachedOutboundWebhooks(ctx, tenantId)

	if err != nil {
		return nil, err
	}

	if i := slices.IndexFunc(webhooks, hasName); i != -1 {
		return &webhooks[i], nil
	}

	return nil, nil
}

func (w *outboundWebhookRepository) DeliverOutboundWebhook(ctx context.Context, tenantId uuid.UUID, delivery OutboundWebhookToSend) error {
	ctx, span := telemetry.NewSpan(ctx, "OutboundWebhookRepository.DeliverOutboundWebhook")
	defer span.End()

	telemetry.WithAttributes(span, telemetry.AttributeKV{Key: "tenant.id", Value: tenantId})

	if w.enc == nil || w.sender == nil {
		return fmt.Errorf("outbound webhook sending is not configured")
	}

	webhook, err := w.getCachedOutboundWebhook(ctx, tenantId, delivery.WebhookName)

	if err != nil {
		return fmt.Errorf("failed to look up outbound webhook: %w", err)
	}

	// the webhook can be deleted or overwritten while a delivery is waiting to be sent or retried
	if webhook == nil || !webhook.isSubscribedTo(delivery.Event) {
		return nil
	}

	sentAt := time.Now().Unix()
	body, err := delivery.Event.toRequestBody(sentAt)

	if err != nil {
		return fmt.Errorf("failed to marshal outbound webhook payload: %w", err)
	}

	signingSecret, err := webhook.decryptSigningSecret()

	if err != nil {
		w.l.Error().Ctx(ctx).Err(err).Str("tenant_id", tenantId.String()).Str("webhook", webhook.Name).Msg("could not decrypt outbound webhook signing secret")

		return &OutboundWebhookDeliveryError{Message: "the signing secret could not be decrypted"}
	}

	signature, err := contract.Sign(string(body), signingSecret)

	if err != nil {
		return fmt.Errorf("failed to sign outbound webhook payload: %w", err)
	}

	headers := http.Header{}
	headers.Set(contract.SignatureHeader, signature)
	headers.Set(contract.TimestampHeader, strconv.FormatInt(sentAt, 10))

	deliverCtx, cancel := context.WithTimeout(ctx, outboundWebhookRequestTimeout)
	defer cancel()

	result, err := w.sender.Deliver(deliverCtx, http.MethodPost, webhook.DestinationUrl, body, headers)

	var endpointErr *safeclient.EndpointError

	switch {
	case err == nil:
		return deliveryErrorForStatusCode(result.StatusCode)
	case errors.Is(err, safeclient.ErrResponseTooLarge):
		return nil
	case errors.Is(err, safeclient.ErrBlockedDestination), errors.Is(err, safeclient.ErrBadScheme), errors.Is(err, safeclient.ErrBadPort):
		return &OutboundWebhookDeliveryError{Message: "sending requests to this destination is not allowed"}
	case ctx.Err() == nil && deliverCtx.Err() != nil:
		return &OutboundWebhookDeliveryError{
			Message:     fmt.Sprintf("destination did not respond within %s", outboundWebhookRequestTimeout),
			IsRetryable: true,
		}
	case errors.As(err, &endpointErr):
		return &OutboundWebhookDeliveryError{Message: endpointErr.Error(), IsRetryable: true}
	default:
		return err
	}
}

func deliveryErrorForStatusCode(statusCode int) error {
	if statusCode >= 200 && statusCode < 300 {
		return nil
	}

	return &OutboundWebhookDeliveryError{
		Message:     fmt.Sprintf("destination responded with status code %d", statusCode),
		IsRetryable: statusCode >= 500 || statusCode == http.StatusRequestTimeout || statusCode == http.StatusTooManyRequests,
	}
}
