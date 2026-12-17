package workflows

import (
	"context"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"

	transformersv1 "github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v1"
)

// The v2 path of the workflow handlers (docs/plans/v2-phase1/05b-olap-core.md, REST reads): a
// tenant on the v2 engine has no v0 Workflow rows; its workflows are its root task versions
// (v2_task_version, the latest per name). Each handler splits at its top, after auth; the v1 path
// is unchanged. Pause and resume are served (update_v2.go, PauseTaskVersions); the other writes
// (delete) are not served on v2 yet and answer 400 rather than fall through to the v0 tables.

func (t *WorkflowService) isV2(ctx context.Context, tenantID uuid.UUID) bool {
	return t.config.V2 != nil && t.config.V2.Tenants().IsV2(ctx, tenantID)
}

// v2Workflow is the version row the populator put in the context when the workflow is a v2
// tenant's, nil otherwise.
func v2Workflow(ctx echo.Context) *sqlcv2.V2TaskVersion {
	v, _ := ctx.Get("workflow").(*sqlcv2.V2TaskVersion)
	return v
}

const errV2WorkflowWrite = "this operation is not available for workflows on the v2 engine yet"

func (t *WorkflowService) listV2(ctx echo.Context, tenantID uuid.UUID, name string, limit, offset int) (gen.WorkflowListResponseObject, error) {
	versions, total, err := t.config.V2.Configs().ListLatest(ctx.Request().Context(), tenantID, name, int64(limit), int64(offset))

	if err != nil {
		return nil, err
	}

	rows := make([]gen.Workflow, 0, len(versions))

	for _, v := range versions {
		rows = append(rows, transformersv1.V2TaskVersionToWorkflow(v))
	}

	pagination := transformersv1.V1Pagination(total, int64(limit), int64(offset))

	return gen.WorkflowList200JSONResponse(gen.WorkflowList{Rows: &rows, Pagination: &pagination}), nil
}

func (t *WorkflowService) getV2(v *sqlcv2.V2TaskVersion) (gen.WorkflowGetResponseObject, error) {
	return gen.WorkflowGet200JSONResponse(transformersv1.V2TaskVersionToWorkflow(v)), nil
}
