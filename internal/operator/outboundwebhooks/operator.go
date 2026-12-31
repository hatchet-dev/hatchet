package outboundwebhooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/internal/services/dispatcher/contracts"
	"github.com/hatchet-dev/hatchet/pkg/analytics"
	"github.com/hatchet-dev/hatchet/pkg/operator"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

const slots = 100

type OutboundWebhooks interface {
	PutOutboundWebhookWorkflow(ctx context.Context, tenantId uuid.UUID) error
	DeliverOutboundWebhook(ctx context.Context, tenantId uuid.UUID, delivery repository.OutboundWebhookToSend) error
}

type Operator struct {
	*operator.SharedOperator[struct{}]

	webhooks  OutboundWebhooks
	analytics analytics.Analytics

	ctx    context.Context
	cancel context.CancelFunc
}

func New(op *sqlcv1.V1Operator, l *zerolog.Logger, webhooks OutboundWebhooks, a analytics.Analytics) (*Operator, error) {
	shared, err := operator.NewSharedOperator(op, l, nil, struct{}{})

	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())

	return &Operator{
		SharedOperator: shared,
		webhooks:       webhooks,
		analytics:      a,
		ctx:            ctx,
		cancel:         cancel,
	}, nil
}

func OpenOpts() operator.OpenOpts {
	return operator.OpenOpts{
		SlotConfig: map[string]int32{repository.SlotTypeDefault: slots},
	}
}

func (o *Operator) Start(ctx context.Context, s operator.Session) error {
	if err := o.SharedOperator.Start(ctx, s); err != nil {
		return err
	}

	if err := o.webhooks.PutOutboundWebhookWorkflow(ctx, o.TenantId()); err != nil {
		return err
	}

	_, err := o.UpdateWorkerActions(ctx, []string{repository.OutboundWebhookActionId})

	return err
}

func (o *Operator) Drain(ctx context.Context) {
	o.SharedOperator.Drain(ctx)

	o.cancel()
}

func (o *Operator) HandleAction(_ context.Context, action *contracts.AssignedAction) error {
	return o.HandleTaskAction(o.ctx, action, func(ctx context.Context) ([]byte, error) {
		return []byte("{}"), o.deliver(ctx, action)
	})
}

func (o *Operator) deliver(ctx context.Context, action *contracts.AssignedAction) error {
	var payload struct {
		Input repository.OutboundWebhookToSend `json:"input"`
	}

	if err := json.Unmarshal([]byte(action.ActionPayload), &payload); err != nil {
		return fmt.Errorf("could not decode input: %w", err)
	}

	err := o.webhooks.DeliverOutboundWebhook(ctx, o.TenantId(), payload.Input)

	o.analytics.Count(
		context.WithValue(ctx, analytics.TenantIDKey, o.TenantId()),
		analytics.OutboundWebhook,
		analytics.Send,
		analytics.Props("event_type", string(payload.Input.Event.EventType), "is_success", err == nil),
	)

	var deliveryErr *repository.OutboundWebhookDeliveryError

	if errors.As(err, &deliveryErr) {
		return &operator.TaskError{Message: deliveryErr.Message, ShouldNotRetry: !deliveryErr.IsRetryable}
	}

	return err
}
