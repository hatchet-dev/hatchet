package v2

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"

	v1contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

// NewTriggeredTask is the new task a trigger request asks for, with what the request itself says
// about it: the caller adds the task's version and its parent. The request is validated as v1 does
// (pkg/repository/trigger.go, NewTriggerTaskData), whichever RPC it came in on; an error is the
// request's fault.
func NewTriggeredTask(req *v1contracts.TriggerWorkflowRequest) (CreateTaskOpts, error) {
	taskID, err := uuid.NewV7()

	if err != nil {
		return CreateTaskOpts{}, err
	}

	// a child is a run of its own too, as v1 gives a child its own workflow run: every triggered
	// task is its own root
	task := CreateTaskOpts{ID: taskID, RootTaskID: taskID, Input: []byte(req.Input), Priority: req.Priority}

	if err := v1.ValidateJSONB(task.Input, "payload"); err != nil {
		return CreateTaskOpts{}, err
	}

	if req.GetAdditionalMetadata() != "" {
		task.AdditionalMetadata = []byte(*req.AdditionalMetadata)

		if err := v1.ValidateJSONB(task.AdditionalMetadata, "additionalMetadata"); err != nil {
			return CreateTaskOpts{}, err
		}
	}

	if p := req.Priority; p != nil && (*p < 1 || *p > 3) {
		return CreateTaskOpts{}, fmt.Errorf("%w, got %d", ErrInvalidPriority, *p)
	}

	if req.GetDesiredWorkerId() != "" {
		workerID, err := uuid.Parse(*req.DesiredWorkerId)

		if err != nil {
			return CreateTaskOpts{}, fmt.Errorf("desiredWorkerId must be a valid UUID: %w", err)
		}

		task.DesiredWorkerID = &workerID
	}

	if len(req.DesiredWorkerLabels) > 0 {
		// the JSON v1 stores for a run's desired labels
		labels := make([]*sqlcv1.GetDesiredLabelsRow, 0, len(req.DesiredWorkerLabels))

		for key, label := range req.DesiredWorkerLabels {
			labels = append(labels, v1.ProtoToDesiredWorkerLabel(key, label.StrValue, label.IntValue, label.Required, label.Weight, label.Comparator))
		}

		if task.DesiredWorkerLabels, err = json.Marshal(labels); err != nil {
			return CreateTaskOpts{}, fmt.Errorf("could not encode desired worker labels: %w", err)
		}
	}

	return task, nil
}

// InheritParentMetadata is v1's injectParentIDs (pkg/repository/trigger.go): the child's metadata
// seeded with the parent's custom keys, the child's own keys winning, plus the parent's run and
// task ids under the hatchet__ keys workflow code reads.
func InheritParentMetadata(additionalMetadata, parentAdditionalMetadata []byte, parentRunID, parentTaskID uuid.UUID) []byte {
	meta := make(map[string]interface{})

	if len(parentAdditionalMetadata) > 0 {
		parentMeta := make(map[string]interface{})

		if err := json.Unmarshal(parentAdditionalMetadata, &parentMeta); err == nil {
			for k, v := range parentMeta {
				if !strings.HasPrefix(k, "hatchet__") {
					meta[k] = v
				}
			}
		}
	}

	if len(additionalMetadata) > 0 {
		childMeta := make(map[string]interface{})

		if err := json.Unmarshal(additionalMetadata, &childMeta); err == nil {
			for k, v := range childMeta {
				meta[k] = v
			}
		}
	}

	meta["hatchet__parent_workflow_run_id"] = parentRunID.String()
	meta["hatchet__parent_step_run_id"] = parentTaskID.String()

	out, err := json.Marshal(meta)

	if err != nil {
		return additionalMetadata
	}

	return out
}
