package workflowruns

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	transformersv2 "github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

func (t *V1WorkflowRunsService) isV2(ctx context.Context, tenantID uuid.UUID) bool {
	return t.config.V2 != nil && t.config.V2.Tenants().IsV2(ctx, tenantID)
}

// listV2 is the run list of a v2 tenant. It reads one more row than the page to learn whether a
// next page exists; the total is not counted.
func (t *V1WorkflowRunsService) listV2(ctx context.Context, tenantID uuid.UUID, params gen.V1WorkflowRunListParams, includePayloads bool) (gen.V1WorkflowRunListResponseObject, error) {
	opts := repov2.ListRunsOpts{
		Since:             params.Since,
		Until:             time.Now().Add(time.Minute),
		OnlyTasks:         params.OnlyTasks,
		ParentTaskID:      params.ParentTaskExternalId,
		TriggeringEventID: params.TriggeringEventExternalId,
		WorkerID:          params.WorkerId,
		Limit:             50,
	}

	if params.Until != nil {
		opts.Until = *params.Until
	}

	if params.Limit != nil {
		opts.Limit = *params.Limit
	}

	if params.Offset != nil {
		opts.Offset = *params.Offset
	}

	if params.Statuses != nil {
		for _, s := range *params.Statuses {
			opts.Statuses = append(opts.Statuses, string(s))
		}
	}

	if params.WorkflowIds != nil {
		opts.TaskVersionIDs = *params.WorkflowIds
	}

	if params.AdditionalMetadata != nil {
		opts.AdditionalMetadata = make(map[string]string, len(*params.AdditionalMetadata))

		for _, kv := range *params.AdditionalMetadata {
			if k, v, ok := strings.Cut(kv, ":"); ok {
				opts.AdditionalMetadata[k] = v
			}
		}
	}

	page := opts.Limit
	opts.Limit++

	runs, err := t.config.V2.Views().ListRuns(ctx, tenantID, opts)

	if err != nil {
		return nil, err
	}

	var next *int64

	if int64(len(runs)) > page {
		runs = runs[:page]
		n := opts.Offset/max(page, 1) + 1
		next = &n
	}

	current := opts.Offset / max(page, 1)
	rows := make([]gen.V1TaskSummary, 0, len(runs))

	for _, run := range runs {
		row := transformersv2.RunSummary(tenantID, run, includePayloads)

		// a DAG run's row carries its steps, as v1's does
		if run.IsDAG && !params.OnlyTasks {
			details, err := t.config.V2.Views().GetRunDetails(ctx, run.ID)

			if err != nil {
				return nil, err
			}

			if details != nil {
				children := make([]gen.V1TaskSummary, 0, len(details.Tasks))

				for _, task := range details.Tasks {
					children = append(children, taskSummaryV2(details, task, includePayloads))
				}

				row.Children = &children
			}
		}

		rows = append(rows, row)
	}

	return gen.V1WorkflowRunList200JSONResponse(gen.V1TaskSummaryList{
		Pagination: gen.PaginationResponse{CurrentPage: &current, NextPage: next},
		Rows:       rows,
	}), nil
}
