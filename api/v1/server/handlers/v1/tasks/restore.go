package tasks

import (
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	tasktypes "github.com/hatchet-dev/hatchet/internal/services/shared/tasktypes/v1"
	"github.com/hatchet-dev/hatchet/pkg/analytics"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

func (t *TasksService) V1TaskRestore(ctx echo.Context, request gen.V1TaskRestoreRequestObject) (gen.V1TaskRestoreResponseObject, error) {
	tenant := ctx.Get("tenant").(*sqlcv1.Tenant)

	if _, ok := ctx.Get("task").(*repov2.RunDetails); ok {
		requeued, err := t.config.V2.Views().RestoreTask(ctx.Request().Context(), tenant.ID, request.Task)

		if err != nil {
			return nil, err
		}

		t.config.Analytics.Count(ctx.Request().Context(), analytics.DurableTask, analytics.Restore)

		return gen.V1TaskRestore200JSONResponse{Requeued: requeued}, nil
	}

	msg, err := tasktypes.DurableRestoreTaskMessage(tenant.ID, request.Task, "Restore via REST API")
	if err != nil {
		return nil, err
	}

	err = t.config.MessageQueueV1.SendMessage(ctx.Request().Context(), msgqueue.TASK_PROCESSING_QUEUE, msg)
	if err != nil {
		return nil, err
	}

	t.config.Analytics.Count(ctx.Request().Context(), analytics.DurableTask, analytics.Restore)

	return gen.V1TaskRestore200JSONResponse{Requeued: true}, nil
}
