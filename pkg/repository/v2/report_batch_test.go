//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestBatchedReportsEachGetTheirOwnResult(t *testing.T) {
	ctx := context.Background()
	e := newWriteEnv(t)

	assigned := make([]uuid.UUID, 3*maxReportBatch)

	for i := range assigned {
		assigned[i] = e.task(t, "ASSIGNED")
	}

	// a start on a queued task is refused, whichever batch it lands in
	queued := e.task(t, "QUEUED")

	start := func(id uuid.UUID) error {
		attempt := int32(0)
		return e.vc.reports.write(ctx, e.tenantID, e.place, id, e.vc.startOp(ctx, e.place, id, &attempt, nil, time.Now()))
	}

	errs := make([]error, len(assigned))
	var refused error
	var wg sync.WaitGroup

	for i, id := range assigned {
		wg.Go(func() { errs[i] = start(id) })
	}

	wg.Go(func() { refused = start(queued) })
	wg.Wait()

	for i, id := range assigned {
		require.NoError(t, errs[i])

		status, _ := e.row(t, id)
		require.Equal(t, "RUNNING", status)
	}

	require.True(t, IsTaskNotActive(refused))

	status, _ := e.row(t, queued)
	require.Equal(t, "QUEUED", status)
}

// TestReportsCheckedByTheirStatements: a write of reports whose statements check their own rows
// sees its earlier statements, and a final report appends the start it carries only while the task
// has not started.
func TestReportsCheckedByTheirStatements(t *testing.T) {
	ctx := context.Background()
	e := newWriteEnv(t)
	at := time.Now().Add(-time.Second).Truncate(time.Microsecond)

	final := func(id uuid.UUID, startedAt *time.Time) *writeOp {
		op, err := e.vc.finalizeStandaloneOp(ctx, e.place, FinalizeTaskOpts{TaskID: id, Status: TaskFinalStatusCompleted, FromWorker: true, StartedAt: startedAt})
		require.NoError(t, err)

		return op
	}

	startedAt := func(id uuid.UUID) time.Time {
		return queryOne[time.Time](t, e.pool, `SELECT started_at FROM v2_finalized_runs WHERE id = $1`, id)
	}

	// the start and the end of one task in the same write
	both := e.task(t, "ASSIGNED")
	start, end := e.vc.startOp(ctx, e.place, both, nil, nil, at), final(both, nil)
	require.NoError(t, e.vc.write(ctx, e.tenantID, e.place, nil, start, end))
	require.NoError(t, start.err)
	require.NoError(t, end.err)
	require.Equal(t, []EventKind{EventKindTaskStarted, EventKindTaskCompleted}, kinds(start.rows(), end.rows()))
	require.True(t, startedAt(both).Equal(at))

	// the end carries the start that was not written yet
	carried := e.task(t, "ASSIGNED")
	op := final(carried, &at)
	require.NoError(t, e.vc.write(ctx, e.tenantID, e.place, nil, op))
	require.NoError(t, op.err)
	require.Equal(t, []EventKind{EventKindTaskStarted, EventKindTaskCompleted}, kinds(op.rows()))
	require.Less(t, op.rows()[0].ID, op.rows()[1].ID)
	require.True(t, startedAt(carried).Equal(at))

	// a carried start that was already written adds nothing
	running := e.task(t, "RUNNING")
	op = final(running, &at)
	require.NoError(t, e.vc.write(ctx, e.tenantID, e.place, nil, op))
	require.NoError(t, op.err)
	require.Equal(t, []EventKind{EventKindTaskCompleted}, kinds(op.rows()))

	// a DAG step's start is its DAG run's first step start, once
	run, step := e.task(t, "ASSIGNED"), e.task(t, "ASSIGNED")
	mustExec(t, e.pool, `UPDATE v2_active_runs SET parent_task_id = $1 WHERE id = $2`, run, step)
	mustExec(t, e.pool, `INSERT INTO v2_dag_step (dag_task_version_id, readable_id, task_version_id, position) SELECT task_version_id, 'step', task_version_id, 0 FROM v2_active_runs WHERE id = $1`, step)
	require.NoError(t, e.vc.write(ctx, e.tenantID, e.place, nil, e.vc.startOp(ctx, e.place, step, nil, nil, at)))
	require.True(t, queryOne[time.Time](t, e.pool, `SELECT first_step_started_at FROM v2_active_runs WHERE id = $1`, run).Equal(at))

	// an end on a task already final is refused, and the rest of the write commits
	again, next := final(running, nil), final(e.task(t, "RUNNING"), nil)
	require.NoError(t, e.vc.write(ctx, e.tenantID, e.place, nil, again, next))
	require.True(t, IsTaskNotActive(again.err))
	require.Empty(t, again.rows())
	require.NoError(t, next.err)
}

func kinds(rows ...[]EventRow) []EventKind {
	var out []EventKind

	for _, rs := range rows {
		for _, r := range rs {
			out = append(out, r.Kind)
		}
	}

	return out
}

// TestReportBatchTakesOneReportPerTask: a task's second report waits for the next batch.
func TestReportBatchTakesOneReportPerTask(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	b1 := &reportBatcher{queued: []*reportRequest{{taskID: a}, {taskID: a}, {taskID: b}}}

	first := b1.take()
	require.Len(t, first, 2)
	require.Equal(t, []uuid.UUID{a, b}, []uuid.UUID{first[0].taskID, first[1].taskID})

	second := b1.take()
	require.Len(t, second, 1)
	require.Equal(t, a, second[0].taskID)
	require.Empty(t, b1.take())
}
