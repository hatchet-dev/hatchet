//go:build !e2e && !load && !rampup && !integration

package repository

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func ingestSpawnIdTestChildren(
	ctx context.Context,
	repo *durableEventsRepository,
	tenantID uuid.UUID,
	task *sqlcv1.FlattenExternalIdsRow,
	invocationCount int32,
	spawnId *uuid.UUID,
	childIndexes ...int64,
) (*IngestDurableTaskEventResult, error) {
	parentExternalId := task.ExternalID
	parentTaskId := task.ID
	parentTaskInsertedAt := task.InsertedAt.Time

	triggerOpts := make([]*WorkflowNameTriggerOpts, len(childIndexes))
	for i := range childIndexes {
		triggerOpts[i] = &WorkflowNameTriggerOpts{
			TriggerTaskData: &TriggerTaskData{
				WorkflowName:         "child-wf",
				Data:                 []byte(`{}`),
				ParentExternalId:     &parentExternalId,
				ParentTaskId:         &parentTaskId,
				ParentTaskInsertedAt: &parentTaskInsertedAt,
				ChildIndex:           &childIndexes[i],
			},
		}
	}

	return repo.IngestDurableTaskEvent(ctx, IngestDurableTaskEventOpts{
		BaseIngestEventOpts: &BaseIngestEventOpts{
			Task:            task,
			Kind:            enums.V1DurableEventLogKindRUN,
			InvocationCount: invocationCount,
			TenantId:        tenantID,
		},
		TriggerRuns: &IngestTriggerRunsOpts{
			TriggerOpts: triggerOpts,
			SpawnId:     spawnId,
		},
	})
}

func spawnIdsByNodeId(t *testing.T, ctx context.Context, repos userEventScopeTestRepositories, task *sqlcv1.FlattenExternalIdsRow) map[int64]*uuid.UUID {
	t.Helper()

	rows, err := repos.shared.pool.ForShared().Query(ctx,
		`SELECT node_id, spawn_id FROM v1_durable_event_log_entry
		 WHERE durable_task_id = $1 AND durable_task_inserted_at = $2`,
		task.ID, task.InsertedAt,
	)
	require.NoError(t, err)
	defer rows.Close()

	spawnIds := make(map[int64]*uuid.UUID)
	for rows.Next() {
		var nodeId int64
		var spawnId *uuid.UUID
		require.NoError(t, rows.Scan(&nodeId, &spawnId))
		spawnIds[nodeId] = spawnId
	}
	require.NoError(t, rows.Err())

	return spawnIds
}

func TestRunEntriesStoreTheSpawnIdOfEveryChunk(t *testing.T) {
	pool, cleanup := setupPostgresWithMigration(t)
	defer cleanup()

	ctx := context.Background()
	tenantID := uuid.New()
	repos := newUserEventScopeTestRepositories(t, pool)
	task := createUserEventScopeTestTask(t, ctx, repos, tenantID, 301)

	spawnId := uuid.New()

	_, err := ingestSpawnIdTestChildren(ctx, repos.durable, tenantID, task, 1, &spawnId, 0, 1)
	require.NoError(t, err)

	_, err = ingestSpawnIdTestChildren(ctx, repos.durable, tenantID, task, 1, &spawnId, 2)
	require.NoError(t, err)

	_, err = ingestSpawnIdTestChildren(ctx, repos.durable, tenantID, task, 1, nil, 3)
	require.NoError(t, err)

	spawnIds := spawnIdsByNodeId(t, ctx, repos, task)
	require.Len(t, spawnIds, 4)
	for _, nodeId := range []int64{1, 2, 3} {
		require.NotNil(t, spawnIds[nodeId], "node %d", nodeId)
		require.Equal(t, spawnId, *spawnIds[nodeId], "node %d", nodeId)
	}
	require.Nil(t, spawnIds[4])

	reinvokeDurableTask(t, ctx, repos, tenantID, task)

	replaySpawnId := uuid.New()
	result, err := ingestSpawnIdTestChildren(ctx, repos.durable, tenantID, task, 2, &replaySpawnId, 0, 1)
	require.NoError(t, err)
	require.Len(t, result.TriggerRunsResult.Entries, 2)
	for _, entry := range result.TriggerRunsResult.Entries {
		require.True(t, entry.AlreadyExisted)
	}

	spawnIds = spawnIdsByNodeId(t, ctx, repos, task)
	require.Len(t, spawnIds, 4)
	require.Equal(t, spawnId, *spawnIds[1])
	require.Equal(t, spawnId, *spawnIds[2])
}
