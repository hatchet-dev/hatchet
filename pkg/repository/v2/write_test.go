//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	"github.com/hatchet-dev/hatchet/pkg/repository/v2/v2test"
)

// writeEnv is a tenant placed on a partition, with one task definition.
type writeEnv struct {
	vc       *viewController
	pool     *pgxpool.Pool
	tenantID uuid.UUID
	place    Placement
	cfg      *TaskConfig
	repo     Repository
}

func newWriteEnv(t testing.TB) *writeEnv {
	t.Helper()

	pool := startPostgres(t)

	return newWriteEnvOn(t, pool, newTestRepository(t, pool))
}

// newWriteEnvOn is a fresh tenant on the database of another env.
func newWriteEnvOn(t testing.TB, pool *pgxpool.Pool, repo Repository) *writeEnv {
	t.Helper()

	ctx := context.Background()
	tenantID := uuid.New()

	placeTenant(t, pool, tenantID)
	require.NoError(t, repo.Partitions().Refresh(ctx))

	place, err := repo.Partitions().Resolve(ctx, tenantID, DefaultNamespace)
	require.NoError(t, err)

	e := &writeEnv{vc: repo.Views().(*viewController), pool: pool, tenantID: tenantID, place: place, repo: repo}
	e.cfg = e.define(t, "task", false)

	return e
}

func (e *writeEnv) define(t testing.TB, name string, durable bool) *TaskConfig {
	t.Helper()

	cfg, err := e.repo.Configs().PutTaskConfig(context.Background(), e.tenantID, DefaultNamespace, PutTaskConfigOpts{
		DefaultPriority: 1,
		Name:            name,
		Checksum:        uuid.NewString(),
		Sticky:          sqlcv2.V2StickyStrategyNONE,
		TaskConfigOpts: TaskConfigOpts{
			ActionID:         "action:" + name,
			IsDurable:        durable,
			ScheduleTimeout:  5 * time.Minute,
			ExecutionTimeout: time.Minute,
		},
	})
	require.NoError(t, err)

	return cfg
}

// task creates a task and moves it to status: QUEUED, ASSIGNED, RUNNING, or "FINAL".
func (e *writeEnv) task(t testing.TB, status string) uuid.UUID {
	t.Helper()

	ctx := context.Background()
	id := uuid.Must(uuid.NewV7())

	_, err := e.vc.CreateTasks(ctx, e.tenantID, DefaultNamespace, nil, []CreateTaskOpts{{ID: id, Config: e.cfg, Input: []byte(`{}`), RootTaskID: id}})
	require.NoError(t, err)

	if status == "QUEUED" {
		return id
	}

	require.NoError(t, v2test.Assign(ctx, e.pool, e.tenantID, id, uuid.New()))

	if status == "ASSIGNED" {
		return id
	}

	require.NoError(t, e.vc.StartTask(ctx, e.tenantID, DefaultNamespace, id, nil))

	if status == "RUNNING" {
		return id
	}

	_, err = e.vc.FinalizeTask(ctx, e.tenantID, DefaultNamespace, FinalizeTaskOpts{TaskID: id, Status: TaskFinalStatusCompleted, FromWorker: true})
	require.NoError(t, err)

	return id
}

func (e *writeEnv) start(id uuid.UUID) *writeOp {
	attempt := int32(0)
	return e.vc.startOp(context.Background(), e.place, id, &attempt, time.Now())
}

func (e *writeEnv) finalize(t testing.TB, opts FinalizeTaskOpts) *writeOp {
	t.Helper()

	op, _, err := e.vc.finalizeOp(context.Background(), e.tenantID, e.place, opts)
	require.NoError(t, err)

	return op
}

// status is the task's active status, or "FINAL" when it has no active row.
func (e *writeEnv) status(t testing.TB, id uuid.UUID) string {
	t.Helper()

	return queryOne[string](t, e.pool, `SELECT COALESCE((SELECT status::text FROM v2_active_runs WHERE id = $1), 'FINAL')`, id)
}

// events is how many events the task's topic has.
func (e *writeEnv) events(t testing.TB, id uuid.UUID) int {
	t.Helper()

	_, table := activeChunk(t, e.pool, e.place.PartitionID)

	return queryOne[int](t, e.pool, fmt.Sprintf(`SELECT count(*) FROM %s WHERE topic_id = $1`, pgx.Identifier{table}.Sanitize()), id)
}

// TestTaskWritesFollowTheirRules runs every task write from every status, each on a fresh task, and
// checks the outcome against taskRules: a write valid in the status appends its event and leaves the
// row where its rule says; any other writes nothing and leaves the row as it was.
func TestTaskWritesFollowTheirRules(t *testing.T) {
	e := newWriteEnv(t)
	ctx := context.Background()

	writes := map[taskWrite]func(id uuid.UUID) *writeOp{
		taskStart: e.start,
		taskReport: func(id uuid.UUID) *writeOp {
			return e.finalize(t, FinalizeTaskOpts{TaskID: id, Status: TaskFinalStatusCompleted, FromWorker: true})
		},
		taskFinalize: func(id uuid.UUID) *writeOp {
			return e.finalize(t, FinalizeTaskOpts{TaskID: id, Status: TaskFinalStatusCancelled})
		},
	}

	for write, op := range writes {
		rule := taskRules[write]

		for _, from := range []string{"QUEUED", "ASSIGNED", "RUNNING", "FINAL"} {
			t.Run(fmt.Sprintf("%s from %s", write, from), func(t *testing.T) {
				id := e.task(t, from)
				before := e.events(t, id)

				o := op(id)
				require.NoError(t, e.vc.write(ctx, e.tenantID, e.place, o))

				if write == taskStart && from == "RUNNING" {
					// a start reported again on the attempt it started: accepted, and nothing to write
					require.NoError(t, o.err)
					require.Equal(t, before, e.events(t, id))
					require.Equal(t, from, e.status(t, id))

					return
				}

				if from == "FINAL" || (rule.from != nil && !slices.Contains(rule.from, sqlcv2.V2RunActiveStatus(from))) {
					require.True(t, IsTaskNotActive(o.err), "got %v", o.err)
					require.Equal(t, before, e.events(t, id), "a refused write appended")
					require.Equal(t, from, e.status(t, id))

					return
				}

				require.NoError(t, o.err)
				require.Equal(t, before+1, e.events(t, id))

				want := map[taskTo]string{toSame: from, toRunning: "RUNNING", toFinal: "FINAL"}[rule.to]
				require.Equal(t, want, e.status(t, id))
			})
		}
	}
}

// TestStaleOpInBatchIsSkipped: an op made stale by an earlier op of the same write is skipped, and
// the rest of the write commits.
func TestStaleOpInBatchIsSkipped(t *testing.T) {
	e := newWriteEnv(t)
	a, b := e.task(t, "RUNNING"), e.task(t, "ASSIGNED")

	report := FinalizeTaskOpts{TaskID: a, Status: TaskFinalStatusCompleted, FromWorker: true}
	first, again, other := e.finalize(t, report), e.finalize(t, report), e.start(b)

	require.NoError(t, e.vc.write(context.Background(), e.tenantID, e.place, first, again, other))

	require.NoError(t, first.err)
	require.True(t, IsTaskNotActive(again.err))
	require.NoError(t, other.err)

	require.Equal(t, 3, e.events(t, a), "TASK_CREATED, TASK_STARTED and one TASK_COMPLETED")
	require.Equal(t, "FINAL", e.status(t, a))
	require.Equal(t, "RUNNING", e.status(t, b))
}

// TestWriteOfSeveralNamespaces writes two tenants' reports as one transaction: each tenant's ops are
// guarded against its own rows, and one refused leaves the others alone.
func TestWriteOfSeveralNamespaces(t *testing.T) {
	e := newWriteEnv(t)
	f := newWriteEnvOn(t, e.pool, e.repo)

	a, b := e.task(t, "ASSIGNED"), f.task(t, "ASSIGNED")
	first, other := e.start(a), f.start(b)
	// a's id under f's tenant: the row is not f's, so there is nothing to start
	foreign := f.start(a)

	require.NoError(t, e.vc.writeGroups(context.Background(), []*writeGroup{
		{tenantID: f.tenantID, place: f.place, ops: []*writeOp{foreign, other}},
		{tenantID: e.tenantID, place: e.place, ops: []*writeOp{first}},
	}))

	require.NoError(t, first.err)
	require.NoError(t, other.err)
	require.True(t, IsTaskNotActive(foreign.err))

	require.Equal(t, 2, e.events(t, a), "TASK_CREATED and one TASK_STARTED")
	require.Equal(t, 2, f.events(t, b), "TASK_CREATED and one TASK_STARTED")
	require.Equal(t, "RUNNING", e.status(t, a))
	require.Equal(t, "RUNNING", f.status(t, b))
}

// TestCachedPlansUseIndexes: a generic plan built while the active runs were drained still serves
// them when they have filled up again, so none may scan the table.
func TestCachedPlansUseIndexes(t *testing.T) {
	e := newWriteEnv(t)
	ctx := context.Background()

	// the repository of the writes has one connection, whose plans the test then reads
	config := e.pool.Config().Copy()
	config.MaxConns = 1

	one, err := pgxpool.NewWithConfig(ctx, config)
	require.NoError(t, err)
	t.Cleanup(one.Close)

	vc := newTestRepository(t, one).Views().(*viewController)

	mustExec(t, e.pool, `VACUUM ANALYZE v2_active_runs`)

	// past the five runs after which Postgres considers a generic plan
	for range 10 {
		id := e.task(t, "ASSIGNED")

		require.NoError(t, vc.write(ctx, e.tenantID, e.place, e.start(id)))
		require.NoError(t, vc.write(ctx, e.tenantID, e.place, e.finalize(t, FinalizeTaskOpts{TaskID: id, Status: TaskFinalStatusCompleted})))
	}

	rows, err := one.Query(ctx, `
		SELECT name, statement, cardinality(parameter_types)
		FROM pg_prepared_statements
		WHERE statement LIKE '%v2_active_runs%' AND generic_plans > 0 AND cardinality(parameter_types) > 0`)
	require.NoError(t, err)

	type prepared struct {
		Name, Statement string
		Params          int
	}

	statements, err := pgx.CollectRows(rows, pgx.RowToStructByPos[prepared])
	require.NoError(t, err)
	require.NotEmpty(t, statements)

	// the plans explained are the ones the writes left in the cache
	mustExec(t, one, `SET plan_cache_mode = force_generic_plan`)

	for _, s := range statements {
		params := strings.TrimSuffix(strings.Repeat("NULL, ", s.Params), ", ")

		rows, err := one.Query(ctx, fmt.Sprintf(`EXPLAIN EXECUTE %s(%s)`, pgx.Identifier{s.Name}.Sanitize(), params), pgx.QueryExecModeSimpleProtocol)
		require.NoError(t, err)

		plan, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)

		assert.NotContains(t, strings.Join(plan, "\n"), "Seq Scan on v2_active_runs", s.Statement)
	}
}

func TestPackJSON(t *testing.T) {
	item := strings.Repeat("x", 1000)
	oversized := strings.Repeat("y", 2*packedPayloadBytes)

	payloads, err := packJSON([]string{item, item, item, item, oversized, item})
	require.NoError(t, err)

	var sizes []int

	for _, p := range payloads {
		sizes = append(sizes, strings.Count(string(p), `"`)/2)

		if !strings.Contains(string(p), oversized) {
			assert.LessOrEqual(t, len(p), packedPayloadBytes)
		}
	}

	// in order, as many to a payload as fit, and the one that never fits on its own
	assert.Equal(t, []int{3, 1, 1, 1}, sizes)
}
