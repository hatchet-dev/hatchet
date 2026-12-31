//go:build !e2e && !load && !rampup && !integration

package repository

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestMarkSandboxTurn(t *testing.T) {
	for _, sent := range []string{
		``,
		`null`,
		`["hatchet__triggered_by_worker"]`,
		`{"team":"a"}`,
		`{"hatchet__triggered_by_worker":"true"}`,
		`{"\u0068atchet__triggered_by_worker":"true"}`,
		`{"hatchet__triggered_by_worker":"false","hatchet__triggered_by_worker":"true"}`,
	} {
		for _, byWorker := range []bool{true, false} {
			marked, err := markSandboxTurn([]byte(sent), byWorker)
			require.NoError(t, err)
			require.Equal(t, byWorker, SandboxTurnTriggeredByWorker(marked), "sent %s, stored %s", sent, marked)
		}
	}

	marked, err := markSandboxTurn([]byte(`{"team":"a","n":12345678901234567890}`), true)
	require.NoError(t, err)
	require.Equal(t, `{"hatchet__triggered_by_worker":"true","n":12345678901234567890,"team":"a"}`, string(marked))
}

func TestSandboxTurnsRecordWhetherAWorkerTriggeredThem(t *testing.T) {
	pool, cleanup := setupPostgresWithMigration(t)
	t.Cleanup(cleanup)

	ctx := context.Background()

	shared := newBatchTestRepository(pool).sharedRepository
	workflows := &workflowRepository{sharedRepository: shared}
	triggers := newTriggerRepository(shared)

	register := func(name string, tasks ...CreateStepOpts) uuid.UUID {
		opts := minimalWorkflowOpts(name, "v1", nil)
		opts.Tasks = tasks

		version, err := workflows.PutWorkflowVersion(ctx, internalTenantId, opts)
		require.NoError(t, err)

		return version.WorkflowVersion.ID
	}

	sandboxStep := CreateStepOpts{ReadableId: "sandbox", Action: SandboxActionId}
	sandboxAction := SandboxActionId

	register(SandboxWorkflowName, sandboxStep)
	register("shares-the-action", sandboxStep)
	register("unrelated", CreateStepOpts{ReadableId: "step1", Action: "integration:step1"})
	dagVersion := register("dag", sandboxStep, CreateStepOpts{ReadableId: "step2", Action: "integration:step2"})

	for _, tc := range []struct {
		name string
		opts TriggerTaskData
		want string
	}{
		{"from a worker", TriggerTaskData{WorkflowName: SandboxWorkflowName, TriggeredByWorker: true, AdditionalMetadata: []byte(`{"team":"a"}`)}, `{"team":"a","hatchet__triggered_by_worker":"true"}`},
		{"from another caller", TriggerTaskData{WorkflowName: SandboxWorkflowName, AdditionalMetadata: []byte(`{"team":"a"}`)}, `{"team":"a"}`},
		{"from another caller that sent the key", TriggerTaskData{WorkflowName: SandboxWorkflowName, AdditionalMetadata: []byte(`{"team":"a","hatchet__triggered_by_worker":"true"}`)}, `{"team":"a"}`},
		{"as a dag step", TriggerTaskData{WorkflowName: "dag", WorkflowVersionId: &dagVersion, TargetActionId: &sandboxAction, AdditionalMetadata: []byte(`{"hatchet__triggered_by_worker":"true"}`)}, `{}`},
		{"through another workflow", TriggerTaskData{WorkflowName: "shares-the-action", TriggeredByWorker: true, AdditionalMetadata: []byte(`{"team":"a"}`)}, `{"team":"a"}`},
		{"unrelated workflow", TriggerTaskData{WorkflowName: "unrelated", AdditionalMetadata: []byte(`{"hatchet__triggered_by_worker":"sent"}`)}, `{"hatchet__triggered_by_worker":"sent"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.opts.Data = []byte(`{}`)

			// trigger options cross the message queue as JSON
			sent, err := json.Marshal(&WorkflowNameTriggerOpts{TriggerTaskData: &tc.opts, ExternalId: uuid.New()})
			require.NoError(t, err)

			var received WorkflowNameTriggerOpts
			require.NoError(t, json.Unmarshal(sent, &received))

			tasks, _, _, _, err := triggers.TriggerFromWorkflowNames(ctx, internalTenantId, []*WorkflowNameTriggerOpts{&received})
			require.NoError(t, err)
			require.Len(t, tasks, 1)

			var stored []byte
			require.NoError(t, pool.QueryRow(ctx, `SELECT additional_metadata - 'traceparent' FROM v1_task WHERE id = $1 AND inserted_at = $2`, tasks[0].ID, tasks[0].InsertedAt).Scan(&stored))
			require.JSONEq(t, tc.want, string(stored))
		})
	}
}
