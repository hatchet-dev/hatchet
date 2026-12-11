package workflows

import (
	"context"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
)

// workflowListV2 lists a v2 tenant's workflows: the latest version of each DAG and standalone
// task, whose id is the workflow's id in the run filters.
func (t *WorkflowService) workflowListV2(ctx context.Context, tenantID uuid.UUID, name *string, limit, offset int) (gen.WorkflowListResponseObject, error) {
	if name != nil && *name == "" {
		name = nil
	}

	rows, err := t.config.V2.Views().ListWorkflows(ctx, tenantID, name, int64(limit)+1, int64(offset))

	if err != nil {
		return nil, err
	}

	current := int64(offset/limit) + 1
	var next *int64

	if len(rows) > limit {
		rows = rows[:limit]
		n := current + 1
		next = &n
	}

	workflows := make([]gen.Workflow, 0, len(rows))

	for _, row := range rows {
		paused := row.PausedAt.Valid

		workflows = append(workflows, gen.Workflow{
			Metadata: gen.APIResourceMeta{Id: row.ID.String(), CreatedAt: row.CreatedAt.Time, UpdatedAt: row.UpdatedAt.Time},
			Name:     row.Name,
			TenantId: tenantID.String(),
			IsPaused: &paused,
		})
	}

	return gen.WorkflowList200JSONResponse(gen.WorkflowList{
		Rows:       &workflows,
		Pagination: &gen.PaginationResponse{CurrentPage: &current, NextPage: next},
	}), nil
}
