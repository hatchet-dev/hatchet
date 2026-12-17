//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"context"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// TestWriteContention measures the scheduler's writes against workers' reports on the same rows,
// by the size of the scheduler's batches, with and without waiting on row locks. Run it with
// V2_WRITE_BENCH=1; V2_WRITE_BENCH_SECONDS sets each configuration's length (default 8).
//
// One scheduler loop writes passes of `batch` decisions: assignments of fresh queued tasks, and in
// every pass a lost assignment on each task a worker is reporting on at that moment (up to one in
// five of the batch), the worst case of the scheduler and the workers writing the same rows.
// Sixteen workers report each assigned task started, then completed. A
// sampler reads pg_stat_activity every 5ms: of the samples in which a backend was busy, the share
// in which it waited on a lock is the time lost to locking.
func TestWriteContention(t *testing.T) {
	if os.Getenv("V2_WRITE_BENCH") == "" {
		t.Skip("set V2_WRITE_BENCH=1 to run")
	}

	seconds := 8

	if v, err := strconv.Atoi(os.Getenv("V2_WRITE_BENCH_SECONDS")); err == nil {
		seconds = v
	}

	ctx := context.Background()
	pool := startPostgres(t)
	tenantID := uuid.New()

	_, err := sqlcv2.New().AssignNamespace(ctx, pool, sqlcv2.AssignNamespaceParams{TenantID: tenantID, Namespace: DefaultNamespace})
	require.NoError(t, err)

	// one repository per side, on pools named for it, so the sampler can tell their backends apart
	sched := benchRepository(t, pool, "bench-scheduler", 4)
	workers := benchRepository(t, pool, "bench-workers", 32)

	require.NoError(t, sched.Partitions().Refresh(ctx))
	require.NoError(t, workers.Partitions().Refresh(ctx))

	place, err := sched.Partitions().Resolve(ctx, tenantID, DefaultNamespace)
	require.NoError(t, err)

	processID := uuid.New()
	grants, err := sched.Scheduler().ClaimPartitions(ctx, processID, time.Hour)
	require.NoError(t, err)

	var grant Grant

	for _, g := range grants {
		if g.PartitionID == place.PartitionID {
			grant = g
		}
	}

	cfg, err := sched.Configs().PutTaskConfig(ctx, tenantID, DefaultNamespace, PutTaskConfigOpts{
		DefaultPriority: 1,
		Name:            "bench",
		Checksum:        uuid.NewString(),
		Sticky:          sqlcv2.V2StickyStrategyNONE,
		TaskConfigOpts: TaskConfigOpts{
			ActionID:         "action:bench",
			ScheduleTimeout:  time.Hour,
			ExecutionTimeout: time.Hour,
		},
	})
	require.NoError(t, err)

	t.Logf("%-8s %-6s | %9s %8s %8s %9s %7s | %8s %7s %7s | %9s %9s | %8s",
		"mode", "batch", "decided/s", "pass p50", "pass p99", "lost/pass", "lost ok", "report/s", "rep p50", "rep p99", "sched lk%", "work lk%", "WAL B/wr")

	for _, mode := range []string{"wait", "sqlguard"} {
		pc := PassContext{
			Placement: place,
			Namespace: Namespace{TenantID: tenantID, Namespace: DefaultNamespace},
			ProcessID: processID,
			Grant:     grant,
		}

		switch mode {

		case "sqlguard":
			WritePathSQLGuard.Configure(&pc)

		}

		for _, batch := range []int{1, 10, 50, 200, 1000} {
			r := runContention(t, ctx, sched, workers, pool, pc, cfg, batch, time.Duration(seconds)*time.Second)

			t.Logf("%-8s %-6d | %9.0f %6.1fms %6.1fms %9.1f %6.1f%% | %8.0f %5.1fms %5.1fms | %8.1f%% %8.1f%% | %8.0f",
				mode, batch, r.decided, r.passP50, r.passP99, r.lostPerPass, r.lostApplied, r.reports, r.repP50, r.repP99, r.schedLock, r.workLock, r.walPerWrite)
		}
	}
}

func benchRepository(t *testing.T, pool *pgxpool.Pool, name string, conns int32) Repository {
	t.Helper()

	cfg, err := pgxpool.ParseConfig(pool.Config().ConnString())
	require.NoError(t, err)

	cfg.ConnConfig.RuntimeParams["application_name"] = name
	cfg.MaxConns = conns

	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(p.Close)

	l := zerolog.Nop()

	return NewRepository(p, nil, &l)
}

type contentionResult struct {
	decided, passP50, passP99, lostPerPass, lostApplied float64
	reports, repP50, repP99                             float64
	schedLock, workLock                                 float64
	// walPerWrite is the WAL written per scheduler decision and worker report
	walPerWrite float64
}

func runContention(t *testing.T, ctx context.Context, sched, workers Repository, pool *pgxpool.Pool, pc PassContext, cfg *TaskConfig, batch int, length time.Duration) contentionResult {
	t.Helper()

	// enough queued tasks for the configuration, created before it starts
	queued := make([]uuid.UUID, 0, 60_000)

	for len(queued) < cap(queued) {
		tasks := make([]CreateTaskOpts, 1000)

		for i := range tasks {
			id, err := uuid.NewV7()
			require.NoError(t, err)

			tasks[i] = CreateTaskOpts{ID: id, Config: cfg, Input: []byte(`{}`), RootTaskID: id}
			queued = append(queued, id)
		}

		_, err := sched.Views().CreateTasks(ctx, pc.Namespace.TenantID, DefaultNamespace, nil, tasks)
		require.NoError(t, err)
	}

	var walStart string
	require.NoError(t, pool.QueryRow(ctx, `SELECT pg_current_wal_lsn()::text`).Scan(&walStart))

	runCtx, cancel := context.WithTimeout(ctx, length)
	defer cancel()

	var (
		assigned = make(chan uuid.UUID, len(queued))
		// inflight is the task each worker is reporting on, or uuid.Nil
		inflight  [16]atomic.Pointer[uuid.UUID]
		reports   atomic.Int64
		repMu     sync.Mutex
		repLat    []time.Duration
		wg        sync.WaitGroup
		samples   [2][2]int64 // [scheduler, workers][busy, waiting on a lock]
		samplerWG sync.WaitGroup
	)

	samplerWG.Add(1)

	go func() {
		defer samplerWG.Done()

		for runCtx.Err() == nil {
			rows, err := pool.Query(ctx, `
				SELECT application_name, wait_event_type IS NOT DISTINCT FROM 'Lock'
				FROM pg_stat_activity
				WHERE application_name IN ('bench-scheduler', 'bench-workers')
					AND state IN ('active', 'idle in transaction')`)

			if err == nil {
				for rows.Next() {
					var (
						app  string
						lock bool
					)

					if rows.Scan(&app, &lock) == nil {
						side := 0

						if app == "bench-workers" {
							side = 1
						}

						samples[side][0]++

						if lock {
							samples[side][1]++
						}
					}
				}

				rows.Close()
			}

			time.Sleep(5 * time.Millisecond)
		}
	}()

	zero := int32(0)

	for w := range 16 {
		wg.Add(1)

		go func() {
			defer wg.Done()

			for {
				var id uuid.UUID

				select {
				case <-runCtx.Done():
					return
				case id = <-assigned:
				}

				inflight[w].Store(&id)

				start := time.Now()
				err := workers.Views().StartTask(ctx, pc.Namespace.TenantID, DefaultNamespace, id, &zero)

				if err == nil {
					_, err = workers.Views().FinalizeTask(ctx, pc.Namespace.TenantID, DefaultNamespace, FinalizeTaskOpts{TaskID: id, Status: TaskFinalStatusCompleted, Attempt: &zero, FromWorker: true})
				}

				if err != nil && !IsTaskNotActive(err) && runCtx.Err() == nil {
					t.Errorf("report on %s: %v", id, err)
					return
				}

				inflight[w].Store(nil)
				reports.Add(1)

				repMu.Lock()
				repLat = append(repLat, time.Since(start))
				repMu.Unlock()
			}
		}()
	}

	var (
		passLat              []time.Duration
		decided, assignTried int
		assignOK             int
		lostTried, lostOK    int
		next                 int
		began                = time.Now()
	)

	for runCtx.Err() == nil && next+batch <= len(queued) {
		var lost []Assignment

		for i := range inflight {
			if len(lost) >= batch/5 {
				break
			}

			if id := inflight[i].Load(); id != nil {
				lost = append(lost, Assignment{TaskID: *id, WorkerID: uuid.New(), ProcessID: pc.ProcessID, CreatedChunkID: pc.Placement.ChunkID})
			}
		}

		nLost := len(lost)

		d := Decisions{Lost: lost}

		for _, id := range queued[next : next+batch-nLost] {
			d.Assignments = append(d.Assignments, Assignment{TaskID: id, WorkerID: uuid.New(), ProcessID: pc.ProcessID, CreatedChunkID: pc.Placement.ChunkID})
		}

		next += batch - nLost
		pc.Now = time.Now()

		start := time.Now()
		written, err := sched.Scheduler().WriteDecisions(ctx, pc, d)
		require.NoError(t, err)
		passLat = append(passLat, time.Since(start))

		assignTried += len(d.Assignments)
		lostTried += len(d.Lost)

		for _, e := range written.Events {
			switch e.Kind {
			case EventKindTaskAssigned:
				assignOK++
				assigned <- e.TopicID
			case EventKindTaskAssignmentLost:
				lostOK++
			}
		}

		decided += len(written.Events)
	}

	elapsed := time.Since(began)

	cancel()
	wg.Wait()
	samplerWG.Wait()

	var wal float64
	require.NoError(t, pool.QueryRow(ctx, `SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), $1::pg_lsn)`, walStart).Scan(&wal))

	pct := func(n, of int) float64 {
		if of == 0 {
			return 0
		}

		return 100 * float64(n) / float64(of)
	}

	share := func(s [2]int64) float64 {
		if s[0] == 0 {
			return 0
		}

		return 100 * float64(s[1]) / float64(s[0])
	}

	return contentionResult{
		decided:     float64(decided) / elapsed.Seconds(),
		passP50:     quantileMs(passLat, 0.5),
		passP99:     quantileMs(passLat, 0.99),
		lostPerPass: float64(lostTried) / float64(max(len(passLat), 1)),
		lostApplied: pct(lostOK, lostTried),
		reports:     float64(reports.Load()) / elapsed.Seconds(),
		repP50:      quantileMs(repLat, 0.5),
		repP99:      quantileMs(repLat, 0.99),
		schedLock:   share(samples[0]),
		workLock:    share(samples[1]),
		walPerWrite: wal / float64(max(decided+int(reports.Load())*2, 1)),
	}
}

func quantileMs(d []time.Duration, q float64) float64 {
	if len(d) == 0 {
		return 0
	}

	s := slices.Clone(d)
	slices.Sort(s)

	return float64(s[int(q*float64(len(s)-1))].Microseconds()) / 1000
}
