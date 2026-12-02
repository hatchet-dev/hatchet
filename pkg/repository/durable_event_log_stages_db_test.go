//go:build !e2e && !load && !rampup && !integration

package repository

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

// stageSeed is one event log entry. Times are milliseconds after the durable task was created;
// a nil satisfiedMs leaves the entry unsatisfied.
type stageSeed struct {
	branch      int64
	node        int64
	kind        string
	workflow    string
	insertedMs  int64
	satisfiedMs *int64
	failed      bool
}

func ms(v int64) *int64 { return &v }

// Entries are written directly rather than through ingest so each test controls the exact insert
// and satisfy times that decide where stages split.
func seedStageEntries(t *testing.T, ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, task *sqlcv1.FlattenExternalIdsRow, seeds []stageSeed) {
	t.Helper()

	base := task.InsertedAt.Time

	for _, s := range seeds {
		var waitData any
		if s.workflow != "" {
			waitData = fmt.Sprintf(`{"conditions":[{"kind":"CHILD_WORKFLOW","workflowName":%q}]}`, s.workflow)
		}

		var satisfiedAt any
		if s.satisfiedMs != nil {
			satisfiedAt = base.Add(time.Duration(*s.satisfiedMs) * time.Millisecond)
		}

		_, err := pool.Exec(ctx, `
			INSERT INTO v1_durable_event_log_entry (
				tenant_id, external_id, inserted_at, durable_task_id, durable_task_inserted_at,
				kind, node_id, branch_id, idempotency_key, is_satisfied, satisfied_at,
				child_task_is_failure, wait_data
			) VALUES ($1, $2, $3, $4, $5, $6::v1_durable_event_log_kind, $7, $8, '\x00', $9, $10, $11, $12::JSONB)`,
			tenantID, uuid.New(), base.Add(time.Duration(s.insertedMs)*time.Millisecond), task.ID, task.InsertedAt,
			s.kind, s.node, s.branch, s.satisfiedMs != nil, satisfiedAt, s.failed, waitData,
		)
		require.NoError(t, err)
	}
}

func seedStageReplay(t *testing.T, ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, task *sqlcv1.FlattenExternalIdsRow, parent, next, firstNode int64) {
	t.Helper()

	_, err := pool.Exec(ctx, `
		INSERT INTO v1_durable_event_log_branch_point (
			tenant_id, durable_task_id, durable_task_inserted_at, first_node_id_in_new_branch, parent_branch_id, next_branch_id
		) VALUES ($1, $2, $3, $4, $5, $6)`,
		tenantID, task.ID, task.InsertedAt, firstNode, parent, next,
	)
	require.NoError(t, err)

	_, err = pool.Exec(ctx, `
		UPDATE v1_durable_event_log_file SET latest_branch_id = $3
		WHERE durable_task_id = $1 AND durable_task_inserted_at = $2`,
		task.ID, task.InsertedAt, next,
	)
	require.NoError(t, err)
}

// describeStages flattens the result into one line per node so a test failure shows the whole
// shape at once.
func describeStages(res *DurableEventLogStages) []string {
	out := make([]string, 0, len(res.Nodes))

	for _, n := range res.Nodes {
		label := string(n.Kind)
		if n.WorkflowName != "" {
			label = n.WorkflowName
		}

		line := fmt.Sprintf("%d %s #%d-%d x%d done %d", n.StageIdx, label, n.FirstNodeID, n.LastNodeID, n.EntryCount, n.SatisfiedCount)
		if n.FailedCount > 0 {
			line += fmt.Sprintf(" failed %d", n.FailedCount)
		}

		out = append(out, line)
	}

	return out
}

func listStages(t *testing.T, ctx context.Context, repos userEventScopeTestRepositories, tenantID uuid.UUID, task *sqlcv1.FlattenExternalIdsRow, branch *int64, offset, limit int64) *DurableEventLogStages {
	t.Helper()

	res, err := repos.durable.ListDurableEventLogStages(ctx, ListDurableEventLogStagesOpts{
		TenantId:       tenantID,
		TaskId:         task.ID,
		TaskInsertedAt: task.InsertedAt,
		BranchId:       branch,
		StageOffset:    offset,
		StageLimit:     limit,
	})
	require.NoError(t, err)

	return res
}

func TestDurableEventLogStages(t *testing.T) {
	pool, cleanup := setupPostgresWithMigration(t)
	defer cleanup()

	ctx := context.Background()
	repos := newUserEventScopeTestRepositories(t, pool)

	newTask := func(t *testing.T, id int64, seeds []stageSeed) (uuid.UUID, *sqlcv1.FlattenExternalIdsRow) {
		tenantID := uuid.New()
		task := createUserEventScopeTestTask(t, ctx, repos, tenantID, id)
		seedStageEntries(t, ctx, pool, tenantID, task, seeds)
		return tenantID, task
	}

	t.Run("spawns started together share a stage", func(t *testing.T) {
		tenantID, task := newTask(t, 301, []stageSeed{
			{branch: 1, node: 1, kind: "MEMO", insertedMs: 0, satisfiedMs: ms(1)},
			{branch: 1, node: 2, kind: "RUN", workflow: "search", insertedMs: 10, satisfiedMs: ms(90)},
			{branch: 1, node: 3, kind: "RUN", workflow: "search", insertedMs: 10, satisfiedMs: ms(120)},
			{branch: 1, node: 4, kind: "RUN", workflow: "fetch", insertedMs: 12, satisfiedMs: ms(60)},
			{branch: 1, node: 5, kind: "RUN", workflow: "fetch", insertedMs: 12, satisfiedMs: ms(80), failed: true},
			{branch: 1, node: 6, kind: "RUN", workflow: "draft", insertedMs: 200, satisfiedMs: ms(300)},
		})

		res := listStages(t, ctx, repos, tenantID, task, nil, 0, 100)
		require.EqualValues(t, 3, res.TotalStages)
		require.Equal(t, []string{
			"0 MEMO #1-1 x1 done 1",
			"1 search #2-3 x2 done 2",
			"1 fetch #4-5 x2 done 2 failed 1",
			"2 draft #6-6 x1 done 1",
		}, describeStages(res))
	})

	t.Run("a memo stamped after the next checkpoint still closes its stage", func(t *testing.T) {
		tenantID, task := newTask(t, 302, []stageSeed{
			{branch: 1, node: 1, kind: "MEMO", insertedMs: 0, satisfiedMs: ms(20)},
			{branch: 1, node: 2, kind: "RUN", workflow: "draft", insertedMs: 10, satisfiedMs: ms(40)},
		})

		res := listStages(t, ctx, repos, tenantID, task, nil, 0, 100)
		require.Equal(t, []string{
			"0 MEMO #1-1 x1 done 1",
			"1 draft #2-2 x1 done 1",
		}, describeStages(res))
	})

	t.Run("a spawn sent in chunks is one batch", func(t *testing.T) {
		seeds := []stageSeed{{branch: 1, node: 1, kind: "MEMO", insertedMs: 0, satisfiedMs: ms(1)}}
		for i := int64(0); i < 250; i++ {
			// The Python SDK sends a run_many in chunks of 100, each with its own insert time.
			seeds = append(seeds, stageSeed{branch: 1, node: 2 + i, kind: "RUN", workflow: "leaf", insertedMs: 10 + (i/100)*5, satisfiedMs: ms(1000 + i)})
		}
		seeds = append(seeds, stageSeed{branch: 1, node: 252, kind: "WAIT_FOR", insertedMs: 2000, satisfiedMs: ms(3000)})

		tenantID, task := newTask(t, 303, seeds)

		res := listStages(t, ctx, repos, tenantID, task, nil, 0, 100)
		require.Equal(t, []string{
			"0 MEMO #1-1 x1 done 1",
			"1 leaf #2-251 x250 done 250",
			"2 WAIT_FOR #252-252 x1 done 1",
		}, describeStages(res))
	})

	t.Run("a batch with no finished child is one stage", func(t *testing.T) {
		seeds := []stageSeed{{branch: 1, node: 1, kind: "MEMO", insertedMs: 0, satisfiedMs: ms(1)}}
		for i := int64(0); i < 5; i++ {
			seeds = append(seeds, stageSeed{branch: 1, node: 2 + i, kind: "RUN", workflow: "fetch", insertedMs: 10})
		}

		tenantID, task := newTask(t, 304, seeds)

		res := listStages(t, ctx, repos, tenantID, task, nil, 0, 100)
		require.EqualValues(t, 2, res.TotalStages)
		require.Equal(t, []string{
			"0 MEMO #1-1 x1 done 1",
			"1 fetch #2-6 x5 done 0",
		}, describeStages(res))
	})

	t.Run("a replay shows the new branch and keeps the old one", func(t *testing.T) {
		tenantID, task := newTask(t, 305, []stageSeed{
			{branch: 1, node: 1, kind: "RUN", workflow: "a", insertedMs: 0, satisfiedMs: ms(10)},
			{branch: 1, node: 2, kind: "RUN", workflow: "b", insertedMs: 20, satisfiedMs: ms(30)},
			{branch: 1, node: 3, kind: "RUN", workflow: "publish", insertedMs: 40, satisfiedMs: ms(50), failed: true},
			{branch: 2, node: 3, kind: "RUN", workflow: "publish", insertedMs: 100, satisfiedMs: ms(110)},
			{branch: 2, node: 4, kind: "WAIT_FOR", insertedMs: 120, satisfiedMs: ms(130)},
		})
		seedStageReplay(t, ctx, pool, tenantID, task, 1, 2, 3)

		latest := listStages(t, ctx, repos, tenantID, task, nil, 0, 100)
		require.EqualValues(t, 2, latest.BranchId)
		require.EqualValues(t, 2, latest.LatestBranchId)
		require.Len(t, latest.BranchPoints, 1)
		require.Equal(t, []string{
			"0 a #1-1 x1 done 1",
			"1 b #2-2 x1 done 1",
			"2 publish #3-3 x1 done 1",
			"3 WAIT_FOR #4-4 x1 done 1",
		}, describeStages(latest))

		branchOne := int64(1)
		first := listStages(t, ctx, repos, tenantID, task, &branchOne, 0, 100)
		require.EqualValues(t, 1, first.BranchId)
		require.Equal(t, []string{
			"0 a #1-1 x1 done 1",
			"1 b #2-2 x1 done 1",
			"2 publish #3-3 x1 done 1 failed 1",
		}, describeStages(first))

		unknown := int64(3)
		_, err := repos.durable.ListDurableEventLogStages(ctx, ListDurableEventLogStagesOpts{
			TenantId:       tenantID,
			TaskId:         task.ID,
			TaskInsertedAt: task.InsertedAt,
			BranchId:       &unknown,
			StageLimit:     100,
		})
		require.ErrorIs(t, err, ErrUnknownDurableBranch)
	})

	t.Run("pages keep the total, including past the end", func(t *testing.T) {
		seeds := make([]stageSeed, 0, 5)
		for i := int64(0); i < 5; i++ {
			seeds = append(seeds, stageSeed{branch: 1, node: 1 + i, kind: "RUN", workflow: fmt.Sprintf("step-%d", i), insertedMs: i * 100, satisfiedMs: ms(i*100 + 50)})
		}

		tenantID, task := newTask(t, 306, seeds)

		page := listStages(t, ctx, repos, tenantID, task, nil, 1, 2)
		require.EqualValues(t, 5, page.TotalStages)
		require.Equal(t, []string{
			"1 step-1 #2-2 x1 done 1",
			"2 step-2 #3-3 x1 done 1",
		}, describeStages(page))

		past := listStages(t, ctx, repos, tenantID, task, nil, 10, 2)
		require.EqualValues(t, 5, past.TotalStages)
		require.Empty(t, past.Nodes)
	})

	t.Run("a log with no entries has no stages", func(t *testing.T) {
		tenantID, task := newTask(t, 307, nil)

		res := listStages(t, ctx, repos, tenantID, task, nil, 0, 100)
		require.Zero(t, res.TotalStages)
		require.Empty(t, res.Nodes)
		require.Empty(t, res.BranchPoints)
	})
}
