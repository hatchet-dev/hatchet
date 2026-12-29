package tasks

import (
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"

	transformers "github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v1"
	transformersv2 "github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

func (t *TasksService) V1TaskEventList(ctx echo.Context, request gen.V1TaskEventListRequestObject) (gen.V1TaskEventListResponseObject, error) {
	tenant := ctx.Get("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	if details, ok := ctx.Get("task").(*repov2.RunDetails); ok {
		events, err := t.config.V2.Views().ListTaskEvents(ctx.Request().Context(), details.TenantID, details.Run.ID)

		if err != nil {
			return nil, err
		}

		rows := transformersv2.TaskEvents(details.Run.DisplayName, events)

		return gen.V1TaskEventList200JSONResponse(gen.V1TaskEventList{Rows: &rows}), nil
	}

	task := ctx.Get("task").(*sqlcv1.V1TasksOlap)

	taskRunEvents, err := t.config.V1.OLAP().ListTaskRunEvents(ctx.Request().Context(), tenantId, task.ID, task.InsertedAt, request.Params.Limit, request.Params.Offset)

	if err != nil {
		return nil, err
	}

	result := transformers.ToTaskRunEventMany(taskRunEvents, task.ExternalID)

	return gen.V1TaskEventList200JSONResponse(
		result,
	), nil
}
