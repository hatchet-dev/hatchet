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
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

func (tc *TasksControllerImpl) processTaskTimeouts(ctx context.Context, tenantId string) (bool, error) {
	ctx, span := telemetry.NewSpan(ctx, "process-task-timeout")
	defer span.End()

	telemetry.WithAttributes(span, telemetry.AttributeKV{Key: "tenant.id", Value: tenantId})
	tenantIdUUID, err := uuid.Parse(tenantId)

	if err != nil {
		return false, fmt.Errorf("could not parse tenant id %s: %w", tenantId, err)
	}

	res, shouldContinue, err := tc.repov1.Tasks().ProcessTaskTimeouts(ctx, tenantIdUUID)

	if err != nil {
		return false, fmt.Errorf("could not list step runs to timeout for tenant %s: %w", tenantId, err)
	}

	err = tc.processFailTasksResponse(ctx, tenantIdUUID, res.FailTasksResponse)

	if err != nil {
		return false, fmt.Errorf("could not process fail tasks response: %w", err)
	}

	retried := enumerables.ToSet(res.RetriedTasks, func(r v1.RetriedTask) int64 {
		return r.Id
	})

	cancellationSignals := make([]tasktypes.SignalTaskCancelledPayload, 0, len(res.TimeoutTasks))

	for _, task := range res.TimeoutTasks {
		var workerId uuid.UUID
		if task.WorkerID != nil {
			workerId = *task.WorkerID
		}

		cancellationSignals = append(cancellationSignals, tasktypes.SignalTaskCancelledPayload{
			TaskId:     task.ID,
			InsertedAt: task.InsertedAt,
			RetryCount: task.RetryCount,
			WorkerId:   workerId,
		})

		willRetry := enumerables.HasKey(retried, task.ID)

		// send failed tasks to the olap repository
		olapMsg, err := tasktypes.MonitoringEventMessageFromInternal(
			tenantIdUUID,
			tasktypes.CreateMonitoringEventPayload{
				TaskId:         task.ID,
				TaskInsertedAt: task.InsertedAt,
				RetryCount:     task.RetryCount,
				EventType:      enums.V1EventTypeOlapTIMEDOUT,
				EventTimestamp: time.Now(),
				EventMessage:   fmt.Sprintf("Task exceeded timeout of %s", task.StepTimeout),
				WillRetry:      willRetry,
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

	if len(cancellationSignals) > 0 {
		err = tc.sendTaskCancellationsToDispatcher(ctx, tenantIdUUID, cancellationSignals)

		if err != nil {
			return false, fmt.Errorf("could not send task cancellations to dispatcher: %w",
				err)

		}
	}

	if err := tc.signaler.TriggerOutboundWebhookDeliveriesForReleasedTasks(ctx, tenantIdUUID, res.ReleasedTasks, func(t *sqlcv1.ReleaseTasksRow) v1.OutboundWebhookPayload {
		return signal.BuildTaskFailedWebhookPayload(t, v1.OutboundWebhookTaskFailedReasonExecutionTimeout)
	}); err != nil {
		tc.l.Error().Ctx(ctx).Err(err).Str("tenant_id", tenantIdUUID.String()).Msg("could not trigger outbound webhook deliveries")
	}

	return shouldContinue, nil
}
