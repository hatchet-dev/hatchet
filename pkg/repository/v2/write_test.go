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
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	"github.com/hatchet-dev/hatchet/pkg/repository/v2/v2test"
)

type writeEnv struct {
	vc       *viewController
	sched    *schedulerRepository
	pool     *pgxpool.Pool
	tenantID uuid.UUID
	place    Placement
	cfg      *TaskConfig
	repo     Repository
}

func newWriteEnv(t *testing.T) *writeEnv {
	t.Helper()

	pool := startPostgres(t)

	return newWriteEnvOn(t, pool, newTestRepository(pool))
}

// newWriteEnvOn is a fresh tenant on the database of another env.
func newWriteEnvOn(t *testing.T, pool *pgxpool.Pool, repo Repository) *writeEnv {
	t.Helper()

	ctx := context.Background()
	tenantID := uuid.New()

	_, err := sqlcv2.New().AssignNamespace(ctx, pool, sqlcv2.AssignNamespaceParams{TenantID: tenantID, Namespace: DefaultNamespace})
	require.NoError(t, err)
	require.NoError(t, repo.Partitions().Refresh(ctx))

	place, err := repo.Partitions().Resolve(ctx, tenantID, DefaultNamespace)
	require.NoError(t, err)

	cfg, err := repo.Configs().PutTaskConfig(ctx, tenantID, DefaultNamespace, PutTaskConfigOpts{
		DefaultPriority: 1,
		Name:            "task",
		Checksum:        uuid.NewString(),
		Sticky:          sqlcv2.V2StickyStrategyNONE,
		TaskConfigOpts: TaskConfigOpts{
			ActionID:         "action:task",
			ScheduleTimeout:  5 * time.Minute,
			ExecutionTimeout: time.Minute,
		},
	})
	require.NoError(t, err)

	return &writeEnv{vc: repo.Views().(*viewController), sched: repo.Scheduler().(*schedulerRepository), pool: pool, tenantID: tenantID, place: place, cfg: cfg, repo: repo}
}

// task creates a task and moves it to status: QUEUED, ASSIGNED, RUNNING, or "FINAL".
func (e *writeEnv) task(t *testing.T, status string) uuid.UUID {
	t.Helper()

	ctx := context.Background()
	id, err := uuid.NewV7()
	require.NoError(t, err)

	_, err = e.vc.CreateTasks(ctx, e.tenantID, DefaultNamespace, nil, []CreateTaskOpts{{ID: id, Config: e.cfg, Input: []byte(`{}`), RootTaskID: id}})
	require.NoError(t, err)

	if status == "QUEUED" {
		return id
	}

	require.NoError(t, v2test.Assign(ctx, e.pool, e.tenantID, id, uuid.New()))

	if status == "ASSIGNED" {
		return id
	}

	require.NoError(t, e.vc.startTask(ctx, e.tenantID, DefaultNamespace, id, nil, nil))

	if status == "RUNNING" {
		return id
	}

	_, err = e.vc.FinalizeTask(ctx, e.tenantID, DefaultNamespace, FinalizeTaskOpts{TaskID: id, Status: TaskFinalStatusCompleted, FromWorker: true})
	require.NoError(t, err)

	return id
}

// row is the task's active row as (status, attempt), or "FINAL" when it has none.
func (e *writeEnv) row(t *testing.T, id uuid.UUID) (string, int32) {
	t.Helper()

	var (
		status  string
		attempt int32
	)

	err := e.pool.QueryRow(context.Background(), `SELECT status::text, retry_count + internal_retry_count FROM v2_active_runs WHERE id = $1`, id).Scan(&status, &attempt)

	if err != nil {
		return "FINAL", 0
	}

	return status, attempt
}

func (e *writeEnv) events(t *testing.T, id uuid.UUID) int {
	t.Helper()

	_, table := activeChunk(t, e.pool, e.place.PartitionID)

	return queryOne[int](t, e.pool, fmt.Sprintf(`SELECT count(*) FROM %s WHERE topic_id = $1`, table), id)
}

// TestTaskWritesFollowTheirRules runs every task write from every status, each on a fresh task, and
// checks the outcome against taskRules: a write valid in the status appends its event and leaves the
// row where its rule says; any other writes nothing and leaves the row as it was.
func TestTaskWritesFollowTheirRules(t *testing.T) {
	e := newWriteEnv(t)
	ctx := context.Background()
	ps := &pass{PassContext: PassContext{Placement: e.place, Namespace: Namespace{TenantID: e.tenantID, Namespace: DefaultNamespace}, Now: time.Now()}, vc: e.vc, r: e.sched, messages: map[uuid.UUID][]*DispatchMessage{}}

	// the same rule, kept for a standalone task (finalizeStandaloneOp)
	const standalone taskWrite = " standalone"

	writes := map[taskWrite]func(id uuid.UUID) *writeOp{
		taskAssign: func(id uuid.UUID) *writeOp {
			return ps.assign(ctx, Assignment{TaskID: id, WorkerID: uuid.New(), ProcessID: uuid.New(), CreatedChunkID: e.place.ChunkID})
		},
		taskAssignmentLost: func(id uuid.UUID) *writeOp {
			return ps.assignmentLostGuarded(ctx, Assignment{TaskID: id, WorkerID: uuid.New(), ProcessID: uuid.New(), CreatedChunkID: e.place.ChunkID})
		},
		taskRequeueUnacked: func(id uuid.UUID) *writeOp {
			return ps.requeue(ctx, Requeue{TaskID: id, Reason: RequeueUnacknowledged})
		},
		taskRequeueWorkerDown: func(id uuid.UUID) *writeOp {
			return ps.requeue(ctx, Requeue{TaskID: id, Reason: RequeueWorkerDown})
		},
		taskStart: func(id uuid.UUID) *writeOp {
			attempt := int32(0)
			return e.vc.startOp(ctx, e.place, id, &attempt, nil, time.Now())
		},
		taskRefreshTimeout: func(id uuid.UUID) *writeOp {
			op, _ := e.vc.refreshTimeoutOp(ctx, e.place, id, 0, time.Minute)
			return op
		},
		taskReport: func(id uuid.UUID) *writeOp {
			op, _, err := e.vc.finalizeOp(ctx, e.tenantID, e.place, FinalizeTaskOpts{TaskID: id, Status: TaskFinalStatusCompleted, FromWorker: true})
			require.NoError(t, err)
			return op
		},
		taskReport + standalone: func(id uuid.UUID) *writeOp {
			op, err := e.vc.finalizeStandaloneOp(ctx, e.place, FinalizeTaskOpts{TaskID: id, Status: TaskFinalStatusCompleted, FromWorker: true})
			require.NoError(t, err)
			return op
		},
		taskFinalize + standalone: func(id uuid.UUID) *writeOp {
			op, err := e.vc.finalizeStandaloneOp(ctx, e.place, FinalizeTaskOpts{TaskID: id, Status: TaskFinalStatusCancelled})
			require.NoError(t, err)
			return op
		},
		taskFinalize: func(id uuid.UUID) *writeOp {
			op, _, err := e.vc.finalizeOp(ctx, e.tenantID, e.place, FinalizeTaskOpts{TaskID: id, Status: TaskFinalStatusCancelled})
			require.NoError(t, err)
			return op
		},
		taskRetry: func(id uuid.UUID) *writeOp {
			return e.vc.retryOp(ctx, e.place, FinalizeTaskOpts{TaskID: id, Status: TaskFinalStatusFailed}, 0, nil)
		},
	}

	for name, op := range writes {
		write := taskWrite(strings.TrimSuffix(string(name), string(standalone)))
		rule := taskRules[write]

		for _, from := range []string{"QUEUED", "ASSIGNED", "RUNNING", "FINAL"} {
			t.Run(fmt.Sprintf("%s from %s", name, from), func(t *testing.T) {
				id := e.task(t, from)
				before := e.events(t, id)

				o := op(id)
				require.NoError(t, e.vc.write(ctx, e.tenantID, e.place, nil, o))

				valid := from != "FINAL" && (rule.from == nil || slices.Contains(rule.from, sqlcv2.V2RunActiveStatus(from)))
				status, attempt := e.row(t, id)

				if write == taskStart && from == "RUNNING" {
					// a start reported again on the attempt it started: accepted, and nothing to write
					require.NoError(t, o.err)
					require.Equal(t, before, e.events(t, id))
					require.Equal(t, from, status)

					return
				}

				if !valid {
					require.Error(t, o.err)
					require.Equal(t, before, e.events(t, id), "a refused write appended")
					require.Equal(t, from, status)

					return
				}

				require.NoError(t, o.err)
				require.Greater(t, e.events(t, id), before)

				switch rule.to {
				case toSame:
					require.Equal(t, from, status)
				case toAssigned:
					require.Equal(t, "ASSIGNED", status)
				case toRunning:
					require.Equal(t, "RUNNING", status)
				case toQueuedNext:
					require.Equal(t, "QUEUED", status)
					require.Equal(t, int32(1), attempt)
				case toFinal:
					require.Equal(t, "FINAL", status)
				}
			})
		}
	}
}

// TestStaleOpInBatchIsSkipped: an op made stale by an earlier op of the same write is skipped, and
// the rest of the write commits.
func TestStaleOpInBatchIsSkipped(t *testing.T) {
	e := newWriteEnv(t)
	ctx := context.Background()
	ps := &pass{PassContext: PassContext{Placement: e.place, Namespace: Namespace{TenantID: e.tenantID, Namespace: DefaultNamespace}, Now: time.Now()}, vc: e.vc, r: e.sched, messages: map[uuid.UUID][]*DispatchMessage{}}

	a, b := e.task(t, "QUEUED"), e.task(t, "QUEUED")

	first := ps.assign(ctx, Assignment{TaskID: a, WorkerID: uuid.New(), ProcessID: uuid.New(), CreatedChunkID: e.place.ChunkID})
	again := ps.assign(ctx, Assignment{TaskID: a, WorkerID: uuid.New(), ProcessID: uuid.New(), CreatedChunkID: e.place.ChunkID})
	other := ps.assign(ctx, Assignment{TaskID: b, WorkerID: uuid.New(), ProcessID: uuid.New(), CreatedChunkID: e.place.ChunkID})

	require.NoError(t, e.vc.write(ctx, e.tenantID, e.place, nil, first, again, other))

	require.NoError(t, first.err)
	require.True(t, IsTaskNotActive(again.err))
	require.NoError(t, other.err)

	require.Len(t, first.rows(), 1)
	require.Equal(t, 2, e.events(t, a), "TASK_CREATED and one TASK_ASSIGNED")

	statusA, _ := e.row(t, a)
	statusB, _ := e.row(t, b)
	require.Equal(t, "ASSIGNED", statusA)
	require.Equal(t, "ASSIGNED", statusB)
}

// TestWriteOfSeveralNamespaces writes two tenants' passes as one transaction: each pass's ops are
// guarded against its own rows, a stale one in one pass leaves the other pass alone, and each
// namespace's events land in its own chunk.
func TestWriteOfSeveralNamespaces(t *testing.T) {
	ctx := context.Background()
	e := newWriteEnv(t)
	f := newWriteEnvOn(t, e.pool, e.repo)

	passOf := func(env *writeEnv) *pass {
		return &pass{PassContext: PassContext{Placement: env.place, Namespace: Namespace{TenantID: env.tenantID, Namespace: DefaultNamespace}, Now: time.Now()}, vc: env.vc, r: env.sched, messages: map[uuid.UUID][]*DispatchMessage{}}
	}

	a, b := e.task(t, "QUEUED"), f.task(t, "QUEUED")
	pe, pf := passOf(e), passOf(f)

	first := pe.assign(ctx, Assignment{TaskID: a, WorkerID: uuid.New(), ProcessID: uuid.New(), CreatedChunkID: e.place.ChunkID})
	again := pe.assign(ctx, Assignment{TaskID: a, WorkerID: uuid.New(), ProcessID: uuid.New(), CreatedChunkID: e.place.ChunkID})
	other := pf.assign(ctx, Assignment{TaskID: b, WorkerID: uuid.New(), ProcessID: uuid.New(), CreatedChunkID: f.place.ChunkID})
	// a's id under f's tenant: the row is not f's, so the op finds nothing to assign
	foreign := pf.assign(ctx, Assignment{TaskID: a, WorkerID: uuid.New(), ProcessID: uuid.New(), CreatedChunkID: f.place.ChunkID})

	require.NoError(t, e.vc.writeGroups(ctx, nil, []*writeGroup{
		{tenantID: e.tenantID, place: e.place, ops: []*writeOp{first, again}},
		{tenantID: f.tenantID, place: f.place, ops: []*writeOp{other, foreign}},
	}))

	require.NoError(t, first.err)
	require.True(t, IsTaskNotActive(again.err))
	require.NoError(t, other.err)
	require.True(t, IsTaskNotActive(foreign.err))

	require.Equal(t, 2, e.events(t, a), "TASK_CREATED and one TASK_ASSIGNED")
	require.Equal(t, 2, f.events(t, b), "TASK_CREATED and one TASK_ASSIGNED")

	statusA, _ := e.row(t, a)
	statusB, _ := f.row(t, b)
	require.Equal(t, "ASSIGNED", statusA)
	require.Equal(t, "ASSIGNED", statusB)
}

// TestPassWriteSkipsStaleDecisions: a task assigned twice in one pass is assigned once, a lost
// assignment on a task that is not assigned writes nothing, and the rest of the pass is written.
func TestPassWriteSkipsStaleDecisions(t *testing.T) {
	ctx := context.Background()
	e := newWriteEnv(t)

	processID := uuid.New()
	grants, err := e.sched.ClaimPartitions(ctx, processID, time.Hour)
	require.NoError(t, err)

	var grant Grant

	for _, g := range grants {
		if g.PartitionID == e.place.PartitionID {
			grant = g
		}
	}

	a, b, c := e.task(t, "QUEUED"), e.task(t, "QUEUED"), e.task(t, "ASSIGNED")

	assignment := func(id uuid.UUID) Assignment {
		return Assignment{TaskID: id, WorkerID: uuid.New(), ProcessID: uuid.New(), CreatedChunkID: e.place.ChunkID}
	}

	pc := PassContext{Placement: e.place, Namespace: Namespace{TenantID: e.tenantID, Namespace: DefaultNamespace}, ProcessID: processID, Grant: grant, Now: time.Now()}

	written, err := e.sched.WriteDecisions(ctx, pc, Decisions{
		Assignments: []Assignment{assignment(a), assignment(a), assignment(b)},
		Lost:        []Assignment{assignment(c), assignment(b)},
	})
	require.NoError(t, err)

	kinds := map[uuid.UUID][]EventKind{}

	for _, row := range written.Events {
		kinds[row.TopicID] = append(kinds[row.TopicID], row.Kind)
	}

	require.Equal(t, []EventKind{EventKindTaskAssigned}, kinds[a])
	require.Equal(t, []EventKind{EventKindTaskAssigned}, kinds[b])
	require.Equal(t, []EventKind{EventKindTaskAssignmentLost}, kinds[c])
	require.Equal(t, 2, e.events(t, b), "TASK_CREATED and TASK_ASSIGNED")

	statusA, _ := e.row(t, a)
	require.Equal(t, "ASSIGNED", statusA)
}

func TestLargePassWritesEveryAssignment(t *testing.T) {
	ctx := context.Background()
	e := newWriteEnv(t)

	processID := uuid.New()
	grants, err := e.sched.ClaimPartitions(ctx, processID, time.Hour)
	require.NoError(t, err)

	var grant Grant

	for _, g := range grants {
		if g.PartitionID == e.place.PartitionID {
			grant = g
		}
	}

	var as []Assignment

	for range 1000 {
		as = append(as, Assignment{TaskID: e.task(t, "QUEUED"), WorkerID: uuid.New(), ProcessID: uuid.New(), CreatedChunkID: e.place.ChunkID})
	}

	pc := PassContext{Placement: e.place, Namespace: Namespace{TenantID: e.tenantID, Namespace: DefaultNamespace}, ProcessID: processID, Grant: grant, Now: time.Now()}

	written, err := e.sched.WriteDecisions(ctx, pc, Decisions{Assignments: as})
	require.NoError(t, err)
	require.Len(t, written.Events, len(as))
}

// TestDurableLogIsWrittenUnderItsTaskRow: a write that names a task's durable log waits for a
// transaction holding the task's active row, which every writer of the log holds.
func TestDurableLogIsWrittenUnderItsTaskRow(t *testing.T) {
	ctx := context.Background()
	e := newWriteEnv(t)
	id := e.task(t, "RUNNING")

	holder, err := e.pool.Begin(ctx)
	require.NoError(t, err)

	defer func() { _ = holder.Rollback(ctx) }()

	_, err = holder.Exec(ctx, `SELECT 1 FROM v2_active_runs WHERE id = $1 FOR UPDATE`, id)
	require.NoError(t, err)

	done := make(chan error, 1)

	go func() {
		done <- e.vc.write(ctx, e.tenantID, e.place, nil, &writeOp{locks: locks{durables: []uuid.UUID{id}}})
	}()

	select {
	case err := <-done:
		t.Fatalf("the write did not wait for the task's row: %v", err)
	case <-time.After(300 * time.Millisecond):
	}

	require.NoError(t, holder.Rollback(ctx))
	require.NoError(t, <-done)
}

// TestWorkerReportsApplyOnlyFromTheAssignedWorker: a report that names its worker is refused, and
// writes nothing, when the task is assigned to another worker on the same attempt, through each
// path a report takes: the start and a standalone final in SQL, a final and a retry in Go.
func TestWorkerReportsApplyOnlyFromTheAssignedWorker(t *testing.T) {
	e := newWriteEnv(t)
	ctx := context.Background()
	attempt := int32(0)
	worker, other := uuid.New(), uuid.New()

	reports := map[string]func(id uuid.UUID, from uuid.UUID) *writeOp{
		"start": func(id, from uuid.UUID) *writeOp {
			return e.vc.startOp(ctx, e.place, id, &attempt, &from, time.Now())
		},
		"standalone final": func(id, from uuid.UUID) *writeOp {
			op, err := e.vc.finalizeStandaloneOp(ctx, e.place, FinalizeTaskOpts{TaskID: id, Status: TaskFinalStatusCompleted, FromWorker: true, Attempt: &attempt, WorkerID: &from})
			require.NoError(t, err)
			return op
		},
		"final": func(id, from uuid.UUID) *writeOp {
			op, _, err := e.vc.finalizeOp(ctx, e.tenantID, e.place, FinalizeTaskOpts{TaskID: id, Status: TaskFinalStatusCompleted, FromWorker: true, Attempt: &attempt, WorkerID: &from})
			require.NoError(t, err)
			return op
		},
		"retry": func(id, from uuid.UUID) *writeOp {
			return e.vc.retryOp(ctx, e.place, FinalizeTaskOpts{TaskID: id, Status: TaskFinalStatusFailed, FromWorker: true, Attempt: &attempt, WorkerID: &from}, attempt, nil)
		},
	}

	for name, report := range reports {
		t.Run(name, func(t *testing.T) {
			id := e.task(t, "QUEUED")
			require.NoError(t, v2test.Assign(ctx, e.pool, e.tenantID, id, worker))
			before := e.events(t, id)

			op := report(id, other)
			require.NoError(t, e.vc.write(ctx, e.tenantID, e.place, nil, op))
			require.Equal(t, codeTaskOtherWorker, guardCode(op.err), "%v", op.err)
			require.True(t, IsTaskNotActive(op.err))
			require.Equal(t, before, e.events(t, id))

			status, _ := e.row(t, id)
			require.Equal(t, "ASSIGNED", status)

			op = report(id, worker)
			require.NoError(t, e.vc.write(ctx, e.tenantID, e.place, nil, op))
			require.NoError(t, op.err)
			require.Greater(t, e.events(t, id), before)
		})
	}
}
