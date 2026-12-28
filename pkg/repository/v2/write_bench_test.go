//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"context"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// TestReportThroughput measures workers' reports by how many report at once. Run it with
// V2_WRITE_BENCH=1; it takes about a minute.
//
// Every worker starts a task, then completes it, each report a write of its own as over the RPCs. The
// tasks are either unrelated, or children of one durable parent, whose log row every completion
// locks to satisfy the child's entry: the worst case for reports waiting on each other. "lock" is
// the share of the busy backends, sampled every 5 ms, that waited on a lock.
func TestReportThroughput(t *testing.T) {
	if os.Getenv("V2_WRITE_BENCH") == "" {
		t.Skip("set V2_WRITE_BENCH=1 to run")
	}

	e := newWriteEnv(t)

	t.Logf("%-10s %8s | %9s %8s %8s | %6s", "tasks", "workers", "tasks/s", "p50", "p99", "lock")

	for _, tasks := range []string{"unrelated", "one parent"} {
		for _, workers := range []int{1, 16, 128} {
			r := e.reportFor(t, 3*time.Second, tasks == "one parent", workers)

			t.Logf("%-10s %8d | %9.0f %6.1fms %6.1fms | %5.1f%%", tasks, workers, r.rate, r.p50, r.p99, r.lock)
		}
	}
}

type reportResult struct {
	// tasks finished a second, and the milliseconds one took over its two reports
	rate, p50, p99 float64
	lock           float64
}

func (e *writeEnv) reportFor(t *testing.T, length time.Duration, oneParent bool, workers int) reportResult {
	t.Helper()

	// more than the workers get through in the time
	tasks := 100_000

	if oneParent {
		tasks = 10_000
	}

	ctx := context.Background()
	reports := make(chan FinalizeTaskOpts, tasks)

	var (
		parentID   uuid.UUID
		invocation int32
	)

	if oneParent {
		parentID = uuid.Must(uuid.NewV7())

		_, err := e.vc.CreateTasks(ctx, e.tenantID, DefaultNamespace, nil, []CreateTaskOpts{{ID: parentID, Config: e.define(t, "parent", true), Input: []byte(`{}`), RootTaskID: parentID}})
		require.NoError(t, err)

		invocation = queryOne[int32](t, e.pool, `SELECT invocation_count FROM v2_durable_task WHERE task_id = $1`, parentID)
	}

	for created := 0; created < tasks; {
		batch := make([]CreateTaskOpts, 1000)

		for i := range batch {
			created++

			id := uuid.Must(uuid.NewV7())
			batch[i] = CreateTaskOpts{ID: id, Config: e.cfg, Input: []byte(`{}`), RootTaskID: id}
			report := FinalizeTaskOpts{TaskID: id, Status: TaskFinalStatusCompleted, Payload: []byte(`{"task":{}}`), FromWorker: true}

			if oneParent {
				batch[i].ParentTaskID, batch[i].NodeID = &parentID, int64(created)
				report.Waiter = &Waiter{TaskID: parentID, NodeID: int64(created)}
			}

			reports <- report
		}

		if oneParent {
			require.NoError(t, e.vc.SpawnDurable(ctx, e.tenantID, DefaultNamespace, DurableSpawn{TaskID: parentID, InvocationCount: invocation}, batch))
		} else {
			_, err := e.vc.CreateTasks(ctx, e.tenantID, DefaultNamespace, nil, batch)
			require.NoError(t, err)
		}
	}

	mustExec(t, e.pool, `UPDATE v2_active_runs SET status = 'ASSIGNED', worker_id = $2, assigned_at = now() WHERE tenant_id = $1 AND status = 'QUEUED'`, e.tenantID, uuid.New())
	mustExec(t, e.pool, `VACUUM ANALYZE v2_active_runs, v2_durable_task, v2_wait_condition`)

	runCtx, cancel := context.WithTimeout(ctx, length)
	defer cancel()

	var (
		wg, sampler   sync.WaitGroup
		busy, waiting atomic.Int64
		latencies     = make([][]time.Duration, workers)
		began         = time.Now()
	)

	sampler.Go(func() {
		for runCtx.Err() == nil {
			var b, w int64

			err := e.pool.QueryRow(ctx, `
				SELECT count(*), count(*) FILTER (WHERE wait_event_type = 'Lock')
				FROM pg_stat_activity
				WHERE datname = current_database() AND state <> 'idle' AND pid <> pg_backend_pid()`).Scan(&b, &w)

			if err == nil {
				busy.Add(b)
				waiting.Add(w)
			}

			time.Sleep(5 * time.Millisecond)
		}
	})

	for w := range workers {
		wg.Go(func() {
			attempt := int32(0)

			for runCtx.Err() == nil {
				var report FinalizeTaskOpts

				select {
				case report = <-reports:
				default:
					return
				}

				report.Attempt = &attempt
				start := time.Now()

				err := e.vc.StartTask(ctx, e.tenantID, DefaultNamespace, report.TaskID, &attempt)

				if err == nil {
					_, err = e.vc.FinalizeTask(ctx, e.tenantID, DefaultNamespace, report)
				}

				if err != nil {
					t.Errorf("report on %s: %v", report.TaskID, err)
					return
				}

				latencies[w] = append(latencies[w], time.Since(start))
			}
		})
	}

	wg.Wait()

	elapsed := time.Since(began)

	cancel()
	sampler.Wait()

	// the tasks nobody got to, and the parent, do not weigh on the next configuration
	mustExec(t, e.pool, `TRUNCATE v2_active_runs, v2_durable_task, v2_wait_condition`)

	all := slices.Sorted(slices.Values(slices.Concat(latencies...)))
	require.NotEmpty(t, all)

	quantile := func(q float64) float64 {
		return float64(all[int(q*float64(len(all)-1))].Microseconds()) / 1000
	}

	return reportResult{
		rate: float64(len(all)) / elapsed.Seconds(),
		p50:  quantile(0.5),
		p99:  quantile(0.99),
		lock: 100 * float64(waiting.Load()) / float64(max(busy.Load(), 1)),
	}
}
