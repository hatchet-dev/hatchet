package repository

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

// dagOrchestratorActionSuffix ends the action id of the orchestrator step the engine adds to
// a DAG workflow when the tenant runs the DAG operator.
const dagOrchestratorActionSuffix = "_orchestrator"

// dagOrchestratorActionRegex is the form DAGOrchestratorActionId produces: a lower-cased
// workflow name (the hatchetName alphabet) followed by the suffix. It admits no ":", so it is
// disjoint from the "service:verb" action ids workers register, and no ";", the separator
// the worker action hash frames ids with.
var dagOrchestratorActionRegex = regexp.MustCompile(`^[a-z0-9.\-_]+_orchestrator$`)

// DAGOrchestratorActionId is the action id of the orchestrator step of the named workflow.
// It has no ":", so ParseActionID rejects it and no SDK or GRPC worker can register it: only
// the engine's DAG operator holds orchestrator actions, and the operator service admits them
// on DAG operator sessions alone (see IsDAGOrchestratorActionId).
func DAGOrchestratorActionId(workflowName string) string {
	return strings.ToLower(workflowName + dagOrchestratorActionSuffix)
}

// IsDAGOrchestratorActionId reports whether id is an orchestrator action id as
// DAGOrchestratorActionId produces it.
func IsDAGOrchestratorActionId(id string) bool {
	return dagOrchestratorActionRegex.MatchString(id)
}

// Step names must be unique within a workflow, so the orchestrator can only take the workflow
// name when no task in the workflow already has it.
func dagOrchestratorReadableId(workflowName string, taskReadableIds []string) string {
	readableId := workflowName

	for slices.Contains(taskReadableIds, readableId) {
		readableId += dagOrchestratorActionSuffix
	}

	return readableId
}

// PutDynamicDagWorkflowVersion registers dagName as a workflow whose steps are copies of the
// nodes' standalone task steps as they are stored now, and returns the version to run. Each node
// sets ReadableId to the standalone task's name, and may set Parents and TriggerConditions.
// Sending the same nodes again returns the existing version.
func (r *workflowRepository) PutDynamicDagWorkflowVersion(ctx context.Context, tenantId uuid.UUID, dagName string, nodes []CreateStepOpts) (uuid.UUID, error) {
	invalid := func(format string, args ...any) error {
		return &TriggerOptInvalidArgumentError{Err: fmt.Errorf(format, args...)}
	}

	workflowNames := []string{dagName}

	for _, node := range nodes {
		workflowNames = append(workflowNames, node.ReadableId)
	}

	db := r.pool.ForTenant(tenantId)

	workflows, err := r.listWorkflowsByNames(ctx, db, tenantId, workflowNames)

	if err != nil {
		return uuid.Nil, err
	}

	taskVersionIds := make([]uuid.UUID, 0, len(workflows))

	for _, w := range workflows {
		if w.WorkflowName == dagName {
			if !w.IsDynamicDag {
				return uuid.Nil, invalid("workflow %q already exists and is not a dynamic dag", dagName)
			}

			continue
		}

		taskVersionIds = append(taskVersionIds, w.WorkflowVersionId)
	}

	taskSteps, err := r.queries.ListStepsByWorkflowVersionIds(ctx, db, sqlcv1.ListStepsByWorkflowVersionIdsParams{
		Tenantid: tenantId,
		Ids:      taskVersionIds,
	})

	if err != nil {
		return uuid.Nil, fmt.Errorf("failed to list steps: %w", err)
	}

	workflowNameToSteps := make(map[string][]*sqlcv1.ListStepsByWorkflowVersionIdsRow, len(taskVersionIds))

	for _, step := range taskSteps {
		workflowNameToSteps[step.WorkflowName] = append(workflowNameToSteps[step.WorkflowName], step)
	}

	for i, node := range nodes {
		sourceSteps, ok := workflowNameToSteps[node.ReadableId]

		if !ok {
			return uuid.Nil, invalid("task %q is not registered", node.ReadableId)
		}

		if len(sourceSteps) != 1 {
			return uuid.Nil, invalid("%q is not a standalone task; dynamic dag nodes must be standalone tasks", node.ReadableId)
		}

		nodes[i].Action = sourceSteps[0].ActionId
		nodes[i].CopyConfigFromStepId = &sourceSteps[0].ID
	}

	// rejects duplicate nodes, parents that are not nodes, and cycles
	if _, err := orderWorkflowStepsV1(nodes); err != nil {
		return uuid.Nil, invalid("%w", err)
	}

	description := ""

	version, err := r.PutWorkflowVersion(ctx, tenantId, &CreateWorkflowVersionOpts{
		Name:         dagName,
		Description:  &description,
		Tasks:        nodes,
		IsDynamicDag: true,
	})

	if err != nil {
		return uuid.Nil, fmt.Errorf("could not register dynamic dag workflow %q: %w", dagName, err)
	}

	return version.WorkflowVersion.ID, nil
}
