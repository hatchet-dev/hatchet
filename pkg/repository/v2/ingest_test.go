//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// The commands against Postgres: what decide returned is what lands in the log and the views, a
// refusal writes nothing, and the row locks keep a topic's ids in commit order.

func (db *testDB) exists(tb testing.TB, query string, args ...any) bool {
	tb.Helper()

	var ok bool
	require.NoError(tb, db.pool.QueryRow(context.Background(), `SELECT EXISTS (`+query+`)`, args...).Scan(&ok))

	return ok
}

func TestStartThenFinalize(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	id := db.createTasks(t, db.plain, 1)[0]

	require.NoError(t, db.views.StartTask(ctx, db.tenantID, testNamespace, id, nil))

	var status string
	require.NoError(t, db.pool.QueryRow(ctx, `SELECT status FROM v2_active_runs WHERE id = $1`, id).Scan(&status))
	assert.Equal(t, "RUNNING", status)

	satisfied, err := db.views.FinalizeTask(ctx, db.tenantID, testNamespace, FinalizeTaskOpts{TaskID: id, Status: TaskFinalStatusCompleted, Payload: []byte(`{"ok":true}`)})
	require.NoError(t, err)
	assert.Nil(t, satisfied)

	assert.False(t, db.exists(t, `SELECT 1 FROM v2_active_runs WHERE id = $1`, id))
	assert.True(t, db.exists(t, `SELECT 1 FROM v2_finalized_runs WHERE id = $1 AND status = 'COMPLETED' AND started_at IS NOT NULL`, id))
	assert.Equal(t, []EventKind{EventKindTaskCreated, EventKindTaskStarted, EventKindTaskCompleted}, db.topicKinds(t, id))
}

func TestRefusedReportsWriteNothing(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	ids := db.createTasks(t, db.plain, 2)

	// another attempt than the task's
	err := db.views.StartTask(ctx, db.tenantID, testNamespace, ids[0], ptr[int32](1))
	require.True(t, IsTaskNotActive(err), err)

	_, err = db.views.FinalizeTask(ctx, db.tenantID, testNamespace, FinalizeTaskOpts{TaskID: ids[0], Status: TaskFinalStatusCompleted, Attempt: ptr[int32](1)})
	require.True(t, IsTaskNotActive(err), err)

	assert.Equal(t, []EventKind{EventKindTaskCreated}, db.topicKinds(t, ids[0]))

	// already final
	_, err = db.views.FinalizeTask(ctx, db.tenantID, testNamespace, FinalizeTaskOpts{TaskID: ids[1], Status: TaskFinalStatusFailed})
	require.NoError(t, err)

	err = db.views.StartTask(ctx, db.tenantID, testNamespace, ids[1], nil)
	require.True(t, IsTaskNotActive(err), err)

	_, err = db.views.FinalizeTask(ctx, db.tenantID, testNamespace, FinalizeTaskOpts{TaskID: ids[1], Status: TaskFinalStatusCompleted})
	require.True(t, IsTaskNotActive(err), err)

	assert.Equal(t, []EventKind{EventKindTaskCreated, EventKindTaskFailed}, db.topicKinds(t, ids[1]))

	// another tenant's task
	other := newTestDB(t)
	err = other.views.StartTask(ctx, other.tenantID, testNamespace, ids[0], nil)
	require.True(t, IsTaskNotActive(err), err)

	// a refused command leaves its connection usable: the pool hands it out again
	require.NoError(t, db.views.StartTask(ctx, db.tenantID, testNamespace, ids[0], nil))
}

func TestChildSatisfiesDurableParent(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	parentID := db.createTasks(t, db.durable, 1)[0]
	childID := db.spawnChildren(t, parentID, 1, 1)[0]

	assert.True(t, db.exists(t, `SELECT 1 FROM v2_wait_condition WHERE task_id = $1 AND wait_for_task_id = $2`, parentID, childID))

	process := uuid.New()

	satisfied, err := db.views.FinalizeTask(ctx, db.tenantID, testNamespace, FinalizeTaskOpts{
		TaskID:      childID,
		Status:      TaskFinalStatusCompleted,
		Payload:     []byte(`{"out":1}`),
		Waiter:      &Waiter{TaskID: parentID, NodeID: 1},
		DeliveredBy: &process,
	})
	require.NoError(t, err)
	require.NotNil(t, satisfied)
	assert.Equal(t, int64(1), satisfied.SatisfiedOrder)
	assert.Equal(t, int32(0), satisfied.InvocationCount)
	assert.Equal(t, db.tenantID, satisfied.TenantID)

	var order int64
	require.NoError(t, db.pool.QueryRow(ctx, `SELECT latest_satisfied_order FROM v2_durable_log_view WHERE task_id = $1`, parentID).Scan(&order))
	assert.Equal(t, satisfied.SatisfiedOrder, order)

	assert.False(t, db.exists(t, `SELECT 1 FROM v2_wait_condition WHERE task_id = $1`, parentID))
	assert.Equal(t, []EventKind{EventKindTaskCreated, EventKindDurableEntryCreated, EventKindDurableEntrySatisfied}, db.topicKinds(t, parentID))

	// the parent ends: its log row and the rest of its waits go with it
	_, err = db.views.FinalizeTask(ctx, db.tenantID, testNamespace, FinalizeTaskOpts{TaskID: parentID, Status: TaskFinalStatusCompleted})
	require.NoError(t, err)
	assert.False(t, db.exists(t, `SELECT 1 FROM v2_durable_log_view WHERE task_id = $1`, parentID))
}

func TestChildEndingAfterItsParentLeavesTheParentsLogAlone(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	parentID := db.createTasks(t, db.durable, 1)[0]
	childID := db.spawnChildren(t, parentID, 1, 1)[0]

	_, err := db.views.FinalizeTask(ctx, db.tenantID, testNamespace, FinalizeTaskOpts{TaskID: parentID, Status: TaskFinalStatusCancelled})
	require.NoError(t, err)

	process := uuid.New()

	satisfied, err := db.views.FinalizeTask(ctx, db.tenantID, testNamespace, FinalizeTaskOpts{
		TaskID:      childID,
		Status:      TaskFinalStatusCompleted,
		Waiter:      &Waiter{TaskID: parentID, NodeID: 1},
		DeliveredBy: &process,
	})
	require.NoError(t, err)
	assert.Nil(t, satisfied)

	// the parent's final event stays the last of its topic
	assert.Equal(t, []EventKind{EventKindTaskCreated, EventKindDurableEntryCreated, EventKindTaskCancelled}, db.topicKinds(t, parentID))
	assert.Equal(t, []EventKind{EventKindTaskCreated, EventKindTaskCompleted}, db.topicKinds(t, childID))
}

func TestSpawnRefusals(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	parentID := db.createTasks(t, db.durable, 1)[0]
	db.spawnChildren(t, parentID, 1, 2)

	spawn := func(invocation int32, node int64) error {
		id := newTaskID(t)

		return db.views.SpawnDurable(ctx, db.tenantID, testNamespace, DurableSpawn{TaskID: parentID, InvocationCount: invocation},
			[]CreateTaskOpts{{ID: id, Config: db.plain, RootTaskID: id, ParentTaskID: &parentID, NodeID: node}})
	}

	before := db.topicKinds(t, parentID)

	err := spawn(1, 3)
	require.True(t, IsStaleInvocation(err), err)

	// node 2 was spawned already
	err = spawn(0, 2)
	require.True(t, IsStaleInvocation(err), err)

	assert.Equal(t, before, db.topicKinds(t, parentID))

	require.NoError(t, spawn(0, 3))

	_, err = db.views.FinalizeTask(ctx, db.tenantID, testNamespace, FinalizeTaskOpts{TaskID: parentID, Status: TaskFinalStatusCompleted})
	require.NoError(t, err)

	err = spawn(0, 4)
	require.True(t, IsTaskNotActive(err), err)
}

// Children of one parent ending at once each append DURABLE_ENTRY_SATISFIED to the parent's topic.
// The parent's log row is locked before any of them takes an id, so the ids are in commit order,
// which is the satisfied order each one decided on.
func TestConcurrentChildrenSatisfyInCommitOrder(t *testing.T) {
	const n = 32

	db := newTestDB(t)
	ctx := context.Background()
	parentID := db.createTasks(t, db.durable, 1)[0]
	children := db.spawnChildren(t, parentID, 1, n)
	process := uuid.New()

	orders := make(map[uuid.UUID]int64, n)

	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)

	for i, childID := range children {
		wg.Add(1)

		go func() {
			defer wg.Done()

			satisfied, err := db.views.FinalizeTask(ctx, db.tenantID, testNamespace, FinalizeTaskOpts{
				TaskID:      childID,
				Status:      TaskFinalStatusCompleted,
				Waiter:      &Waiter{TaskID: parentID, NodeID: int64(i) + 1},
				DeliveredBy: &process,
			})

			if !assert.NoError(t, err) || !assert.NotNil(t, satisfied) {
				return
			}

			mu.Lock()
			orders[childID] = satisfied.SatisfiedOrder
			mu.Unlock()
		}()
	}

	wg.Wait()
	require.Len(t, orders, n)

	rows, err := db.pool.Query(ctx, fmt.Sprintf(`SELECT payload FROM %s WHERE topic_id = $1 AND kind = $2 ORDER BY id`, sqlcv2.EventTableName(db.place.ChunkID)), parentID, int16(EventKindDurableEntrySatisfied))
	require.NoError(t, err)

	payloads, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
	require.NoError(t, err)
	require.Len(t, payloads, n)

	for i, payload := range payloads {
		header, err := HeaderOf(payload)
		require.NoError(t, err)

		var entry durableEntryHeader
		require.NoError(t, json.Unmarshal(header, &entry))

		assert.Equal(t, int64(i)+1, orders[entry.TaskID], "event %d of the parent's topic", i)
	}
}
