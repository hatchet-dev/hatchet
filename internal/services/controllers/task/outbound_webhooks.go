package task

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

func (tc *TasksControllerImpl) triggerOutboundWebhookDeliveriesForReleasedTasks(
	ctx context.Context,
	tenantId uuid.UUID,
	releasedTasks []*sqlcv1.ReleaseTasksRow,
	toPayload func(*sqlcv1.ReleaseTasksRow) v1.OutboundWebhookPayload,
) {
	tc.triggerOutboundWebhookDeliveries(ctx, tenantId, func() []v1.OutboundWebhookPayload {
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

func (tc *TasksControllerImpl) triggerOutboundWebhookDeliveries(ctx context.Context, tenantId uuid.UUID, buildEvents func() []v1.OutboundWebhookPayload) {
	hasWebhooks, err := tc.repov1.OutboundWebhooks().TenantHasOutboundWebhooks(ctx, tenantId)

	if err != nil {
		tc.l.Error().Ctx(ctx).Err(err).Str("tenant_id", tenantId.String()).Msg("could not look up outbound webhooks")
		return
	}

	if !hasWebhooks {
		return
	}

	if err := tc.publishOutboundWebhookDeliveryTriggers(ctx, tenantId, buildEvents()); err != nil {
		tc.l.Error().Ctx(ctx).Err(err).Str("tenant_id", tenantId.String()).Msg("could not trigger outbound webhook deliveries")
	}
}

func (tc *TasksControllerImpl) publishOutboundWebhookDeliveryTriggers(ctx context.Context, tenantId uuid.UUID, events []v1.OutboundWebhookPayload) error {
	deliveries, err := tc.repov1.OutboundWebhooks().MatchEventsToOutboundWebhooks(ctx, tenantId, events)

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

	if err := tc.mq.SendMessage(ctx, msgqueue.TASK_PROCESSING_QUEUE, msg); err != nil {
		return fmt.Errorf("could not send trigger message for outbound webhook deliveries: %w", err)
	}

	return nil
}

func taskStartedWebhookPayload(t *sqlcv1.MarkTaskRuntimesAckedRow) v1.OutboundWebhookPayload {
	var assignedAt *time.Time

	if t.AssignedAt.Valid {
		assignedAt = &t.AssignedAt.Time
	}

	return v1.OutboundWebhookPayload{
		EventType:  enums.V1OutboundWebhookEventTypeTaskStarted,
		WorkflowID: t.WorkflowID,
		Data: v1.TaskStartedOutboundWebhookData{
			TaskOutboundWebhookData: v1.TaskOutboundWebhookData{
				TaskExternalId: t.ExternalID,
				RetryCount:     t.RetryCount,
				TaskName:       t.StepReadableID,
				StepID:         t.StepID,
				ActionID:       t.ActionID,
				WorkflowRunID:  t.WorkflowRunID,
			},
			WorkerID:   t.WorkerID,
			AckedAt:    t.AckedAt.Time,
			AssignedAt: assignedAt,
		},
	}
}

func taskFinishedWebhookPayload(t *sqlcv1.ReleaseTasksRow, eventType enums.V1OutboundWebhookEventType) v1.OutboundWebhookPayload {
	return v1.OutboundWebhookPayload{
		EventType:  eventType,
		WorkflowID: t.WorkflowID,
		Data:       releasedTaskWebhookData(t),
	}
}

func releasedTaskWebhookData(t *sqlcv1.ReleaseTasksRow) v1.TaskOutboundWebhookData {
	return v1.TaskOutboundWebhookData{
		TaskExternalId: t.ExternalID,
		RetryCount:     t.RetryCount,
		TaskName:       t.StepReadableID,
		StepID:         t.StepID,
		ActionID:       t.ActionID,
		WorkflowRunID:  t.WorkflowRunID,
	}
}

func taskFailedWebhookPayload(t *sqlcv1.ReleaseTasksRow, reason v1.OutboundWebhookTaskFailedReason) v1.OutboundWebhookPayload {
	return v1.OutboundWebhookPayload{
		EventType:  enums.V1OutboundWebhookEventTypeTaskFailed,
		WorkflowID: t.WorkflowID,
		Data: v1.TaskFailedOutboundWebhookData{
			TaskOutboundWebhookData: releasedTaskWebhookData(t),
			Reason:                  reason,
		},
	}
}
