package task

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	tasktypes "github.com/hatchet-dev/hatchet/internal/services/shared/tasktypes/v1"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
)

func (tc *TasksControllerImpl) triggerOutboundWebhookDeliveries(ctx context.Context, tenantId uuid.UUID, events []v1.OutboundWebhookPayload) error {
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
