package task

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/internal/enumerables"
	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/internal/services/controllers/olap/signal"
	tasktypes "github.com/hatchet-dev/hatchet/internal/services/shared/tasktypes/v1"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/integrations/metrics/prometheus"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

func (tc *TasksControllerImpl) processTaskReassignments(ctx context.Context, tenantId string) (bool, error) {
	ctx, span := telemetry.NewSpan(ctx, "process-task-reassignments")
	defer span.End()

	telemetry.WithAttributes(span, telemetry.AttributeKV{Key: "tenant.id", Value: tenantId})
	tenantIdUUID, err := uuid.Parse(tenantId)
	if err != nil {
		return false, fmt.Errorf("invalid tenant id %s: %w", tenantId, err)
	}

	res, shouldContinue, err := tc.repov1.Tasks().ProcessTaskReassignments(ctx, tenantIdUUID)

	if err != nil {
		return false, fmt.Errorf("could not list step runs to reassign for tenant %s: %w", tenantId, err)
	}

	retriedTasks := enumerables.ToSet(res.RetriedTasks, func(task v1.RetriedTask) int64 {
		return task.Id
	})

	prometheus.ReassignedTasks.Add(float64(len(res.RetriedTasks)))
	if tc.promGate.Enabled(ctx, tenantIdUUID) {
		prometheus.TenantReassignedTasks.WithLabelValues(tenantId).Add(float64(len(res.RetriedTasks)))
	}

	for _, task := range res.ReleasedTasks {
		var workerId *uuid.UUID

		if task.WorkerID != uuid.Nil {
			workerId = &task.WorkerID
		}

		// send failed tasks to the olap repository
		olapMsg, err := tasktypes.MonitoringEventMessageFromInternal(
			tenantIdUUID,
			tasktypes.CreateMonitoringEventPayload{
				TaskId:         task.ID,
				TaskInsertedAt: task.InsertedAt,
				RetryCount:     task.RetryCount,
				EventType:      enums.V1EventTypeOlapREASSIGNED,
				EventTimestamp: time.Now(),
				EventMessage:   res.ReassignmentReasonByTaskId[task.ID],
				WorkerId:       workerId,
			},
		)

		if err != nil {
			tc.l.Error().Ctx(ctx).Err(err).Msg("could not create monitoring event message")
			continue
		}

		err = tc.pubBuffer.Pub(ctx, msgqueue.OLAP_QUEUE, olapMsg, false)

		if err != nil {
			tc.l.Error().Ctx(ctx).Err(err).Msg("could not create monitoring event message")
			continue
		}

		if _, ok := retriedTasks[task.ID]; !ok {
			// if the task was not retried, we should fail it
			// send failed tasks to the olap repository
			olapMsg, err := tasktypes.MonitoringEventMessageFromInternal(
				tenantIdUUID,
				tasktypes.CreateMonitoringEventPayload{
					TaskId:         task.ID,
					TaskInsertedAt: task.InsertedAt,
					RetryCount:     task.RetryCount,
					EventType:      enums.V1EventTypeOlapFAILED,
					EventTimestamp: time.Now(),
					EventMessage:   v1.ReachedMaxReassignmentsErrorMessage,
					EventPayload:   v1.ReachedMaxReassignmentsErrorMessage,
					WorkerId:       workerId,
				},
			)

			if err != nil {
				tc.l.Error().Ctx(ctx).Err(err).Msg("could not create monitoring event message")
				continue
			}

			err = tc.pubBuffer.Pub(ctx, msgqueue.OLAP_QUEUE, olapMsg, false)

			if err != nil {
				tc.l.Error().Ctx(ctx).Err(err).Msg("could not create monitoring event message")
				continue
			}
		}
	}

	err = tc.processFailTasksResponse(ctx, tenantIdUUID, res)

	if err != nil {
		return false, fmt.Errorf("could not process fail tasks response: %w", err)
	}

	if err := tc.signaler.TriggerOutboundWebhookDeliveriesForReleasedTasks(ctx, tenantIdUUID, res.ReleasedTasks, func(t *sqlcv1.ReleaseTasksRow) v1.OutboundWebhookPayload {
		return signal.BuildTaskFailedWebhookPayload(t, v1.OutboundWebhookTaskFailedReasonMaxReassignments)
	}); err != nil {
		tc.l.Error().Ctx(ctx).Err(err).Str("tenant_id", tenantIdUUID.String()).Msg("could not trigger outbound webhook deliveries")
	}

	return shouldContinue, nil
}
