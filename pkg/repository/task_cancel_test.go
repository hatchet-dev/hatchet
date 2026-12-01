//go:build !e2e && !load && !rampup && !integration

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

// insertStandaloneTask inserts a single queued task that is its own workflow run, so it can be
// looked up by ListFinalizedWorkflowRuns using the task's external id.
func insertStandaloneTask(t *testing.T, ctx context.Context, repo *TaskRepositoryImpl, workflowName string, retries int) *V1TaskWithPayload {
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

	stepIdsToConfig, err := repo.sharedRepository.listStepsByIds(ctx, repo.pool.ForShared(), internalTenantId, []uuid.UUID{steps[0].ID})
	require.NoError(t, err)

	externalId := uuid.New()

	insertedTasks, err := repo.sharedRepository.insertTasks(ctx, repo.pool.ForShared(), internalTenantId, []CreateTaskOpts{
		{
			ExternalId:    externalId,
			WorkflowRunId: externalId,
			StepId:        steps[0].ID,
			Input:         &TaskInput{Input: map[string]any{}},
			StepIndex:     0,
			InitialState:  sqlcv1.V1TaskInitialStateQUEUED,
		},
	}, stepIdsToConfig)
	require.NoError(t, err)
	require.Len(t, insertedTasks, 1)

	return insertedTasks[0]
}

func cancelledOutputEvent(t *testing.T, ctx context.Context, repo *TaskRepositoryImpl, task *V1TaskWithPayload) *TaskOutputEvent {
	t.Helper()

	finalized, err := repo.ListFinalizedWorkflowRuns(ctx, internalTenantId, []uuid.UUID{task.ExternalID})
	require.NoError(t, err)
	require.Len(t, finalized, 1)
	require.Len(t, finalized[0].OutputEvents, 1)

	event := finalized[0].OutputEvents[0]
	require.Equal(t, sqlcv1.V1TaskEventTypeCANCELLED, event.EventType)

	return event
}

func TestCancelTasksRecordsErrorMessageOnFinalizedRun(t *testing.T) {
	pool, cleanup := setupPostgresWithMigration(t)
	defer cleanup()

	repo := newBatchTestRepository(pool)
	ctx := context.Background()

	timedOut := insertStandaloneTask(t, ctx, repo, "cancel-with-reason", 0)
	plain := insertStandaloneTask(t, ctx, repo, "cancel-without-reason", 0)

	_, err := repo.CancelTasks(ctx, internalTenantId, []CancelTaskOpts{
		{
			TaskIdInsertedAtRetryCount: TaskIdInsertedAtRetryCount{
				Id:         timedOut.ID,
				InsertedAt: timedOut.InsertedAt,
				RetryCount: timedOut.RetryCount,
			},
			ErrorMessage: "Scheduling timed out",
		},
		{
			TaskIdInsertedAtRetryCount: TaskIdInsertedAtRetryCount{
				Id:         plain.ID,
				InsertedAt: plain.InsertedAt,
				RetryCount: plain.RetryCount,
			},
		},
	})
	require.NoError(t, err)

	require.Equal(t, "Scheduling timed out", cancelledOutputEvent(t, ctx, repo, timedOut).ErrorMessage)
	require.Empty(t, cancelledOutputEvent(t, ctx, repo, plain).ErrorMessage)
}

func TestCancelTasksKeepsEachTasksErrorMessageWhenOptsRepeat(t *testing.T) {
	pool, cleanup := setupPostgresWithMigration(t)
	defer cleanup()

	repo := newBatchTestRepository(pool)
	ctx := context.Background()

	first := insertStandaloneTask(t, ctx, repo, "cancel-repeated-first", 0)
	second := insertStandaloneTask(t, ctx, repo, "cancel-repeated-second", 0)

	key := func(task *V1TaskWithPayload) TaskIdInsertedAtRetryCount {
		return TaskIdInsertedAtRetryCount{Id: task.ID, InsertedAt: task.InsertedAt, RetryCount: task.RetryCount}
	}

	// The second task is listed before the first and the first appears twice: the first listing of
	// each task wins, and each task keeps its own message.
	_, err := repo.CancelTasks(ctx, internalTenantId, []CancelTaskOpts{
		{TaskIdInsertedAtRetryCount: key(second), ErrorMessage: "second reason"},
		{TaskIdInsertedAtRetryCount: key(first), ErrorMessage: "first reason"},
		{TaskIdInsertedAtRetryCount: key(first), ErrorMessage: "ignored duplicate"},
	})
	require.NoError(t, err)

	require.Equal(t, "first reason", cancelledOutputEvent(t, ctx, repo, first).ErrorMessage)
	require.Equal(t, "second reason", cancelledOutputEvent(t, ctx, repo, second).ErrorMessage)
}

func TestCancelTasksRecordsErrorMessageOnRetryAttempt(t *testing.T) {
	pool, cleanup := setupPostgresWithMigration(t)
	defer cleanup()

	repo := newBatchTestRepository(pool)
	ctx := context.Background()

	task := insertStandaloneTask(t, ctx, repo, "cancel-retry-attempt", 1)
	firstAttempt := TaskIdInsertedAtRetryCount{Id: task.ID, InsertedAt: task.InsertedAt, RetryCount: task.RetryCount}

	// The first attempt runs and fails with an app error, so the task is queued again as retry 1.
	runtimes := sqlcv1.InsertBufferedTaskRuntimesParams{
		Tenantid:        internalTenantId,
		Taskids:         []int64{task.ID},
		Taskinsertedats: []pgtype.Timestamptz{task.InsertedAt},
		Taskretrycounts: []int32{task.RetryCount},
	}
	bounds := sqlchelpers.PartitionPruningTimeBounds(runtimes.Taskinsertedats)
	runtimes.Mintaskinsertedat = bounds.Min
	runtimes.Maxtaskinsertedat = bounds.Max
	require.NoError(t, repo.queries.InsertBufferedTaskRuntimes(ctx, repo.pool.ForShared(), runtimes))

	failed, err := repo.FailTasks(ctx, internalTenantId, []FailTaskOpts{
		{TaskIdInsertedAtRetryCount: &firstAttempt, IsAppError: true, ErrorMessage: "first attempt failed"},
	})
	require.NoError(t, err)
	require.Len(t, failed.RetriedTasks, 1)

	retry := firstAttempt
	retry.RetryCount++

	_, err = repo.CancelTasks(ctx, internalTenantId, []CancelTaskOpts{
		{TaskIdInsertedAtRetryCount: retry, ErrorMessage: SchedulingTimedOutErrorMessage},
	})
	require.NoError(t, err)

	event := cancelledOutputEvent(t, ctx, repo, task)
	require.Equal(t, retry.RetryCount, event.RetryCount)
	require.Equal(t, SchedulingTimedOutErrorMessage, event.ErrorMessage)
}

func TestExpirePausedWorkflowQueueItemsRecordsEmptyErrorMessage(t *testing.T) {
	pool, cleanup := setupPostgresWithMigration(t)
	defer cleanup()

	repo := newBatchTestRepository(pool)
	workflows := &workflowRepository{sharedRepository: repo.sharedRepository}
	ctx := context.Background()

	task := insertStandaloneTask(t, ctx, repo, "paused-queue-expiry", 0)

	_, err := workflows.PauseWorkflow(ctx, internalTenantId, task.WorkflowID, PauseWorkflowOpts{
		CronRunQueueBehavior:      WorkflowPauseScheduledCronRunQueueBehaviorQUEUE,
		ScheduledRunQueueBehavior: WorkflowPauseScheduledCronRunQueueBehaviorQUEUE,
		QueueTTL:                  "1s",
	})
	require.NoError(t, err)
	require.NoError(t, workflows.MovePausedWorkflowQueueItems(ctx, internalTenantId, []uuid.UUID{task.WorkflowID}))

	// wait out the paused queue TTL
	time.Sleep(1500 * time.Millisecond)

	res, _, err := repo.ExpirePausedWorkflowQueueItems(ctx, internalTenantId)
	require.NoError(t, err)
	require.Len(t, res.ReleasedTasks, 1)
	require.Equal(t, task.ID, res.ReleasedTasks[0].ID)

	// An expired paused item is an intentional cancel, not a failure.
	require.Empty(t, cancelledOutputEvent(t, ctx, repo, task).ErrorMessage)
}
