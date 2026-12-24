package trigger

import (
	"context"
	"errors"
	"fmt"

	"golang.org/x/sync/errgroup"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/internal/enumerables"
	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/internal/services/controllers/olap/signal"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/integrations/metrics/prometheus"

	v1 "github.com/hatchet-dev/hatchet/pkg/repository"

	"github.com/rs/zerolog"
)

type TriggerWriter struct {
	mq        msgqueue.MessageQueue
	repo      v1.Repository
	pubBuffer *msgqueue.MQPubBuffer
	l         *zerolog.Logger
	signaler  *signal.OLAPSignaler

	semaphore chan struct{}
}

var ErrNoTriggerSlots = errors.New("no trigger slots available")

// NewTriggerWriter creates a new TriggerWriter with the given number of slots for concurrency control.
// If the number of slots is 0, there is no limit to concurrency.
func NewTriggerWriter(mq msgqueue.MessageQueue, pubsub msgqueue.PubSub, repo v1.Repository, l *zerolog.Logger, pubBuffer *msgqueue.MQPubBuffer, slots int, promGate *prometheus.Gate) *TriggerWriter {
	s := signal.NewOLAPSignaler(mq, pubsub, repo, l, pubBuffer, promGate)

	var sem chan struct{}

	if slots > 0 {
		sem = make(chan struct{}, slots)
	}

	return &TriggerWriter{
		mq:        mq,
		l:         l,
		repo:      repo,
		pubBuffer: pubBuffer,
		signaler:  s,
		semaphore: sem,
	}
}

func (tw *TriggerWriter) acquireSlot(ctx context.Context, wait bool) (func(), error) {
	if tw.semaphore == nil {
		return func() {}, nil
	}

	if wait {
		// A client cancel is not slot exhaustion. Ingest maps ErrNoTriggerSlots to
		// ResourceExhausted, which clients retry. Deadline expiry stays on that path.
		if err := ctx.Err(); err != nil {
			return nil, slotWaitErr(err)
		}

		select {
		case tw.semaphore <- struct{}{}:
			return func() { <-tw.semaphore }, nil
		case <-ctx.Done():
			return nil, slotWaitErr(ctx.Err())
		}
	}

	select {
	case tw.semaphore <- struct{}{}:
		return func() { <-tw.semaphore }, nil
	default:
		return nil, ErrNoTriggerSlots
	}
}

func slotWaitErr(err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}

	return fmt.Errorf("%w: %w", ErrNoTriggerSlots, err)
}

func (tw *TriggerWriter) TriggerFromEvents(ctx context.Context, tenantId uuid.UUID, eventIdToOpts map[uuid.UUID]v1.EventTriggerOpts) error {
	release, err := tw.acquireSlot(ctx, false)
	if err != nil {
		return err
	}
	defer release()

	opts := make([]v1.EventTriggerOpts, 0, len(eventIdToOpts))

	for _, opt := range eventIdToOpts {
		opts = append(opts, opt)
	}

	result, err := tw.repo.Triggers().TriggerFromEvents(ctx, tenantId, opts)

	if err != nil {
		if errors.Is(err, v1.ErrResourceExhausted) {
			tw.l.Warn().Ctx(ctx).Str("tenantId", tenantId.String()).Msg("resource exhausted while calling TriggerFromEvents. Not retrying")

			return nil
		}

		return fmt.Errorf("could not trigger tasks from events: %w", err)
	}

	eg := &errgroup.Group{}

	eg.Go(func() error {
		return tw.signaler.SignalEventsCreated(ctx, tenantId, eventIdToOpts, result.EventExternalIdToRuns)
	})

	// a message without failures makes its consumer write nothing, in a round trip of its own
	if len(result.CELEvaluationFailures) > 0 {
		eg.Go(func() error {
			return tw.signaler.SignalCELEvaluationFailures(ctx, tenantId, result.CELEvaluationFailures)
		})
	}

	eg.Go(func() error {
		return tw.signaler.SignalTasksCreated(ctx, tenantId, result.Tasks)
	})

	eg.Go(func() error {
		return tw.signaler.SignalDAGsCreated(ctx, tenantId, result.Dags)
	})

	// signaling errors do not result in a failure, since we have already written the tasks to the database, but
	// we log the error
	// FIXME: we need a mechanism to DLQ these failed signals
	if err := eg.Wait(); err != nil {
		tw.l.Error().Ctx(ctx).Err(err).Msg("failed to signal created tasks and DAGs in TriggerFromEvents")
	}

	return nil
}

func (tw *TriggerWriter) TriggerFromWorkflowNames(ctx context.Context, tenantId uuid.UUID, opts []*v1.WorkflowNameTriggerOpts) ([]v1.IdempotencyCollision, error) {
	return tw.triggerFromWorkflowNames(ctx, tenantId, opts, false)
}

// TriggerFromWorkflowNamesWaiting acquires a trigger slot, blocking until one is free or ctx is done.
// Use this when the caller cannot fall back to the durable queue (idempotent batches).
func (tw *TriggerWriter) TriggerFromWorkflowNamesWaiting(ctx context.Context, tenantId uuid.UUID, opts []*v1.WorkflowNameTriggerOpts) ([]v1.IdempotencyCollision, error) {
	return tw.triggerFromWorkflowNames(ctx, tenantId, opts, true)
}

func taskStartedWebhookPayload(t *v1.V1TaskWithPayload) v1.OutboundWebhookPayload {
	return v1.OutboundWebhookPayload{
		EventType: enums.V1OutboundWebhookEventTypeTaskCompleted,
		TaskStarted: &v1.TaskStartedOutboundWebhookPayload{
			BaseOutboundWebhookPayload: &v1.BaseOutboundWebhookPayload{
				TaskExternalId: t.ExternalID,
			},
			WorkflowID: t.WorkflowID,
			RetryCount: t.RetryCount,
			WorkerID:   *t.Runtime.WorkerID,
		},
	}
}

func (tw *TriggerWriter) triggerFromWorkflowNames(ctx context.Context, tenantId uuid.UUID, opts []*v1.WorkflowNameTriggerOpts, waitForSlot bool) ([]v1.IdempotencyCollision, error) {
	release, err := tw.acquireSlot(ctx, waitForSlot)
	if err != nil {
		return nil, err
	}
	defer release()

	tasks, dags, idempotencyKeyCollisions, celEvaluationFailures, err := tw.repo.Triggers().TriggerFromWorkflowNames(ctx, tenantId, opts)

	if err != nil {
		if errors.Is(err, v1.ErrResourceExhausted) {
			tw.l.Warn().Ctx(ctx).Str("tenantId", tenantId.String()).Msg("resource exhausted while calling TriggerFromWorkflowNames. Not retrying")

			return nil, nil
		}

		return nil, fmt.Errorf("could not trigger workflows from names: %w", err)
	}

	// signaling errors do not result in a failure since we have already written the tasks to the database,
	// but we log them.
	// FIXME: we need a mechanism to DLQ these failed signals
	if err := tw.signaler.SignalCreated(ctx, tenantId, tasks, dags); err != nil {
		tw.l.Error().Ctx(ctx).Err(err).Msg("failed to signal created tasks and DAGs in TriggerFromWorkflowNames")
	}

	if len(celEvaluationFailures) > 0 {
		if err := tw.signaler.SignalCELEvaluationFailures(ctx, tenantId, celEvaluationFailures); err != nil {
			tw.l.Error().Ctx(ctx).Err(err).Msg("failed to signal CEL evaluation failures in TriggerFromWorkflowNames")
		}
	}

	if err := tw.repo.OutboundWebhooks().SendOutboundWebhooks(ctx, tenantId, enumerables.Map(tasks, taskStartedWebhookPayload)); err != nil {
		return nil, err
	}

	return idempotencyKeyCollisions, nil
}

func (tw *TriggerWriter) SignalCreated(ctx context.Context, tenantId uuid.UUID, tasks []*v1.V1TaskWithPayload, dags []*v1.DAGWithData) error {
	if err := tw.signaler.SignalCreated(ctx, tenantId, tasks, dags); err != nil {
		tw.l.Error().Err(err).Msg("failed to signal created tasks and DAGs in SignalCreated")
	}

	return nil
}

func (tw *TriggerWriter) SignalCELEvaluationFailures(ctx context.Context, tenantId uuid.UUID, failures []v1.CELEvaluationFailure) error {
	if err := tw.signaler.SignalCELEvaluationFailures(ctx, tenantId, failures); err != nil {
		tw.l.Error().Err(err).Msg("failed to signal CEL evaluation failures in SignalCELEvaluationFailures")
	}

	return nil
}
