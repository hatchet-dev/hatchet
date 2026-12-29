package signal

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	tasktypes "github.com/hatchet-dev/hatchet/internal/services/shared/tasktypes/v1"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func (s *OLAPSignaler) TriggerOutboundWebhookDeliveries(ctx context.Context, tenantId uuid.UUID, buildEvents func() []v1.OutboundWebhookPayload) {
	hasWebhooks, err := s.repo.OutboundWebhooks().TenantHasOutboundWebhooks(ctx, tenantId)

	if err != nil {
		s.l.Error().Ctx(ctx).Err(err).Str("tenant_id", tenantId.String()).Msg("could not look up outbound webhooks")
		return
	}

	if !hasWebhooks {
		return
	}

	if err := s.publishOutboundWebhookDeliveryTriggers(ctx, tenantId, buildEvents()); err != nil {
		s.l.Error().Ctx(ctx).Err(err).Str("tenant_id", tenantId.String()).Msg("could not trigger outbound webhook deliveries")
	}
}

func (s *OLAPSignaler) publishOutboundWebhookDeliveryTriggers(ctx context.Context, tenantId uuid.UUID, events []v1.OutboundWebhookPayload) error {
	deliveries, err := s.repo.OutboundWebhooks().MatchEventsToOutboundWebhooks(ctx, tenantId, events)

	if err != nil {
		return fmt.Errorf("could not match events to outbound webhooks: %w", err)
	}

	if len(deliveries) == 0 {
		return nil
	}

	opts := make([]*v1.WorkflowNameTriggerOpts, 0, len(deliveries))

	for _, delivery := range deliveries {
		input, err := json.Marshal(delivery)

		if err != nil {
			return fmt.Errorf("could not marshal outbound webhook delivery: %w", err)
		}

		opts = append(opts, &v1.WorkflowNameTriggerOpts{
			ExternalId: uuid.New(),
			TriggerTaskData: &v1.TriggerTaskData{
				WorkflowName:       v1.OutboundWebhookWorkflowName,
				Data:               input,
				IsExemptFromLimits: true,
			},
		})
	}

	msg, err := tasktypes.TriggerTaskMessage(tenantId, opts...)

	if err != nil {
		return fmt.Errorf("could not create trigger message for outbound webhook deliveries: %w", err)
	}

	if err := s.mq.SendMessage(ctx, msgqueue.TASK_PROCESSING_QUEUE, msg); err != nil {
		return fmt.Errorf("could not send trigger message for outbound webhook deliveries: %w", err)
	}

	return nil
}

func buildCreatedAndCancelledWebhookPayloads(tasks []*v1.V1TaskWithPayload) []v1.OutboundWebhookPayload {
	payloads := make([]v1.OutboundWebhookPayload, len(tasks))

	for i, t := range tasks {
		payloads[i] = v1.OutboundWebhookPayload{
			EventType:  enums.V1OutboundWebhookEventTypeTaskCancelled,
			WorkflowID: t.WorkflowID,
			Data:       buildCreatedTaskWebhookData(t),
		}
	}

	return payloads
}

func buildCreatedAndFailedWebhookPayloads(tasks []*v1.V1TaskWithPayload) []v1.OutboundWebhookPayload {
	payloads := make([]v1.OutboundWebhookPayload, len(tasks))

	for i, t := range tasks {
		payloads[i] = v1.OutboundWebhookPayload{
			EventType:  enums.V1OutboundWebhookEventTypeTaskFailed,
			WorkflowID: t.WorkflowID,
			Data: v1.TaskFailedOutboundWebhookData{
				TaskOutboundWebhookData: buildCreatedTaskWebhookData(t),
				Reason:                  v1.OutboundWebhookTaskFailedReasonExpressionEvaluation,
			},
		}
	}

	return payloads
}

func buildCreatedTaskWebhookData(t *v1.V1TaskWithPayload) v1.TaskOutboundWebhookData {
	return v1.TaskOutboundWebhookData{
		TaskExternalId: t.ExternalID,
		RetryCount:     t.RetryCount,
		TaskName:       t.StepReadableID,
		StepID:         t.StepID,
		WorkflowRunID:  t.WorkflowRunID,
	}
}

func (s *OLAPSignaler) TriggerOutboundWebhookDeliveriesForReleasedTasks(
	ctx context.Context,
	tenantId uuid.UUID,
	releasedTasks []*sqlcv1.ReleaseTasksRow,
	toPayload func(*sqlcv1.ReleaseTasksRow) v1.OutboundWebhookPayload,
) {
	s.TriggerOutboundWebhookDeliveries(ctx, tenantId, func() []v1.OutboundWebhookPayload {
		events := make([]v1.OutboundWebhookPayload, 0, len(releasedTasks))

		for _, t := range releasedTasks {
			if t == nil || !t.IsCurrentRetry {
				continue
			}

			events = append(events, toPayload(t))
		}

		return events
	})
}

func BuildTaskStartedWebhookPayloads(tasks []*sqlcv1.MarkTaskRuntimesAckedRow, acks []*tasktypes.AckedTaskPayload) []v1.OutboundWebhookPayload {
	type attempt struct {
		taskId     int64
		retryCount int32
	}

	ackByAttempt := make(map[attempt]*tasktypes.AckedTaskPayload, len(acks))

	for _, ack := range acks {
		ackByAttempt[attempt{taskId: ack.Id, retryCount: ack.RetryCount}] = ack
	}

	payloads := make([]v1.OutboundWebhookPayload, len(tasks))

	for i, t := range tasks {
		workerId := t.WorkerID
		ackedAt := t.AckedAt.Time

		if ack, ok := ackByAttempt[attempt{taskId: t.ID, retryCount: t.RetryCount}]; ok {
			if ack.WorkerId != nil {
				workerId = ack.WorkerId
			}

			if ack.StartedAt != nil {
				ackedAt = *ack.StartedAt
			}
		}

		var assignedAt *time.Time

		if t.AssignedAt.Valid {
			assignedAtUTC := t.AssignedAt.Time.UTC()
			assignedAt = &assignedAtUTC
		}

		payloads[i] = v1.OutboundWebhookPayload{
			EventType:  enums.V1OutboundWebhookEventTypeTaskStarted,
			WorkflowID: t.WorkflowID,
			Data: v1.TaskStartedOutboundWebhookData{
				TaskOutboundWebhookData: v1.TaskOutboundWebhookData{
					TaskExternalId: t.ExternalID,
					RetryCount:     t.RetryCount,
					TaskName:       t.StepReadableID,
					StepID:         t.StepID,
					WorkflowRunID:  t.WorkflowRunID,
				},
				WorkerID:   workerId,
				AckedAt:    ackedAt.UTC(),
				AssignedAt: assignedAt,
			},
		}
	}

	return payloads
}

func BuildTaskFinishedWebhookPayload(t *sqlcv1.ReleaseTasksRow, eventType enums.V1OutboundWebhookEventType) v1.OutboundWebhookPayload {
	return v1.OutboundWebhookPayload{
		EventType:  eventType,
		WorkflowID: t.WorkflowID,
		Data:       buildReleasedTaskWebhookData(t),
	}
}

func buildReleasedTaskWebhookData(t *sqlcv1.ReleaseTasksRow) v1.TaskOutboundWebhookData {
	return v1.TaskOutboundWebhookData{
		TaskExternalId: t.ExternalID,
		RetryCount:     t.RetryCount,
		TaskName:       t.StepReadableID,
		StepID:         t.StepID,
		WorkflowRunID:  t.WorkflowRunID,
	}
}

func BuildTaskFailedWebhookPayload(t *sqlcv1.ReleaseTasksRow, reason v1.OutboundWebhookTaskFailedReason) v1.OutboundWebhookPayload {
	return v1.OutboundWebhookPayload{
		EventType:  enums.V1OutboundWebhookEventTypeTaskFailed,
		WorkflowID: t.WorkflowID,
		Data: v1.TaskFailedOutboundWebhookData{
			TaskOutboundWebhookData: buildReleasedTaskWebhookData(t),
			Reason:                  reason,
		},
	}
}
