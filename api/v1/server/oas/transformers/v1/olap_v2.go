package transformers

import (
	"encoding/binary"
	"math"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// The v2 OLAP rows (pkg/repository/v2, docs/plans/v2-phase1/05b-olap-core.md) in the v1 response
// shapes: the same fields the v1 transformers above fill, from a RunRow instead of the v1 OLAP rows,
// so the dashboard and the SDKs read a v2 tenant unchanged.

// v2TaskID is the integer task id the API carries for a v2 run: the low 63 bits of its UUIDv7
// (stable, unique within the tenant for all practical purposes; nothing but the dashboard's row
// keys read it).
func v2TaskID(id uuid.UUID) int {
	return int(binary.BigEndian.Uint64(id[8:]) >> 1) // nolint:gosec
}

// v2Status is where OLAP statuses become API statuses: an evicted task is RUNNING with isEvicted,
// as mapOlapStatus tells it of v1's.
func v2Status(status sqlcv2.V2OlapRunStatus) (gen.V1TaskStatus, bool) {
	if status == sqlcv2.V2OlapRunStatusEVICTED {
		return enums.V1TaskStatusRUNNING, true
	}

	return enums.V1TaskStatus(status), false
}

func v2Kind(isDAG bool) enums.V1RunKind {
	if isDAG {
		return enums.V1RunKindDAG
	}

	return enums.V1RunKindTASK
}

func v2Duration(run *repov2.RunRow) *int {
	if run.StartedAt == nil || run.FinishedAt == nil {
		return nil
	}

	d := int(run.FinishedAt.Sub(*run.StartedAt).Milliseconds())

	return &d
}

func v2ErrorMessage(run *repov2.RunRow) *string {
	if run.ErrorMessage == nil {
		empty := ""
		return &empty
	}

	return run.ErrorMessage
}

// V2LogLineToGen is ToV1LogLine for a v2 log line: the same fields from a LogLineRow (the line's
// time is its id's).
func V2LogLineToGen(line *repov2.LogLineRow, opts ...PayloadOption) *gen.V1LogLine {
	o := applyPayloadOptions(opts)

	retryCount := int(line.RetryCount)
	attempt := retryCount + 1
	level := gen.V1LogLineLevel(line.Level)
	taskID := line.TaskID
	displayName := line.TaskDisplayName

	res := &gen.V1LogLine{
		CreatedAt:       line.CreatedAt(),
		Message:         line.Message,
		RetryCount:      &retryCount,
		Attempt:         &attempt,
		Metadata:        jsonToMap(line.Metadata),
		Level:           &level,
		TaskExternalId:  &taskID,
		TaskDisplayName: &displayName,
	}

	if !o.includePayloads {
		res.Message = ""
		res.Metadata = emptyJSON()
	}

	return res
}

// V2RunToTaskSummary is ToTaskSummary for a v2 run; children are the nested rows a DAG carries in
// the list, spawned how many children the run has in the OLAP table.
func V2RunToTaskSummary(run *repov2.RunRow, children []gen.V1TaskSummary, spawned int, opts ...PayloadOption) gen.V1TaskSummary {
	o := applyPayloadOptions(opts)
	createdAt := run.CreatedAt()
	retryCount := int(run.RetryCount)
	attempt := retryCount + 1
	status, isEvicted := v2Status(run.Status)
	isDurable := run.IsDurable
	stepID := run.TaskVersionID
	versionID := run.TaskVersionID
	workflowName := run.WorkflowName()
	additionalMetadata := jsonToMap(run.AdditionalMetadata)

	input := jsonToMap(run.Input)
	output := jsonToMap(run.Output)
	var payloadsRestricted *bool

	if !o.includePayloads {
		input = emptyJSON()
		output = emptyJSON()
		payloadsRestricted = boolPtr(true)
	}

	summary := gen.V1TaskSummary{
		Metadata: gen.APIResourceMeta{
			Id:        run.ID.String(),
			CreatedAt: createdAt,
			UpdatedAt: createdAt,
		},
		Input:                 input,
		Output:                output,
		Type:                  v2Kind(run.IsDAG),
		CreatedAt:             createdAt,
		DisplayName:           run.APIDisplayName(),
		Duration:              v2Duration(run),
		StartedAt:             run.StartedAt,
		FinishedAt:            run.FinishedAt,
		AdditionalMetadata:    &additionalMetadata,
		ErrorMessage:          v2ErrorMessage(run),
		Status:                status,
		TenantId:              run.TenantID,
		WorkflowId:            run.TaskVersionID,
		WorkflowName:          &workflowName,
		TaskId:                v2TaskID(run.ID),
		TaskInsertedAt:        createdAt,
		TaskExternalId:        run.ID,
		StepId:                &stepID,
		WorkflowRunExternalId: run.RootTaskID,
		WorkflowVersionId:     &versionID,
		RetryCount:            &retryCount,
		Attempt:               &attempt,
		ParentTaskExternalId:  run.ParentTaskID,
		IsEvicted:             &isEvicted,
		IsDurable:             &isDurable,
		PayloadsRestricted:    payloadsRestricted,
		NumSpawnedChildren:    max(spawned, len(children)),
		IdempotencyKey:        run.IdempotencyKey,
	}

	if run.ActionID != "" {
		actionID := run.ActionID
		summary.ActionId = &actionID
	}

	if children != nil {
		summary.Children = &children
	}

	return summary
}

// V2RunToWorkflowRun is the run half of ToWorkflowRunDetails for a v2 run.
func V2RunToWorkflowRun(run *repov2.RunRow, opts ...PayloadOption) gen.V1WorkflowRun {
	o := applyPayloadOptions(opts)
	createdAt := run.CreatedAt()
	versionID := run.TaskVersionID
	additionalMetadata := jsonToMap(run.AdditionalMetadata)
	status, _ := v2Status(run.Status)

	input := jsonToMap(run.Input)
	output := emptyJSON()
	var payloadsRestricted *bool

	if o.includePayloads {
		if len(run.Output) > 0 {
			output = jsonToMap(run.Output)
		}
	} else {
		input = emptyJSON()
		payloadsRestricted = boolPtr(true)
	}

	return gen.V1WorkflowRun{
		AdditionalMetadata:   &additionalMetadata,
		CreatedAt:            &createdAt,
		DisplayName:          run.APIDisplayName(),
		Duration:             v2Duration(run),
		ErrorMessage:         v2ErrorMessage(run),
		FinishedAt:           run.FinishedAt,
		ParentTaskExternalId: run.ParentTaskID,
		Metadata: gen.APIResourceMeta{
			Id:        run.ID.String(),
			CreatedAt: createdAt,
			UpdatedAt: createdAt,
		},
		StartedAt:          run.StartedAt,
		Status:             status,
		TenantId:           run.TenantID,
		WorkflowId:         run.TaskVersionID,
		WorkflowVersionId:  &versionID,
		Input:              input,
		Output:             output,
		PayloadsRestricted: payloadsRestricted,
	}
}

// v2TaskEventTypes maps a task topic's kinds to the v1 timeline's event types.
var v2TaskEventTypes = map[repov2.EventKind]enums.V1EventTypeOlap{
	repov2.EventKindTaskCreated:        enums.V1EventTypeOlapQUEUED,
	repov2.EventKindTaskAssigned:       enums.V1EventTypeOlapASSIGNED,
	repov2.EventKindTaskStarted:        enums.V1EventTypeOlapSTARTED,
	repov2.EventKindTaskCompleted:      enums.V1EventTypeOlapFINISHED,
	repov2.EventKindTaskFailed:         enums.V1EventTypeOlapFAILED,
	repov2.EventKindTaskCancelled:      enums.V1EventTypeOlapCANCELLED,
	repov2.EventKindTaskSkipped:        enums.V1EventTypeOlapSKIPPED,
	repov2.EventKindTaskRequeued:       enums.V1EventTypeOlapREASSIGNED,
	repov2.EventKindTaskEvicted:        enums.V1EventTypeOlapDURABLEEVICTED,
	repov2.EventKindTaskAssignmentLost: enums.V1EventTypeOlapSENTTOWORKER,
}

// V2TaskEventsToGen is ToTaskRunEventMany / ToWorkflowRunTaskRunEventsMany for a v2 task's topic.
func V2TaskEventsToGen(events []*repov2.TaskEvent, task *repov2.RunRow, opts ...PayloadOption) []gen.V1TaskEvent {
	o := applyPayloadOptions(opts)
	displayName := task.APIDisplayName()
	out := make([]gen.V1TaskEvent, 0, len(events))
	// a report without an attempt is on the task's current one: the last attempt seen
	current := 0

	for _, ev := range events {
		eventType, ok := v2TaskEventTypes[ev.Kind]

		if !ok {
			continue
		}

		if ev.Retrying {
			eventType = enums.V1EventTypeOlapRETRYING
		}

		if ev.Attempt != nil {
			current = int(*ev.Attempt)
		}

		retryCount := current
		attempt := retryCount + 1
		name := displayName
		errMsg := ""

		if ev.Error != nil {
			errMsg = *ev.Error
		}

		row := gen.V1TaskEvent{
			Id:              int(ev.ID),
			TaskId:          ev.TaskID,
			Timestamp:       ev.Timestamp,
			EventType:       eventType,
			Message:         ev.Message,
			ErrorMessage:    &errMsg,
			WorkerId:        ev.WorkerID,
			RetryCount:      &retryCount,
			Attempt:         &attempt,
			TaskDisplayName: &name,
		}

		if o.includePayloads && len(ev.Output) > 0 {
			output := string(ev.Output)
			row.Output = &output
		}

		out = append(out, row)
	}

	return out
}

// V2EventToGen is ToV1Event for a v2 user event.
func V2EventToGen(ev *repov2.Event, opts ...PayloadOption) gen.V1Event {
	o := applyPayloadOptions(opts)
	seenAt := ev.SeenAt()
	triggered := make([]gen.V1EventTriggeredRun, 0, len(ev.Runs))
	summary := gen.V1EventWorkflowRunSummary{}

	for _, run := range ev.Runs {
		triggered = append(triggered, gen.V1EventTriggeredRun{WorkflowRunId: run.ID})

		switch run.Status {
		case sqlcv2.V2OlapRunStatusQUEUED:
			summary.Queued++
		case sqlcv2.V2OlapRunStatusRUNNING, sqlcv2.V2OlapRunStatusEVICTED:
			summary.Running++
		case sqlcv2.V2OlapRunStatusCOMPLETED:
			summary.Succeeded++
		case sqlcv2.V2OlapRunStatusFAILED:
			summary.Failed++
		case sqlcv2.V2OlapRunStatusCANCELLED:
			summary.Cancelled++
		}
	}

	additionalMetadata := jsonToMap(ev.AdditionalMetadata)

	res := gen.V1Event{
		Key: ev.Key,
		Metadata: gen.APIResourceMeta{
			CreatedAt: seenAt,
			UpdatedAt: seenAt,
			Id:        ev.ID.String(),
		},
		TenantId:              ev.TenantID.String(),
		WorkflowRunSummary:    summary,
		SeenAt:                &seenAt,
		TriggeredRuns:         &triggered,
		AdditionalMetadata:    &additionalMetadata,
		TriggeringWebhookName: ev.TriggeringWebhookName,
		Scope:                 ev.Scope,
	}

	if o.includePayloads {
		payload := jsonToMap(ev.Payload)
		res.Payload = &payload
	} else {
		res.PayloadsRestricted = boolPtr(true)
	}

	return res
}

// V2Pagination is the pagination block the v1 lists compute from a total.
func V2Pagination(total, limit, offset int64) gen.PaginationResponse {
	if limit <= 0 {
		limit = 1
	}

	currentPage := (offset / limit) + 1
	nextPage := currentPage + 1
	numPages := int64(math.Ceil(float64(total) / float64(limit)))

	return gen.PaginationResponse{
		CurrentPage: &currentPage,
		NextPage:    &nextPage,
		NumPages:    &numPages,
	}
}

// V2RunToTaskTiming is ToTaskTimings for one v2 run at a depth.
func V2RunToTaskTiming(run *repov2.RunRow, depth int) gen.V1TaskTiming {
	createdAt := run.CreatedAt()
	retryCount := int(run.RetryCount)
	attempt := retryCount + 1
	status, isEvicted := v2Status(run.Status)
	queuedAt := createdAt
	workflowRunID := run.RootTaskID

	return gen.V1TaskTiming{
		Metadata: gen.APIResourceMeta{
			Id:        run.ID.String(),
			CreatedAt: createdAt,
			UpdatedAt: createdAt,
		},
		Depth:                depth,
		Attempt:              &attempt,
		RetryCount:           &retryCount,
		IsEvicted:            &isEvicted,
		ParentTaskExternalId: run.ParentTaskID,
		QueuedAt:             &queuedAt,
		StartedAt:            run.StartedAt,
		FinishedAt:           run.FinishedAt,
		Status:               status,
		TaskDisplayName:      run.APIDisplayName(),
		TaskExternalId:       run.ID,
		TaskId:               v2TaskID(run.ID),
		TaskInsertedAt:       createdAt,
		TenantId:             run.TenantID,
		WorkflowRunId:        &workflowRunID,
	}
}
