//go:build !e2e && !load && !rampup && !integration

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

type createdTaskState struct {
	isDagOrchestrator bool
	initialState      sqlcv1.V1TaskInitialState
	reason            *string
}

func createdTaskStates(t *testing.T, ctx context.Context, pool *pgxpool.Pool, workflowId uuid.UUID) []createdTaskState {
	t.Helper()

	rows, err := pool.Query(ctx, `
		SELECT is_dag_orchestrator, initial_state, initial_state_reason
		FROM v1_task
		WHERE tenant_id = $1 AND workflow_id = $2
	`, internalTenantId, workflowId)
	require.NoError(t, err)
	defer rows.Close()

	var states []createdTaskState

	for rows.Next() {
		var s createdTaskState
		require.NoError(t, rows.Scan(&s.isDagOrchestrator, &s.initialState, &s.reason))
		states = append(states, s)
	}

	require.NoError(t, rows.Err())

	return states
}

func TestTriggerExpressionErrorsCreateFailedRuns(t *testing.T) {
	pool, cleanup := setupPostgresWithMigration(t)
	t.Cleanup(cleanup)

	ctx := context.Background()

	shared := newBatchTestRepository(pool).sharedRepository
	workflows := &workflowRepository{sharedRepository: shared}
	filters := newFilterRepository(shared)
	triggers := newTriggerRepository(shared)

	pushEvent := func(t *testing.T, key string, scope *string, data string) *TriggerFromEventsResult {
		t.Helper()

		result, err := triggers.TriggerFromEvents(ctx, internalTenantId, []EventTriggerOpts{
			{
				ExternalId: uuid.New(),
				SeenAt:     time.Now(),
				Key:        key,
				Data:       []byte(data),
				Scope:      scope,
			},
		})
		require.NoError(t, err)

		return result
	}

	register := func(t *testing.T, opts *CreateWorkflowVersionOpts) uuid.UUID {
		t.Helper()

		version, err := workflows.PutWorkflowVersion(ctx, internalTenantId, opts)
		require.NoError(t, err)

		return version.WorkflowVersion.WorkflowId
	}

	addFailingFilter := func(t *testing.T, workflowId uuid.UUID, scope string) {
		t.Helper()

		_, err := filters.CreateFilter(ctx, internalTenantId, CreateFilterOpts{
			Workflowid: workflowId,
			Scope:      scope,
			Expression: `input.missing == "x"`,
			Payload:    []byte(`{}`),
		})
		require.NoError(t, err)
	}

	t.Run("filter error on a single task", func(t *testing.T) {
		const key = "filter-error:single"
		scope := "single"

		opts := minimalWorkflowOpts("filter-error-single", "v1", nil)
		opts.EventTriggers = []string{key}
		workflowId := register(t, opts)
		addFailingFilter(t, workflowId, scope)

		result := pushEvent(t, key, &scope, `{}`)
		assert.Len(t, result.CELEvaluationFailures, 1)

		states := createdTaskStates(t, ctx, pool, workflowId)
		require.Len(t, states, 1)
		assert.Equal(t, sqlcv1.V1TaskInitialStateFAILED, states[0].initialState)
		require.NotNil(t, states[0].reason)
		assert.Contains(t, *states[0].reason, "failed to evaluate filter")
		assert.Contains(t, *states[0].reason, "no such key")
	})

	t.Run("filter error on an operator dag", func(t *testing.T) {
		const key = "filter-error:dag"
		scope := "dag"

		opts := minimalWorkflowOpts("filter-error-dag", "v1", nil)
		opts.EventTriggers = []string{key}
		opts.Tasks = append(opts.Tasks, CreateStepOpts{
			ReadableId: "step2",
			Action:     "integration:step2",
			Parents:    []string{"step1"},
		})
		workflowId := register(t, opts)
		addFailingFilter(t, workflowId, scope)

		pushEvent(t, key, &scope, `{}`)

		states := createdTaskStates(t, ctx, pool, workflowId)
		require.NotEmpty(t, states)

		sawOrchestrator := false

		for _, s := range states {
			sawOrchestrator = sawOrchestrator || s.isDagOrchestrator
			assert.Equal(t, sqlcv1.V1TaskInitialStateFAILED, s.initialState, "no task of a run whose filter errored may be queued")
		}

		require.True(t, sawOrchestrator, "the dag should run through the operator")

		for _, s := range states {
			if s.isDagOrchestrator {
				require.NotNil(t, s.reason)
				assert.Contains(t, *s.reason, "failed to evaluate filter")
			}
		}
	})

	t.Run("filter error on a dag without an orchestrator step", func(t *testing.T) {
		const key = "filter-error:legacy-dag"
		scope := "legacy-dag"

		opts := minimalWorkflowOpts("filter-error-legacy-dag", "v1", nil)
		opts.EventTriggers = []string{key}
		opts.Tasks = append(opts.Tasks, CreateStepOpts{
			ReadableId: "step2",
			Action:     "integration:step2",
			Parents:    []string{"step1"},
		})
		opts.OnFailure = &CreateStepOpts{
			ReadableId: "on-failure",
			Action:     "integration:on-failure",
		}
		workflowId := register(t, opts)
		addFailingFilter(t, workflowId, scope)

		// versions registered before the DAG operator have no orchestrator step
		_, err := pool.Exec(ctx, `
			DELETE FROM "Step" s
			USING "Job" j, "WorkflowVersion" wv
			WHERE s."jobId" = j."id" AND j."workflowVersionId" = wv."id"
				AND wv."workflowId" = $1 AND s."isDagOrchestrator"
		`, workflowId)
		require.NoError(t, err)

		var onFailureStepId uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `
			SELECT s."id"
			FROM "Step" s
			JOIN "Job" j ON j."id" = s."jobId"
			JOIN "WorkflowVersion" wv ON wv."id" = j."workflowVersionId"
			WHERE wv."workflowId" = $1 AND j."kind" = 'ON_FAILURE'
		`, workflowId).Scan(&onFailureStepId))

		pushEvent(t, key, &scope, `{}`)

		states := createdTaskStates(t, ctx, pool, workflowId)
		require.NotEmpty(t, states)

		for _, s := range states {
			assert.False(t, s.isDagOrchestrator)
			assert.Equal(t, sqlcv1.V1TaskInitialStateFAILED, s.initialState, "no task of a run whose filter errored may be queued")
		}

		var onFailureMatches int
		require.NoError(t, pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM v1_match WHERE tenant_id = $1 AND trigger_step_id = $2
		`, internalTenantId, onFailureStepId).Scan(&onFailureMatches))
		assert.Equal(t, 0, onFailureMatches, "the on-failure step must not wait on the failed root tasks")

		var onFailureTasks int
		require.NoError(t, pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM v1_task WHERE tenant_id = $1 AND step_id = $2 AND initial_state = 'FAILED'
		`, internalTenantId, onFailureStepId).Scan(&onFailureTasks))
		assert.Equal(t, 1, onFailureTasks, "the on-failure task is created already failed")
	})

	t.Run("idempotency key error claims no key", func(t *testing.T) {
		const key = "idempotency-error"

		opts := minimalWorkflowOpts("idempotency-error", "v1", nil)
		opts.EventTriggers = []string{key}
		opts.Idempotency = &IdempotencyConfig{
			Expression: "input.missing",
			TTLMs:      60_000,
			Method:     sqlcv1.IdempotencyMethodTTL,
		}
		workflowId := register(t, opts)

		result := pushEvent(t, key, nil, `{}`)
		assert.Len(t, result.CELEvaluationFailures, 1)

		states := createdTaskStates(t, ctx, pool, workflowId)
		require.Len(t, states, 1)
		assert.Equal(t, sqlcv1.V1TaskInitialStateFAILED, states[0].initialState)
		require.NotNil(t, states[0].reason)
		assert.Contains(t, *states[0].reason, "idempotency key")

		countKeys := func() int {
			var n int
			require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM v1_idempotency_key WHERE tenant_id = $1`, internalTenantId).Scan(&n))
			return n
		}

		assert.Equal(t, 0, countKeys())

		// once the input carries the key, the run is created normally and claims it
		pushEvent(t, key, nil, `{"missing": "k"}`)

		states = createdTaskStates(t, ctx, pool, workflowId)
		require.Len(t, states, 2)
		assert.Equal(t, 1, countKeys())
	})
}
