//go:build !e2e && !load && !rampup && !integration

package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/hashicorp/golang-lru/v2/expirable"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/internal/cel"
	"github.com/hatchet-dev/hatchet/pkg/config/limits"
	"github.com/hatchet-dev/hatchet/pkg/repository/cache"
	"github.com/hatchet-dev/hatchet/pkg/repository/fairpool"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/validator"
)

func newBatchTestRepository(pool *pgxpool.Pool) *TaskRepositoryImpl {
	logger := zerolog.Nop()
	queries := sqlcv1.New()
	payloadStore := NewPayloadStoreRepository(fairpool.Ungated(pool), &logger, queries, PayloadStoreRepositoryOpts{
		ExternalCutoverProcessInterval: time.Second,
		ExternalCutoverBatchSize:       1,
	})

	queueCache := cache.New(5 * time.Minute)
	taskLookupCache, _ := lru.New[taskExternalIdTenantIdTuple, *sqlcv1.FlattenExternalIdsRow](1024)
	taskKeyCache, _ := lru.New[taskExternalIdTenantIdTuple, IdInsertedAt](1024)

	boolExprEvaluator, err := cel.NewBoolExprEvaluator()

	if err != nil {
		panic(err)
	}

	shared := &sharedRepository{
		pool:                        fairpool.Ungated(pool),
		ddlPool:                     pool,
		l:                           &logger,
		v:                           validator.NewDefaultValidator(),
		queries:                     queries,
		queueCache:                  queueCache,
		concurrencyStrategyCache:    cache.New(5 * time.Minute),
		celParser:                   cel.NewCELParser(),
		boolExprEvaluator:           boolExprEvaluator,
		taskLookupCache:             taskLookupCache,
		taskKeyCache:                taskKeyCache,
		payloadStore:                payloadStore,
		tenantIdWorkflowNameCache:   expirable.NewLRU(10000, func(key string, value *sqlcv1.ListWorkflowsByNamesRow) {}, 5*time.Second),
		workflowIdNameCache:         expirable.NewLRU(10000, func(key uuid.UUID, value string) {}, time.Hour),
		stepsInWorkflowVersionCache: expirable.NewLRU(10000, func(key uuid.UUID, value []*sqlcv1.ListStepsByWorkflowVersionIdsRow) {}, 5*time.Minute),
		stepIdConfigCache:           expirable.NewLRU(10000, func(key uuid.UUID, value *sqlcv1.ListStepsByIdsRow) {}, 5*time.Minute),
		stepIdLabelsCache:           expirable.NewLRU(10000, func(key uuid.UUID, value []*sqlcv1.GetDesiredLabelsRow) {}, 5*time.Minute),
		stepIdSlotRequestsCache:     expirable.NewLRU(10000, func(key uuid.UUID, value map[string]int32) {}, 5*time.Minute),
		stepIdHasBatchConfigCache:   expirable.NewLRU(10000, func(key uuid.UUID, value bool) {}, 5*time.Minute),
		stepIdMatchConditionsCache:  expirable.NewLRU(10000, func(key uuid.UUID, value []*sqlcv1.V1StepMatchCondition) {}, 5*time.Minute),
		stepIdExpressionsCache:      expirable.NewLRU(10000, func(key uuid.UUID, value []*sqlcv1.StepExpression) {}, 5*time.Minute),
		eventKeyWorkflowsCache:      expirable.NewLRU(10000, func(key eventKeyTenantIdTuple, value []*sqlcv1.ListWorkflowsForEventsRow) {}, 5*time.Second),
	}

	shared.m = newTenantLimitRepository(shared, limits.LimitConfigFile{}, false, 5*time.Minute)

	return &TaskRepositoryImpl{
		sharedRepository:      shared,
		taskRetentionPeriod:   24 * time.Hour,
		maxInternalRetryCount: 3,
	}
}

func TestInsertTasksPersistsBatchKeys(t *testing.T) {
	pool, cleanup := setupPostgresWithMigration(t)
	defer cleanup()

	repo := newBatchTestRepository(pool)

	ctx := context.Background()

	_, err := pool.Exec(ctx, `ALTER TABLE v1_task ADD COLUMN IF NOT EXISTS batch_key TEXT`)
	require.NoError(t, err)

	_, err = pool.Exec(ctx, `ALTER TABLE v1_queue_item ADD COLUMN IF NOT EXISTS batch_key TEXT`)
	require.NoError(t, err)

	tenantID := uuid.New()
	stepID := uuid.New()
	workflowID := uuid.New()
	workflowVersionID := uuid.New()
	jobID := uuid.New()
	actionID := "batch-action"

	stepConfig := &sqlcv1.ListStepsByIdsRow{
		ID: stepID,
		ReadableId: pgtype.Text{
			String: "batch-step",
			Valid:  true,
		},
		TenantId:           tenantID,
		JobId:              jobID,
		ActionId:           actionID,
		Timeout:            sqlchelpers.TextFromStr("PT1M"),
		RetryBackoffFactor: pgtype.Float8{},
		RetryMaxBackoff:    pgtype.Int4{},
		ScheduleTimeout:    "PT1M",
		BatchGroupKey:      sqlchelpers.TextFromStr("input.batchKey"),
		WorkflowVersionId:  workflowVersionID,
		WorkflowId:         workflowID,
		DefaultPriority:    1,
	}

	stepIdsToConfig := map[uuid.UUID]*sqlcv1.ListStepsByIdsRow{
		stepID: stepConfig,
	}

	workflowRunID := uuid.New()

	makeTask := func(batchKey string) CreateTaskOpts {
		return CreateTaskOpts{
			ExternalId:         uuid.New(),
			WorkflowRunId:      workflowRunID,
			StepId:             stepID,
			Input:              &TaskInput{Input: map[string]interface{}{"batchKey": batchKey}},
			StepIndex:          0,
			InitialState:       sqlcv1.V1TaskInitialStateQUEUED,
			AdditionalMetadata: nil,
		}
	}

	tasks := []CreateTaskOpts{
		makeTask("1"),
		makeTask("2"),
	}

	_, err = repo.sharedRepository.insertTasks(ctx, repo.pool.ForShared(), tenantID, tasks, stepIdsToConfig)
	require.NoError(t, err)

	_, err = pool.Exec(ctx, `
		UPDATE v1_queue_item qi
		SET batch_key = vt.batch_key
		FROM v1_task vt
		WHERE qi.task_id = vt.id
		  AND qi.task_inserted_at = vt.inserted_at
		  AND qi.retry_count = vt.retry_count
		  AND qi.batch_key IS DISTINCT FROM vt.batch_key`)
	require.NoError(t, err)

	taskRows, err := pool.Query(ctx, `
		SELECT batch_key
		FROM v1_task
		WHERE tenant_id = $1
		ORDER BY id`,
		tenantID,
	)
	require.NoError(t, err)
	defer taskRows.Close()

	var taskKeys []string
	for taskRows.Next() {
		var key pgtype.Text
		require.NoError(t, taskRows.Scan(&key))
		require.True(t, key.Valid)
		taskKeys = append(taskKeys, key.String)
	}
	require.NoError(t, taskRows.Err())
	require.Equal(t, []string{"1", "2"}, taskKeys)

	queueRows, err := pool.Query(ctx, `
		SELECT batch_key
		FROM v1_queue_item
		WHERE tenant_id = $1
		ORDER BY task_id`,
		tenantID,
	)
	require.NoError(t, err)
	defer queueRows.Close()

	var queueKeys []string
	for queueRows.Next() {
		var key pgtype.Text
		require.NoError(t, queueRows.Scan(&key))
		require.True(t, key.Valid)
		queueKeys = append(queueKeys, key.String)
	}
	require.NoError(t, queueRows.Err())
	require.Equal(t, []string{"1", "2"}, queueKeys)
}

func TestV1TaskRuntimeDeleteTrigger_CleansUpBatchRuntime(t *testing.T) {
	pool, cleanup := setupPostgresWithMigration(t)
	defer cleanup()

	ctx := context.Background()

	tenantID := uuid.New()
	batchID := uuid.New()
	stepID := uuid.New()

	_, err := pool.Exec(ctx, `
		INSERT INTO v1_batch_runtime (tenant_id, step_id, action_id, batch_key, batch_id)
		VALUES ($1, $2, $3, $4, $5)
	`, tenantID, stepID, "test-action", "test-key", batchID)
	require.NoError(t, err)

	now := time.Now().UTC()
	timeoutAt := now.Add(time.Hour)

	for _, taskID := range []int64{1, 2} {
		_, err := pool.Exec(ctx, `
			INSERT INTO v1_task_runtime (task_id, task_inserted_at, retry_count, tenant_id, batch_id, timeout_at)
			VALUES ($1, $2, $3, $4, $5, $6)
		`, taskID, now, int32(0), tenantID, batchID, timeoutAt)
		require.NoError(t, err)
	}

	// Delete one runtime: reservation should still exist.
	_, err = pool.Exec(ctx, `
		DELETE FROM v1_task_runtime
		WHERE tenant_id = $1 AND batch_id = $2 AND task_id = $3
	`, tenantID, batchID, int64(1))
	require.NoError(t, err)

	var cnt int
	err = pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM v1_batch_runtime
		WHERE tenant_id = $1 AND batch_id = $2
	`, tenantID, batchID).Scan(&cnt)
	require.NoError(t, err)
	require.Equal(t, 1, cnt)

	// Delete the final runtime: trigger should delete the reservation.
	_, err = pool.Exec(ctx, `
		DELETE FROM v1_task_runtime
		WHERE tenant_id = $1 AND batch_id = $2
	`, tenantID, batchID)
	require.NoError(t, err)

	err = pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM v1_batch_runtime
		WHERE tenant_id = $1 AND batch_id = $2
	`, tenantID, batchID).Scan(&cnt)
	require.NoError(t, err)
	require.Equal(t, 0, cnt)
}

func insertTaskWithRetries(t *testing.T, ctx context.Context, repo *TaskRepositoryImpl, workflowName string, retries int) *V1TaskWithPayload {
	t.Helper()

	workflows := &workflowRepository{sharedRepository: repo.sharedRepository}

	opts := minimalWorkflowOpts(workflowName, "v1", nil)
	opts.Tasks[0].Retries = &retries

	wf, err := workflows.PutWorkflowVersion(ctx, internalTenantId, opts)
	require.NoError(t, err)

	steps, err := repo.queries.ListStepsByWorkflowVersionIds(ctx, repo.pool.ForShared(), sqlcv1.ListStepsByWorkflowVersionIdsParams{
		Ids:      []uuid.UUID{wf.WorkflowVersion.ID},
		Tenantid: internalTenantId,
	})
	require.NoError(t, err)
	require.Len(t, steps, 1)

	stepID := steps[0].ID

	stepIdsToConfig, err := repo.sharedRepository.listStepsByIds(ctx, repo.pool.ForShared(), internalTenantId, []uuid.UUID{stepID})
	require.NoError(t, err)
	require.Contains(t, stepIdsToConfig, stepID)

	insertedTasks, err := repo.sharedRepository.insertTasks(ctx, repo.pool.ForShared(), internalTenantId, []CreateTaskOpts{
		{
			ExternalId:    uuid.New(),
			WorkflowRunId: uuid.New(),
			StepId:        stepID,
			Input:         &TaskInput{Input: map[string]any{"key": "value"}},
			StepIndex:     0,
			InitialState:  sqlcv1.V1TaskInitialStateQUEUED,
		},
	}, stepIdsToConfig)
	require.NoError(t, err)
	require.Len(t, insertedTasks, 1)

	return insertedTasks[0]
}

func TestFailTasksRetryDecisionIsPerTask(t *testing.T) {
	pool, cleanup := setupPostgresWithMigration(t)
	defer cleanup()

	repo := newBatchTestRepository(pool)

	ctx := context.Background()

	cases := []struct {
		name           string
		retries        int
		hasRuntime     bool
		isAppError     bool
		isNonRetryable bool
		wantRetry      bool
	}{
		{name: "app error, step allows no retries", retries: 0, hasRuntime: true, isAppError: true},
		{name: "app error, step allows retries", retries: 2, hasRuntime: true, isAppError: true, wantRetry: true},
		{name: "app error, non-retryable", retries: 2, hasRuntime: true, isAppError: true, isNonRetryable: true},
		{name: "app error, no runtime", retries: 2, isAppError: true},
		{name: "internal error", hasRuntime: true, wantRetry: true},
		{name: "internal error, no runtime"},
	}

	names := make(map[int64]string, len(cases))
	opts := make([]FailTaskOpts, 0, len(cases))
	runtimes := sqlcv1.InsertBufferedTaskRuntimesParams{Tenantid: internalTenantId}
	want := make([]string, 0, len(cases))

	for i, c := range cases {
		task := insertTaskWithRetries(t, ctx, repo, fmt.Sprintf("fail-batch-%d", i), c.retries)
		names[task.ID] = c.name

		opts = append(opts, FailTaskOpts{
			TaskIdInsertedAtRetryCount: &TaskIdInsertedAtRetryCount{
				Id:         task.ID,
				InsertedAt: task.InsertedAt,
				RetryCount: task.RetryCount,
			},
			IsAppError:     c.isAppError,
			IsNonRetryable: c.isNonRetryable,
			ErrorMessage:   "task failed",
		})

		if c.hasRuntime {
			runtimes.Taskids = append(runtimes.Taskids, task.ID)
			runtimes.Taskinsertedats = append(runtimes.Taskinsertedats, task.InsertedAt)
			runtimes.Taskretrycounts = append(runtimes.Taskretrycounts, task.RetryCount)
		}

		if c.wantRetry {
			want = append(want, c.name)
		}
	}

	runtimeInsertedAtBounds := sqlchelpers.PartitionPruningTimeBounds(runtimes.Taskinsertedats)
	runtimes.Mintaskinsertedat = runtimeInsertedAtBounds.Min
	runtimes.Maxtaskinsertedat = runtimeInsertedAtBounds.Max

	require.NoError(t, repo.queries.InsertBufferedTaskRuntimes(ctx, repo.pool.ForShared(), runtimes))

	res, err := repo.FailTasks(ctx, internalTenantId, opts)
	require.NoError(t, err)

	got := make([]string, 0, len(res.RetriedTasks))
	for _, r := range res.RetriedTasks {
		got = append(got, names[r.Id])
	}

	require.ElementsMatch(t, want, got)
}

func TestResolveTaskPriority(t *testing.T) {
	tests := []struct {
		name            string
		stepPriority    pgtype.Int4
		defaultPriority int32
		triggerPriority *int32
		want            int32
	}{
		{
			name:            "no step priority, workflow default 1, no trigger priority",
			stepPriority:    pgtype.Int4{},
			defaultPriority: 1,
			triggerPriority: nil,
			want:            1,
		},
		{
			name:            "no step priority, workflow default 2, no trigger priority",
			stepPriority:    pgtype.Int4{},
			defaultPriority: 2,
			triggerPriority: nil,
			want:            2,
		},
		{
			name:            "step priority 3 overrides workflow default 1",
			stepPriority:    pgtype.Int4{Int32: 3, Valid: true},
			defaultPriority: 1,
			triggerPriority: nil,
			want:            3,
		},
		{
			name:            "lower step priority 1 still overrides higher workflow default 3",
			stepPriority:    pgtype.Int4{Int32: 1, Valid: true},
			defaultPriority: 3,
			triggerPriority: nil,
			want:            1,
		},
		{
			name:            "trigger priority 3 overrides step priority 2",
			stepPriority:    pgtype.Int4{Int32: 2, Valid: true},
			defaultPriority: 1,
			triggerPriority: int32Ptr(3),
			want:            3,
		},
		{
			name:            "trigger priority 1 overrides step priority 3",
			stepPriority:    pgtype.Int4{Int32: 3, Valid: true},
			defaultPriority: 2,
			triggerPriority: int32Ptr(1),
			want:            1,
		},
		{
			name:            "no priorities set falls back to 1",
			stepPriority:    pgtype.Int4{},
			defaultPriority: 0,
			triggerPriority: nil,
			want:            1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stepConfig := &sqlcv1.ListStepsByIdsRow{
				Priority:        tc.stepPriority,
				DefaultPriority: tc.defaultPriority,
			}

			require.Equal(t, tc.want, resolveTaskPriority(stepConfig, tc.triggerPriority))
		})
	}
}

func TestResolveChildTaskPriority(t *testing.T) {
	tests := []struct {
		name              string
		isDagOrchestrator bool
		triggerPriority   *int32
		want              pgtype.Int4
	}{
		{
			name:              "orchestrator without trigger priority stays unset",
			isDagOrchestrator: true,
			triggerPriority:   nil,
			want:              pgtype.Int4{},
		},
		{
			name:              "orchestrator with trigger priority propagates it",
			isDagOrchestrator: true,
			triggerPriority:   int32Ptr(3),
			want:              pgtype.Int4{Int32: 3, Valid: true},
		},
		{
			name:              "non-orchestrator never propagates",
			isDagOrchestrator: false,
			triggerPriority:   int32Ptr(3),
			want:              pgtype.Int4{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stepConfig := &sqlcv1.ListStepsByIdsRow{
				IsDagOrchestrator: tc.isDagOrchestrator,
			}

			require.Equal(t, tc.want, resolveChildTaskPriority(stepConfig, tc.triggerPriority))
		})
	}
}

// TestCreateStepOptsChecksumStability guards the workflow version checksum: an unset task priority
// must not add a "priority" key to the serialized step options, so existing workflows keep their
// checksums.
func TestCreateStepOptsChecksumStability(t *testing.T) {
	unset, err := json.Marshal(CreateStepOpts{ReadableId: "step-a", Action: "action-a"})
	require.NoError(t, err)
	require.NotContains(t, string(unset), `"priority"`)

	p2 := int32(2)
	set, err := json.Marshal(CreateStepOpts{ReadableId: "step-a", Action: "action-a", Priority: &p2})
	require.NoError(t, err)
	require.Contains(t, string(set), `"priority":2`)
	require.NotEqual(t, string(unset), string(set))
}
