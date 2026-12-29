package v2

import (
	"time"

	"encoding/json"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/openapi"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// RunSummary is a v2 run, or one task of it, as v1's task summary.
func RunSummary(tenantID uuid.UUID, run *repov2.RunTask, includePayloads bool) gen.V1TaskSummary {
	kind := enums.V1RunKindTASK

	if run.IsDAG {
		kind = enums.V1RunKindDAG
	}

	summary := gen.V1TaskSummary{
		Metadata:              gen.APIResourceMeta{Id: run.ID.String(), CreatedAt: run.CreatedAt, UpdatedAt: run.CreatedAt},
		TaskExternalId:        run.ID,
		DisplayName:           run.DisplayName,
		Status:                enums.V1TaskStatus(run.Status),
		ErrorMessage:          run.Error,
		Input:                 Payload(run.Input, includePayloads),
		Output:                Payload(run.Output, includePayloads),
		AdditionalMetadata:    Metadata(run.AdditionalMetadata),
		CreatedAt:             run.CreatedAt,
		TaskInsertedAt:        run.CreatedAt,
		TenantId:              tenantID,
		Type:                  kind,
		WorkflowId:            run.TaskVersionID,
		WorkflowVersionId:     &run.TaskVersionID,
		WorkflowName:          &run.WorkflowName,
		WorkflowRunExternalId: run.RootID,
		ParentTaskExternalId:  run.ParentID,
		IsEvicted:             &run.IsEvicted,
	}

	retries, attempt := int(run.RetryCount), int(run.RetryCount)+1
	summary.RetryCount, summary.Attempt = &retries, &attempt
	summary.StartedAt, summary.FinishedAt, summary.Duration = Timing(run)

	if run.Name != "" {
		summary.ActionId = &run.Name
	}

	if !includePayloads {
		restricted := true
		summary.PayloadsRestricted = &restricted
	}

	return summary
}

// Timing is a run's start and end, and the milliseconds between them once it has both.
func Timing(run *repov2.RunTask) (startedAt, finishedAt *time.Time, duration *int) {
	if run.StartedAt != nil && run.FinishedAt != nil {
		d := int(run.FinishedAt.Sub(*run.StartedAt).Milliseconds())
		duration = &d
	}

	return run.StartedAt, run.FinishedAt, duration
}

func Payload(body []byte, include bool) openapi.NonNullableJSON {
	out := openapi.NonNullableJSON{}

	if include && len(body) > 0 {
		_ = json.Unmarshal(body, &out)
	}

	return out
}

func Metadata(body []byte) *map[string]interface{} {
	if len(body) == 0 {
		return nil
	}

	out := map[string]interface{}{}

	if err := json.Unmarshal(body, &out); err != nil {
		return nil
	}

	return &out
}

// TaskEvents are a v2 task's events as v1 reports them.
func TaskEvents(displayName string, events []*repov2.TaskEvent) []gen.V1TaskEvent {
	out := make([]gen.V1TaskEvent, 0, len(events))

	for i, e := range events {
		retryCount := int(e.RetryCount)
		attempt := retryCount + 1
		name := displayName

		out = append(out, gen.V1TaskEvent{
			Id:              i + 1,
			TaskId:          e.TaskID,
			EventType:       gen.V1TaskEventType(e.Type),
			Timestamp:       e.At,
			Message:         e.Message,
			ErrorMessage:    e.Error,
			WorkerId:        e.WorkerID,
			RetryCount:      &retryCount,
			Attempt:         &attempt,
			TaskDisplayName: &name,
		})
	}

	return out
}
