package workflowruns

import (
	"fmt"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	transformersv2 "github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v2"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// workflowRunDetailsV2 is a v2 run in v1's shape: a DAG run's steps are its tasks, a single task
// is its own. The caller adds the tasks' events; shape and timings are not read yet.
func workflowRunDetailsV2(details *repov2.RunDetails, includePayloads bool) *gen.V1WorkflowRunDetails {
	run := details.Run
	tasks := make([]gen.V1TaskSummary, 0, len(details.Tasks))

	for _, task := range details.Tasks {
		tasks = append(tasks, taskSummaryV2(details, task, includePayloads))
	}

	return &gen.V1WorkflowRunDetails{
		Run: gen.V1WorkflowRun{
			Metadata:           gen.APIResourceMeta{Id: run.ID.String(), CreatedAt: run.CreatedAt, UpdatedAt: run.CreatedAt},
			DisplayName:        run.DisplayName,
			Status:             enums.V1TaskStatus(run.Status),
			ErrorMessage:       run.Error,
			Input:              transformersv2.Payload(run.Input, includePayloads),
			Output:             transformersv2.Payload(run.Output, includePayloads),
			AdditionalMetadata: transformersv2.Metadata(run.AdditionalMetadata),
			CreatedAt:          &run.CreatedAt,
			TenantId:           details.TenantID,
			WorkflowId:         run.TaskVersionID,
			WorkflowVersionId:  &run.TaskVersionID,
		},
		Shape:      gen.WorkflowRunShapeForWorkflowRunDetails{},
		TaskEvents: []gen.V1TaskEvent{},
		Tasks:      tasks,
	}
}

func taskSummaryV2(details *repov2.RunDetails, task *repov2.RunTask, includePayloads bool) gen.V1TaskSummary {
	kind := enums.V1RunKindTASK

	if details.Run.IsDAG {
		kind = enums.V1RunKindDAG
	}

	summary := gen.V1TaskSummary{
		Metadata:       gen.APIResourceMeta{Id: task.ID.String(), CreatedAt: task.CreatedAt, UpdatedAt: task.CreatedAt},
		TaskExternalId: task.ID,
		// v1's task display name: the readable id and the unix second the task was created
		DisplayName:           fmt.Sprintf("%s-%d", task.Name, task.CreatedAt.Unix()),
		Status:                enums.V1TaskStatus(task.Status),
		ErrorMessage:          task.Error,
		Input:                 transformersv2.Payload(task.Input, includePayloads),
		Output:                transformersv2.Payload(task.Output, includePayloads),
		AdditionalMetadata:    transformersv2.Metadata(task.AdditionalMetadata),
		CreatedAt:             task.CreatedAt,
		TaskInsertedAt:        task.CreatedAt,
		TenantId:              details.TenantID,
		Type:                  kind,
		WorkflowId:            details.Run.TaskVersionID,
		WorkflowRunExternalId: details.Run.ID,
		StepId:                &task.TaskVersionID,
		ActionId:              &task.Name,
		WorkflowName:          &details.Run.WorkflowName,
	}

	summary.StartedAt, summary.FinishedAt, summary.Duration = transformersv2.Timing(task)

	if !includePayloads {
		restricted := true
		summary.PayloadsRestricted = &restricted
	}

	return summary
}
