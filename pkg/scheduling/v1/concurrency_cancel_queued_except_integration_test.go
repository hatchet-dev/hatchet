//go:build integration

package v1_test

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/config/database"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	repo "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

// countConcurrencySlots returns the number of filled (running) and unfilled (still-queued)
// v1_concurrency_slot rows for a strategy. The CANCEL_QUEUED_EXCEPT_* queries leave "spared" queued
// slots untouched (no result row), so counting the table directly is the only way to see how many
// survivors a pass actually kept.
func countConcurrencySlots(t *testing.T, ctx context.Context, conf *database.Layer, strategyID int64) (running, queued int) {
	t.Helper()

	err := conf.Pool.QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE is_filled),
			count(*) FILTER (WHERE NOT is_filled)
		FROM v1_concurrency_slot
		WHERE strategy_id = $1
	`, strategyID).Scan(&running, &queued)
	require.NoError(t, err)

	return running, queued
}

// TestConcurrency_CancelQueuedExcept_StandaloneKeepsOnlyMaxRuns pins the core invariant of the
// CANCEL_QUEUED_EXCEPT_NEWEST / CANCEL_QUEUED_EXCEPT_OLDEST strategies on the no-parent
// (task-level) path, which runs RunCancelQueuedExceptNewest / RunCancelQueuedExceptOldest:
//
// after one scheduling pass over a backlog on a single key, the surviving footprint is exactly
// 2*maxRuns slots - maxRuns promoted to running, plus maxRuns still queued (kept for later
// promotion) - and everything else is cancelled.
func TestConcurrency_CancelQueuedExcept_StandaloneKeepsOnlyMaxRuns(t *testing.T) {
	const (
		maxRuns  = 2
		numTasks = 8 // 2 running + 2 queued survivors + 4 cancelled
	)

	cases := []struct {
		name     string
		strategy string
	}{
		{"except_newest", "CANCEL_QUEUED_EXCEPT_NEWEST"},
		{"except_oldest", "CANCEL_QUEUED_EXCEPT_OLDEST"},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			runWithDatabase(t, func(conf *database.Layer) error {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				requireSchedulerSchema(t, ctx, conf)

				s := setupStepConcurrencyTest(t, ctx, conf, "cqe-standalone-"+tc.name, tc.strategy, maxRuns, numTasks)

				res, err := s.concurrencyRepo.RunConcurrencyStrategy(ctx, s.tenantId, s.strategy)
				require.NoError(t, err)

				require.Len(t, res.Queued, maxRuns,
					"%s must promote exactly maxRuns tasks to running", tc.strategy)
				require.Len(t, res.Cancelled, numTasks-2*maxRuns,
					"%s must cancel everything outside the maxRuns running + maxRuns queued bands", tc.strategy)

				running, queued := countConcurrencySlots(t, ctx, conf, s.strategy.ID)
				require.Equal(t, maxRuns, running, "%s: exactly maxRuns slots filled", tc.strategy)
				require.Equal(t, maxRuns, queued,
					"%s: exactly maxRuns slots kept queued (expected maxRuns, not 2*maxRuns and not 0)", tc.strategy)

				return nil
			})
		})
	}
}

// TestConcurrency_CancelQueuedChainSeesOnlyRunsThatReachedIt pins the chain rule behind
// a serial limit followed by CANCEL_QUEUED_EXCEPT_*: a strategy only ranks slots that
// have reached it. Runs still queued at an earlier limit are not cancelled, so with
// maxRuns 1 on both entries, runs A, B, and C for the same key all execute. A
// cancel-queued strategy with no earlier entry keeps only one queued survivor.
func TestConcurrency_CancelQueuedChainSeesOnlyRunsThatReachedIt(t *testing.T) {
	const numTasks = 3

	cases := []struct {
		name     string
		strategy string
	}{
		{"except_newest", "CANCEL_QUEUED_EXCEPT_NEWEST"},
		{"except_oldest", "CANCEL_QUEUED_EXCEPT_OLDEST"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runWithDatabase(t, func(conf *database.Layer) error {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				requireSchedulerSchema(t, ctx, conf)

				gate, cancelStrat := setupCancelQueuedChain(t, ctx, conf, "cqe-chain-"+tc.name, tc.strategy)
				insertChainedConcurrencyTasks(t, ctx, conf, gate, cancelStrat, numTasks)

				admitted := make(map[int64]struct{}, numTasks)
				for step := 0; step < numTasks; step++ {
					upstream, err := gate.concurrencyRepo.RunConcurrencyStrategy(ctx, gate.tenantId, gate.strategy)
					require.NoError(t, err)
					require.Empty(t, upstream.Cancelled, "the earlier limit must not cancel queued runs")
					require.Len(t, upstream.NextConcurrencyStrategies, 1, "maxRuns 1 admits one run to the next limit")
					require.Empty(t, upstream.Queued)

					if step == 0 {
						upstreamQueued, downstreamSlots := countChainSlots(t, ctx, conf, gate.strategy.ID, cancelStrat.ID)
						require.Equal(t, numTasks-1, upstreamQueued, "runs still waiting on the earlier limit")
						require.Equal(t, 1, downstreamSlots, "only the admitted run has reached the cancel-queued limit")
					}

					downstream, err := gate.concurrencyRepo.RunConcurrencyStrategy(ctx, gate.tenantId, cancelStrat)
					require.NoError(t, err)
					require.Empty(t, downstream.Cancelled, "cancel-queued cannot see runs still queued at the earlier limit")
					require.Len(t, downstream.Queued, 1)
					require.Empty(t, downstream.NextConcurrencyStrategies)

					taskID := filledConcurrencyTaskID(t, ctx, conf, cancelStrat.ID)
					_, seen := admitted[taskID]
					require.False(t, seen, "each admitted run is a different task")
					admitted[taskID] = struct{}{}

					releaseConcurrencySlots(t, ctx, conf, taskID)
				}

				require.Len(t, admitted, numTasks, "every queued run eventually executes")

				return nil
			})
		})
	}
}

func setupCancelQueuedChain(
	t *testing.T,
	ctx context.Context,
	conf *database.Layer,
	name string,
	cancelStrategy string,
) (*concurrencyTestSetup, *sqlcv1.V1StepConcurrency) {
	t.Helper()

	r := conf.V1
	queries := sqlcv1.New()

	tenantId := uuid.New()
	_, err := r.Tenant().CreateTenant(ctx, &repo.CreateTenantOpts{
		ID:   &tenantId,
		Name: name,
		Slug: fmt.Sprintf("%s-%s", name, tenantId.String()),
	})
	require.NoError(t, err)

	desc := "cancel-queued chain"
	groupRR := "GROUP_ROUND_ROBIN"
	var maxRuns int32 = 1

	wfVersion, err := r.Workflows().PutWorkflowVersion(ctx, tenantId, &repo.CreateWorkflowVersionOpts{
		Name:        name,
		Description: &desc,
		Tasks: []repo.CreateStepOpts{
			{
				ReadableId: "my-task",
				Action:     "test:run",
				Concurrency: []repo.CreateConcurrencyOpts{
					{
						MaxRuns:       &maxRuns,
						LimitStrategy: &groupRR,
						Expression:    "input.resource",
					},
					{
						MaxRuns:       &maxRuns,
						LimitStrategy: &cancelStrategy,
						Expression:    "input.resource",
					},
				},
			},
		},
	})
	require.NoError(t, err)

	strategies, err := queries.ListActiveConcurrencyStrategies(ctx, conf.Pool, tenantId)
	require.NoError(t, err)
	require.Len(t, strategies, 2)

	sort.Slice(strategies, func(i, j int) bool {
		return strategies[i].ID < strategies[j].ID
	})

	gate := strategies[0]
	cancelStrat := strategies[1]
	require.Equal(t, enums.V1ConcurrencyStrategyGROUPROUNDROBIN, gate.Strategy)
	require.Equal(t, cancelStrategy, string(cancelStrat.Strategy))
	require.False(t, gate.ParentStrategyID.Valid, "step-level chain entries have no workflow parent")
	require.False(t, cancelStrat.ParentStrategyID.Valid)

	return &concurrencyTestSetup{
		tenantId:          tenantId,
		strategy:          gate,
		concurrencyRepo:   r.Scheduler().Concurrency(),
		workflowId:        wfVersion.WorkflowVersion.WorkflowId,
		workflowVersionId: wfVersion.WorkflowVersion.ID,
	}, cancelStrat
}

func insertChainedConcurrencyTasks(
	t *testing.T,
	ctx context.Context,
	conf *database.Layer,
	gate *concurrencyTestSetup,
	cancelStrat *sqlcv1.V1StepConcurrency,
	numTasks int,
) {
	t.Helper()

	queries := sqlcv1.New()
	taskParams := newCreateTasksParams(numTasks)
	for i := 0; i < numTasks; i++ {
		taskParams.Tenantids[i] = gate.tenantId
		taskParams.Queues[i] = "default"
		taskParams.Actionids[i] = "test:run"
		taskParams.Stepids[i] = gate.strategy.StepID
		taskParams.Stepreadableids[i] = "my-task"
		taskParams.Workflowids[i] = gate.workflowId
		taskParams.Scheduletimeouts[i] = "5m"
		taskParams.Priorities[i] = 1
		taskParams.Stickies[i] = string(sqlcv1.V1StickyStrategyNONE)
		taskParams.Externalids[i] = uuid.New()
		taskParams.Displaynames[i] = fmt.Sprintf("task-%d", i)
		taskParams.Additionalmetadatas[i] = []byte(`{}`)
		taskParams.InitialStates[i] = string(sqlcv1.V1TaskInitialStateQUEUED)
		taskParams.Concurrencyparentstrategyids[i] = []pgtype.Int8{gate.strategy.ParentStrategyID, cancelStrat.ParentStrategyID}
		taskParams.ConcurrencyStrategyIds[i] = []int64{gate.strategy.ID, cancelStrat.ID}
		taskParams.ConcurrencyKeys[i] = []string{"resource", "resource"}
		taskParams.WorkflowVersionIds[i] = gate.workflowVersionId
		taskParams.WorkflowRunIds[i] = uuid.New()
		taskParams.IsDagOrchestrators[i] = false
	}

	tasks, err := queries.CreateTasks(ctx, conf.Pool, taskParams)
	require.NoError(t, err)
	require.Len(t, tasks, numTasks)
}

func countChainSlots(t *testing.T, ctx context.Context, conf *database.Layer, upstreamID, downstreamID int64) (upstreamQueued, downstream int) {
	t.Helper()

	err := conf.Pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM v1_concurrency_slot WHERE strategy_id = $1 AND NOT is_filled),
			(SELECT count(*) FROM v1_concurrency_slot WHERE strategy_id = $2)
	`, upstreamID, downstreamID).Scan(&upstreamQueued, &downstream)
	require.NoError(t, err)

	return upstreamQueued, downstream
}

func filledConcurrencyTaskID(t *testing.T, ctx context.Context, conf *database.Layer, strategyID int64) int64 {
	t.Helper()

	var taskID int64
	err := conf.Pool.QueryRow(ctx, `
		SELECT task_id
		FROM v1_concurrency_slot
		WHERE strategy_id = $1 AND is_filled
	`, strategyID).Scan(&taskID)
	require.NoError(t, err)

	return taskID
}

func releaseConcurrencySlots(t *testing.T, ctx context.Context, conf *database.Layer, taskID int64) {
	t.Helper()

	_, err := conf.Pool.Exec(ctx, `DELETE FROM v1_concurrency_slot WHERE task_id = $1`, taskID)
	require.NoError(t, err)
}
