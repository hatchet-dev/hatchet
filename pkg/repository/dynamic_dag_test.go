//go:build !e2e && !load && !rampup && !integration

package repository

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func TestPutDynamicDagWorkflowVersion(t *testing.T) {
	pool, cleanup := setupPostgresWithMigration(t)
	defer cleanup()

	ctx := context.Background()
	repo := &workflowRepository{sharedRepository: newBatchTestRepository(pool).sharedRepository}

	desc := ""
	retries := 3
	timeout := "30s"
	maxRuns := int32(2)
	strategy := "GROUP_ROUND_ROBIN"
	keyExpr := "input.key"
	units := 2
	labelValue := "gpu"
	required := true

	_, err := repo.PutWorkflowVersion(ctx, internalTenantId, &CreateWorkflowVersionOpts{
		Name:        "first",
		Description: &desc,
		Tasks: []CreateStepOpts{{
			ReadableId:          "first",
			Action:              "first:first",
			Retries:             &retries,
			Timeout:             &timeout,
			SlotRequests:        map[string]int32{SlotTypeDefault: 4},
			DesiredWorkerLabels: map[string]DesiredWorkerLabelOpts{"kind": {Key: "kind", StrValue: &labelValue, Required: &required}},
			RateLimits:          []CreateWorkflowStepRateLimitOpts{{Key: "rl", KeyExpr: &keyExpr, Units: &units}},
			Concurrency:         []CreateConcurrencyOpts{{Expression: "input.group", MaxRuns: &maxRuns, LimitStrategy: &strategy}},
			BatchConfig:         &StepBatchConfig{BatchMaxSize: 10},
		}},
	})
	require.NoError(t, err)

	_, err = repo.PutWorkflowVersion(ctx, internalTenantId, &CreateWorkflowVersionOpts{
		Name:        "second",
		Description: &desc,
		Tasks:       []CreateStepOpts{{ReadableId: "second", Action: "second:second"}},
	})
	require.NoError(t, err)

	sleepFor := "10s"
	nodes := func() []CreateStepOpts {
		return []CreateStepOpts{
			{ReadableId: "first", TriggerConditions: []CreateStepMatchConditionOpt{}},
			{
				ReadableId: "second",
				Parents:    []string{"first"},
				TriggerConditions: []CreateStepMatchConditionOpt{{
					MatchConditionKind: "SLEEP",
					ReadableDataKey:    "sleep",
					Action:             "QUEUE",
					OrGroupId:          uuid.New(),
					SleepDuration:      &sleepFor,
				}},
			},
		}
	}

	versionId, err := repo.PutDynamicDagWorkflowVersion(ctx, internalTenantId, "my-dag", nodes())
	require.NoError(t, err)

	sameVersionId, err := repo.PutDynamicDagWorkflowVersion(ctx, internalTenantId, "my-dag", nodes())
	require.NoError(t, err)
	assert.Equal(t, versionId, sameVersionId)

	_, err = repo.PutDynamicDagWorkflowVersion(ctx, internalTenantId, "first", nodes())
	require.ErrorContains(t, err, "is not a dynamic dag")

	steps, err := repo.ListStepsByWorkflowVersionId(ctx, internalTenantId, versionId)
	require.NoError(t, err)

	readableIdToStep := make(map[string]*sqlcv1.ListStepsByWorkflowVersionIdsRow, len(steps))
	stepIds := make([]uuid.UUID, 0, len(steps))

	for _, step := range steps {
		readableIdToStep[step.ReadableId.String] = step
		stepIds = append(stepIds, step.ID)
	}

	first := readableIdToStep["first"]
	require.NotNil(t, first)
	assert.Equal(t, "first:first", first.ActionId)
	assert.Equal(t, int32(3), first.Retries)
	assert.Equal(t, "30s", first.Timeout.String)

	second := readableIdToStep["second"]
	require.NotNil(t, second)
	assert.Equal(t, []uuid.UUID{first.ID}, second.Parents)

	matchConditions, err := repo.ListStepMatchConditions(ctx, internalTenantId, stepIds)
	require.NoError(t, err)
	require.Len(t, matchConditions, 1)
	assert.Equal(t, second.ID, matchConditions[0].StepID)
	assert.Equal(t, "10s", matchConditions[0].SleepDuration.String)

	// no repository method reads these tables back
	var labels, rateLimitExpressions, concurrency, batchMaxSize, slotUnits int

	err = pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM "StepDesiredWorkerLabel" WHERE "stepId" = $1 AND "strValue" = 'gpu' AND required),
			(SELECT count(*) FROM "StepExpression" WHERE "stepId" = $1),
			(SELECT count(*) FROM v1_step_concurrency WHERE step_id = $1 AND max_concurrency = 2 AND workflow_version_id = $2),
			(SELECT batch_max_size FROM v1_step_batch_config WHERE step_id = $1),
			(SELECT units FROM v1_step_slot_request WHERE step_id = $1 AND slot_type = 'default')
	`, first.ID, versionId).Scan(&labels, &rateLimitExpressions, &concurrency, &batchMaxSize, &slotUnits)
	require.NoError(t, err)

	assert.Equal(t, 1, labels)
	assert.Equal(t, 3, rateLimitExpressions)
	assert.Equal(t, 1, concurrency)
	assert.Equal(t, 10, batchMaxSize)
	assert.Equal(t, 4, slotUnits)
}
