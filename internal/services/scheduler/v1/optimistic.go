package scheduler

import (
	"context"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/internal/enumerables"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	schedulingv1 "github.com/hatchet-dev/hatchet/pkg/scheduling/v1"
)

func (s *Scheduler) RunOptimisticScheduling(ctx context.Context, tenantId uuid.UUID, opts []*v1.WorkflowNameTriggerOpts, localWorkerIds map[uuid.UUID]struct{}) (map[uuid.UUID][]*schedulingv1.AssignedItemWithTask, []v1.IdempotencyCollision, error) {
	localTasks, tasks, dags, idempotencyKeyCollisions, err := s.pool.RunOptimisticScheduling(ctx, tenantId, opts, localWorkerIds)

	if err != nil {
		return nil, nil, err
	}

	go func() { // #nosec G118 -- intentionally decoupled from request context so signaling survives the response, bounded by its own timeout
		bgCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		if signalErr := s.signaler.SignalCreated(bgCtx, tenantId, tasks, dags); signalErr != nil {
			s.l.Error().Ctx(bgCtx).Err(signalErr).Msgf("failed to signal optimistic scheduling results for tenant %s", tenantId)
		}
	}()

	return localTasks, idempotencyKeyCollisions, err
}

func (s *Scheduler) RunOptimisticSchedulingFromEvents(ctx context.Context, tenantId uuid.UUID, opts []v1.EventTriggerOpts, localWorkerIds map[uuid.UUID]struct{}) (map[uuid.UUID][]*schedulingv1.AssignedItemWithTask, error) {
	localTasks, eventRes, err := s.pool.RunOptimisticSchedulingFromEvents(ctx, tenantId, opts, localWorkerIds)

	if err != nil {
		return nil, err
	}

	eventIdToOpts := enumerables.KeyBy(opts, func(opt v1.EventTriggerOpts) uuid.UUID { return opt.ExternalId })

	go func() { // #nosec G118 -- intentionally decoupled from request context so signaling survives the response, bounded by its own timeout
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		eg := &errgroup.Group{}

		eg.Go(func() error {
			return s.signaler.SignalEventsCreated(ctx, tenantId, eventIdToOpts, eventRes.EventExternalIdToRuns)
		})

		// a message without failures makes its consumer write nothing, in a round trip of its own
		if len(eventRes.CELEvaluationFailures) > 0 {
			eg.Go(func() error {
				return s.signaler.SignalCELEvaluationFailures(ctx, tenantId, eventRes.CELEvaluationFailures)
			})
		}

		eg.Go(func() error {
			return s.signaler.SignalCreated(ctx, tenantId, eventRes.Tasks, eventRes.Dags)
		})

		innerErr := eg.Wait()

		if innerErr != nil {
			s.l.Error().Ctx(ctx).Err(innerErr).Msgf("failed to signal optimistic scheduling results for tenant %s", tenantId)
		}
	}()

	return localTasks, err
}
