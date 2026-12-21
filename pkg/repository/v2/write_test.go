//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"context"
	"fmt"
	"slices"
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
	pc       PassContext
}

func newWriteEnv(t *testing.T) *writeEnv {
	t.Helper()

	pool := v2test.New(t)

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

// Fixture assignments and the pass under test share one claim on the partition.
func (e *writeEnv) passContext(t *testing.T) PassContext {
	t.Helper()

	if e.pc.ProcessID == uuid.Nil {
		processID := uuid.New()
		grants, err := e.sched.ClaimPartitions(t.Context(), processID, time.Hour)
		require.NoError(t, err)

		for _, grant := range grants {
			if grant.PartitionID == e.place.PartitionID {
				e.pc = PassContext{
					Placement: e.place,
					Namespace: Namespace{ID: e.place.TenantNamespaceID, TenantID: e.tenantID, Namespace: DefaultNamespace, PartitionID: e.place.PartitionID},
					ProcessID: processID,
					Grant:     grant,
				}
				break
			}
		}

		require.Equal(t, processID, e.pc.ProcessID, "scheduler must own partition %d", e.place.PartitionID)
	}

	e.pc.Now = time.Now()
	return e.pc
}

func (e *writeEnv) assign(t *testing.T, id uuid.UUID, cfg *TaskConfig) {
	t.Helper()
	runs, err := e.vc.LookupRuns(t.Context(), e.tenantID, []uuid.UUID{id})
	require.NoError(t, err)
	require.Len(t, runs, 1)

	a := Assignment{
		TaskID: id, WorkerID: uuid.New(), ProcessID: uuid.New(),
		IsDurable: cfg.IsDurable(), ExecutionTimeout: cfg.ExecutionTimeout,
		CreatedChunkID: runs[0].Chunks[0], CreatedEventID: runs[0].CreatedEventID,
	}
	if a.IsDurable {
		a.InvocationCount = 1
	}

	written, err := e.sched.WriteDecisions(t.Context(), e.passContext(t), Decisions{Assignments: []Assignment{a}})
	require.NoError(t, err)
	require.Len(t, written.Events, 1)
	require.Equal(t, EventKindTaskAssigned, written.Events[0].Kind)
	require.Equal(t, id, written.Events[0].TopicID)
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

	e.assign(t, id, e.cfg)

	if status == "ASSIGNED" {
		return id
	}

	require.NoError(t, e.vc.startTask(ctx, e.tenantID, DefaultNamespace, id, nil))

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
			return e.vc.startOp(ctx, e.place, id, &attempt, time.Now())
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
		taskFinalize: func(id uuid.UUID) *writeOp {
			op, _, err := e.vc.finalizeOp(ctx, e.tenantID, e.place, FinalizeTaskOpts{TaskID: id, Status: TaskFinalStatusCancelled})
			require.NoError(t, err)
			return op
		},
		taskRetry: func(id uuid.UUID) *writeOp {
			return e.vc.retryOp(ctx, e.place, FinalizeTaskOpts{TaskID: id, Status: TaskFinalStatusFailed}, 0, nil)
		},
	}

	for write, op := range writes {
		rule := taskRules[write]

		for _, from := range []string{"QUEUED", "ASSIGNED", "RUNNING", "FINAL"} {
			t.Run(fmt.Sprintf("%s from %s", write, from), func(t *testing.T) {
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

	a, b, c := e.task(t, "QUEUED"), e.task(t, "QUEUED"), e.task(t, "ASSIGNED")

	assignment := func(id uuid.UUID) Assignment {
		return Assignment{TaskID: id, WorkerID: uuid.New(), ProcessID: uuid.New(), CreatedChunkID: e.place.ChunkID}
	}

	pc := e.passContext(t)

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

	var as []Assignment

	for range 1000 {
		as = append(as, Assignment{TaskID: e.task(t, "QUEUED"), WorkerID: uuid.New(), ProcessID: uuid.New(), CreatedChunkID: e.place.ChunkID})
	}

	pc := e.passContext(t)

	written, err := e.sched.WriteDecisions(ctx, pc, Decisions{Assignments: as})
	require.NoError(t, err)
	require.Len(t, written.Events, len(as))
}
