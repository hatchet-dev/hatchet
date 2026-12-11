//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Latency of one command, sequential, against the test container. This file and harness_test.go
// use only API that the single-batch implementation has too, so the same benchmarks run on either
// side of the change. The rows each command touches are created before the timer starts.

func BenchmarkStartTask(b *testing.B) {
	db := newTestDB(b)
	ctx := context.Background()
	ids := db.createTasks(b, db.plain, b.N)

	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		require.NoError(b, db.views.StartTask(ctx, db.tenantID, testNamespace, ids[i], nil))
	}
}

func BenchmarkFinalizeTask(b *testing.B) {
	db := newTestDB(b)
	ctx := context.Background()
	ids := db.createTasks(b, db.plain, b.N)

	for _, id := range ids {
		require.NoError(b, db.views.StartTask(ctx, db.tenantID, testNamespace, id, nil))
	}

	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		_, err := db.views.FinalizeTask(ctx, db.tenantID, testNamespace, FinalizeTaskOpts{TaskID: ids[i], Status: TaskFinalStatusCompleted, Payload: []byte(`{"ok":true}`)})
		require.NoError(b, err)
	}
}

// BenchmarkFinalizeChild finalizes children of a live durable parent: each also satisfies the
// parent's entry and returns it for delivery.
func BenchmarkFinalizeChild(b *testing.B) {
	db := newTestDB(b)
	ctx := context.Background()
	parentID := db.createTasks(b, db.durable, 1)[0]
	children := db.spawnChildren(b, parentID, 1, b.N)
	process := uuid.New()

	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		_, err := db.views.FinalizeTask(ctx, db.tenantID, testNamespace, FinalizeTaskOpts{
			TaskID:      children[i],
			Status:      TaskFinalStatusCompleted,
			Payload:     []byte(`{"ok":true}`),
			Waiter:      &Waiter{TaskID: parentID, NodeID: int64(i) + 1},
			DeliveredBy: &process,
		})
		require.NoError(b, err)
	}
}
