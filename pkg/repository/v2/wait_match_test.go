//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	"github.com/hatchet-dev/hatchet/pkg/repository/v2/v2test"
)

func TestMatchedOrGroupIsInTheSnapshot(t *testing.T) {
	ctx := context.Background()
	e := newWriteEnv(t)

	cfg, err := e.repo.Configs().PutTaskConfig(ctx, e.tenantID, DefaultNamespace, PutTaskConfigOpts{
		DefaultPriority: 1,
		Name:            "durable",
		Checksum:        uuid.NewString(),
		Sticky:          sqlcv2.V2StickyStrategyNONE,
		TaskConfigOpts:  TaskConfigOpts{ActionID: "action:durable", IsDurable: true, ScheduleTimeout: 5 * time.Minute, ExecutionTimeout: time.Minute},
	})
	require.NoError(t, err)

	id, err := uuid.NewV7()
	require.NoError(t, err)
	_, err = e.vc.CreateTasks(ctx, e.tenantID, DefaultNamespace, nil, []CreateTaskOpts{{ID: id, Config: cfg, Input: []byte(`{}`), RootTaskID: id}})
	require.NoError(t, err)
	require.NoError(t, v2test.Assign(ctx, e.pool, e.tenantID, id, uuid.New()))
	require.NoError(t, e.vc.startTask(ctx, e.tenantID, DefaultNamespace, id, nil, nil))

	g1, g2 := uuid.New(), uuid.New()
	require.NoError(t, e.vc.RegisterWait(ctx, e.tenantID, DefaultNamespace, DurableSpawn{TaskID: id}, 1, []WaitCondition{
		{Kind: sqlcv2.V2WaitKindUSEREVENT, Action: "CREATE", ReadableDataKey: "a", EventKey: "a", OrGroupID: g1},
		{Kind: sqlcv2.V2WaitKindUSEREVENT, Action: "CREATE", ReadableDataKey: "b", EventKey: "b", OrGroupID: g2},
	}, time.Now()))

	processID := uuid.New()
	grants, err := e.sched.ClaimPartitions(ctx, processID, time.Hour)
	require.NoError(t, err)

	var grant Grant

	for _, g := range grants {
		if g.PartitionID == e.place.PartitionID {
			grant = g
		}
	}

	pc := PassContext{Placement: e.place, Namespace: Namespace{TenantID: e.tenantID, Namespace: DefaultNamespace}, ProcessID: processID, Grant: grant, Now: time.Now()}
	match := func(eventID int64) WaitMatched {
		return WaitMatched{TaskID: id, NodeID: 1, OrGroupID: g1, Action: "CREATE", ReadableDataKey: "a", EventKey: "a",
			Event: WaitEvent{Action: "CREATE", ReadableDataKey: "a", ChunkID: e.place.ChunkID, TopicID: uuid.New(), EventID: eventID}}
	}

	matchedOf := func() map[uuid.UUID]int64 {
		snap, err := e.sched.LoadSnapshot(ctx, e.place.PartitionID, []Namespace{{ID: e.place.TenantNamespaceID, TenantID: e.tenantID, Namespace: DefaultNamespace, PartitionID: e.place.PartitionID}}, time.Now())
		require.NoError(t, err)

		out := map[uuid.UUID]int64{}

		for _, w := range snap.Namespaces[e.place.TenantNamespaceID].Waits {
			if w.TaskID == id {
				out[w.OrGroupID] = w.MatchedEventID.Int64
			}
		}

		return out
	}

	written, err := e.sched.WriteDecisions(ctx, pc, Decisions{Matches: []WaitMatched{match(1001)}})
	require.NoError(t, err)
	require.Len(t, written.Events, 1)
	require.Equal(t, EventKindWaitConditionMatched, written.Events[0].Kind)
	require.Equal(t, map[uuid.UUID]int64{g1: 1001, g2: 0}, matchedOf())

	// a group keeps its first match
	_, err = e.sched.WriteDecisions(ctx, pc, Decisions{Matches: []WaitMatched{match(1002)}})
	require.NoError(t, err)
	require.Equal(t, map[uuid.UUID]int64{g1: 1001, g2: 0}, matchedOf())

	// once the wait is satisfied, a match has no rows to record and is refused
	written, err = e.sched.WriteDecisions(ctx, pc, Decisions{Waits: []WaitSatisfied{{TaskID: id, NodeID: 1, Result: []byte(`{}`)}}})
	require.NoError(t, err)
	require.Len(t, written.Events, 1)

	written, err = e.sched.WriteDecisions(ctx, pc, Decisions{Matches: []WaitMatched{match(1003)}})
	require.NoError(t, err)
	require.Empty(t, written.Events)
	require.Empty(t, matchedOf())
}
