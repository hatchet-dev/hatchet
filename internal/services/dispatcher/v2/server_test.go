//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"context"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/internal/services/dispatcher/contracts"
	v1contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/repository/v2/v2test"
)

var pool *pgxpool.Pool

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	p, stop, err := v2test.Start(context.Background(), true)

	if err != nil {
		log.Print(err)
		return 1
	}

	defer stop()

	pool = p

	return m.Run()
}

// assignedDurableTask is a dispatcher on Postgres and one durable task of a fresh tenant, assigned
// to a worker as the scheduler leaves it, with a definition "child" for it to spawn. No scheduler
// and no pub/sub run here.
func assignedDurableTask(ctx context.Context, t *testing.T) (d *Dispatcher, tenantID, taskID uuid.UUID) {
	t.Helper()

	noErr := func(err error) {
		t.Helper()

		if err != nil {
			t.Fatal(err)
		}
	}

	l := zerolog.Nop()
	repo, stop, err := repov2.NewRepository(ctx, pool, nil, &l)
	noErr(err)
	t.Cleanup(stop)

	tenantID, taskID = uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	namespace := repov2.DefaultNamespace

	// placing a namespace is the scheduler's job
	_, err = sqlcv2.New().AssignNamespace(ctx, pool, sqlcv2.AssignNamespaceParams{TenantID: tenantID, Namespace: namespace})
	noErr(err)
	noErr(repo.Partitions().Refresh(ctx))

	put := func(name string, durable bool) *repov2.TaskConfig {
		cfg, err := repo.Configs().PutTaskConfig(ctx, tenantID, namespace, repov2.PutTaskConfigOpts{
			Name:            name,
			Checksum:        uuid.NewString(),
			DefaultPriority: 1,
			Sticky:          sqlcv2.V2StickyStrategyNONE,
			TaskConfigOpts: repov2.TaskConfigOpts{
				ActionID:         "action:" + name,
				IsDurable:        durable,
				ScheduleTimeout:  5 * time.Minute,
				ExecutionTimeout: time.Minute,
			},
		})
		noErr(err)

		return cfg
	}

	put("child", false)

	_, err = repo.Views().CreateTasks(ctx, tenantID, namespace, nil, []repov2.CreateTaskOpts{{
		ID:                 taskID,
		Config:             put("durable", true),
		Input:              []byte(`{}`),
		RootTaskID:         taskID,
		AdditionalMetadata: []byte(`{"team": "parent", "region": "eu"}`),
	}})
	noErr(err)
	noErr(v2test.Assign(ctx, pool, tenantID, taskID, uuid.New()))

	return New(repo, nil, &l), tenantID, taskID
}

// TestHeldStartIsWrittenWhenItsClaimFails: the start report is the acknowledgement the scheduler's
// timeout looks for, so the task must end up RUNNING whatever happens to the request that claimed
// the held report. Here a durable task's first TriggerRuns claims it and is then refused, because
// another process has the task's log at another node.
func TestHeldStartIsWrittenWhenItsClaimFails(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	d, tenantID, taskID := assignedDurableTask(ctx, t)

	// the held report is released by the claim, never by the timer
	d.SetStartLinger(time.Minute)

	started := make(chan error, 1)

	go func() {
		_, err := d.SendStepActionEvent(ctx, tenantID, &contracts.StepActionEvent{
			TaskRunExternalId: taskID.String(),
			EventType:         contracts.StepActionEventType_STEP_EVENT_TYPE_STARTED,
		})

		started <- err
	}()

	for held := false; !held; time.Sleep(time.Millisecond) {
		if ctx.Err() != nil {
			t.Fatal("the start report was never held back")
		}

		if info, ok := d.tasks.Load(taskID); ok {
			info.startMu.Lock()
			held = info.start != nil
			info.startMu.Unlock()

			info.mu.Lock()
			info.nextNodeID = 7
			info.mu.Unlock()
		}
	}

	session := &durableSession{sendFn: func(*v1contracts.DurableTaskResponse) error { return nil }}

	_, err := d.handleTriggerRuns(ctx, tenantID, taskID, session, &v1contracts.DurableTaskTriggerRunsRequest{
		DurableTaskExternalId: taskID.String(),
		TriggerOpts:           []*v1contracts.TriggerWorkflowRequest{{Name: "child", Input: `{}`}},
	})

	if !repov2.IsStaleInvocation(err) {
		t.Fatalf("TriggerRuns on a stale view of the log returned %v, want it refused as stale", err)
	}

	if err := <-started; err != nil {
		t.Errorf("the start report returned %v, want it acknowledged", err)
	}

	var (
		status    string
		startedAt *time.Time
	)

	if err := pool.QueryRow(ctx, `SELECT status::text, started_at FROM v2_active_runs WHERE id = $1`, taskID).Scan(&status, &startedAt); err != nil {
		t.Fatal(err)
	}

	if status != "RUNNING" || startedAt == nil {
		t.Errorf("task %s is %s with started_at %v, want RUNNING with its start time: TASK_STARTED was not written", taskID, status, startedAt)
	}
}

// TestDurableSpawnCarriesTheRequest: a child spawned over the durable stream gets everything its
// request says about it, as a child spawned over the admin API does.
func TestDurableSpawnCarriesTheRequest(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	d, tenantID, taskID := assignedDurableTask(ctx, t)

	var acks []*v1contracts.DurableTaskRunAckEntry

	session := &durableSession{sendFn: func(resp *v1contracts.DurableTaskResponse) error {
		acks = append(acks, resp.GetTriggerRunsAck().GetRunEntries()...)
		return nil
	}}

	spawn := func(opt *v1contracts.TriggerWorkflowRequest) error {
		_, err := d.handleTriggerRuns(ctx, tenantID, taskID, session, &v1contracts.DurableTaskTriggerRunsRequest{
			DurableTaskExternalId: taskID.String(),
			TriggerOpts:           []*v1contracts.TriggerWorkflowRequest{opt},
		})

		return err
	}

	priority, metadata, gpu := int32(3), `{"team": "child"}`, "a100"

	err := spawn(&v1contracts.TriggerWorkflowRequest{
		Name:                "child",
		Input:               `{"n": 1}`,
		Priority:            &priority,
		AdditionalMetadata:  &metadata,
		DesiredWorkerLabels: map[string]*v1contracts.DesiredWorkerLabels{"gpu": {StrValue: &gpu}},
	})

	if err != nil {
		t.Fatal(err)
	}

	if len(acks) != 1 {
		t.Fatalf("got %d acks, want one", len(acks))
	}

	var (
		gotPriority int32
		team        string
		region      string
		parentRun   string
		labels      string
	)

	err = pool.QueryRow(ctx, `
		SELECT priority, additional_metadata->>'team', additional_metadata->>'region',
			additional_metadata->>'hatchet__parent_workflow_run_id', desired_worker_labels::text
		FROM v2_active_runs WHERE id = $1`, acks[0].WorkflowRunExternalId).Scan(&gotPriority, &team, &region, &parentRun, &labels)

	if err != nil {
		t.Fatal(err)
	}

	if gotPriority != priority || team != "child" || region != "eu" || parentRun != taskID.String() || !strings.Contains(labels, gpu) {
		t.Errorf("the child has priority %d, team %q, region %q, parent run %q and labels %s; want the request's own and the parent's metadata", gotPriority, team, region, parentRun, labels)
	}

	for name, opt := range map[string]*v1contracts.TriggerWorkflowRequest{
		"input":    {Name: "child", Input: `{"n": `},
		"priority": {Name: "child", Input: `{}`, Priority: new(int32)},
	} {
		if err := spawn(opt); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("a spawn with an invalid %s returned %v, want it refused as invalid", name, err)
		}
	}

	if len(acks) != 1 {
		t.Errorf("got %d acks, want none for the refused spawns", len(acks)-1)
	}
}

// TestInvalidOutputFailsTheTask: an output jsonb cannot hold ends the task as FAILED with the
// reason, so that its worker is not left reporting it again.
func TestInvalidOutputFailsTheTask(t *testing.T) {
	for name, output := range map[string]string{
		"not JSON":         `{"n": `,
		"a null character": `{"n": "\u0000"}`,
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()

			d, tenantID, taskID := assignedDurableTask(ctx, t)

			_, err := d.SendStepActionEvent(ctx, tenantID, &contracts.StepActionEvent{
				TaskRunExternalId: taskID.String(),
				EventType:         contracts.StepActionEventType_STEP_EVENT_TYPE_COMPLETED,
				EventPayload:      output,
			})

			if err != nil {
				t.Fatal(err)
			}

			var status, message string

			if err := pool.QueryRow(ctx, `SELECT status::text, error_message FROM v2_finalized_runs WHERE id = $1`, taskID).Scan(&status, &message); err != nil {
				t.Fatal(err)
			}

			if status != "FAILED" || !strings.Contains(message, "taskOutput") {
				t.Errorf("task %s is %s with error %q, want FAILED for its output", taskID, status, message)
			}
		})
	}
}

// TestSweepForgetsIdleTasks: the end of a task may never pass through the process that sent it.
func TestSweepForgetsIdleTasks(t *testing.T) {
	d := &Dispatcher{}
	now := time.Now()
	connected, gone := uuid.New(), uuid.New()

	d.workers.Store(connected, &subscribedWorker{})

	add := func(workerID uuid.UUID, replays bool, idle time.Duration) uuid.UUID {
		id, task := uuid.New(), &inflightTask{workerID: workerID, replays: replays}
		task.used.Store(now.Add(-idle).UnixNano())
		d.tasks.Store(id, task)

		return id
	}

	tests := map[string]struct {
		id   uuid.UUID
		kept bool
	}{
		"used recently":                        {id: add(gone, false, inflightTTL/2), kept: true},
		"idle":                                 {id: add(connected, false, 2*inflightTTL)},
		"idle, replaying, worker still here":   {id: add(connected, true, 2*inflightTTL), kept: true},
		"idle, replaying, worker disconnected": {id: add(gone, true, 2*inflightTTL)},
	}

	d.sweep(now)

	for name, tt := range tests {
		if _, kept := d.tasks.Load(tt.id); kept != tt.kept {
			t.Errorf("%s: kept is %t, want %t", name, kept, tt.kept)
		}
	}
}

// TestWorkerLockIsForgotten: the lock excludes its holders from each other while it is being
// forgotten between them, and nothing is left once the worker has no stream.
func TestWorkerLockIsForgotten(t *testing.T) {
	d := &Dispatcher{}
	workerID := uuid.New()

	var (
		wg      sync.WaitGroup
		holders atomic.Int32
	)

	for range 32 {
		wg.Go(func() {
			for range 200 {
				unlock := d.lockWorker(workerID)

				if n := holders.Add(1); n != 1 {
					t.Errorf("%d holders at once, want one", n)
				}

				holders.Add(-1)
				unlock()
			}
		})
	}

	wg.Wait()

	if n := d.workerMu.Len(); n != 0 {
		t.Errorf("%d locks left, want none", n)
	}
}
