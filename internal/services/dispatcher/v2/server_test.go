//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"context"
	"log"
	"os"
	"testing"
	"time"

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
// to a worker as the scheduler leaves it. No scheduler and no pub/sub run here.
func assignedDurableTask(ctx context.Context, t *testing.T) (d *Dispatcher, tenantID, taskID uuid.UUID) {
	t.Helper()

	noErr := func(err error) {
		t.Helper()

		if err != nil {
			t.Fatal(err)
		}
	}

	l := zerolog.Nop()
	repo := repov2.NewRepository(pool, nil, &l)
	tenantID, taskID = uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	namespace := repov2.DefaultNamespace

	// placing a namespace is the scheduler's job
	_, err := sqlcv2.New().AssignNamespace(ctx, pool, sqlcv2.AssignNamespaceParams{TenantID: tenantID, Namespace: namespace})
	noErr(err)
	noErr(repo.Partitions().Refresh(ctx))

	cfg, err := repo.Configs().PutTaskConfig(ctx, tenantID, namespace, repov2.PutTaskConfigOpts{
		Name:            "durable",
		Checksum:        uuid.NewString(),
		DefaultPriority: 1,
		Sticky:          sqlcv2.V2StickyStrategyNONE,
		TaskConfigOpts: repov2.TaskConfigOpts{
			ActionID:         "action:durable",
			IsDurable:        true,
			ScheduleTimeout:  5 * time.Minute,
			ExecutionTimeout: time.Minute,
		},
	})
	noErr(err)

	_, err = repo.Views().CreateTasks(ctx, tenantID, namespace, nil, []repov2.CreateTaskOpts{{ID: taskID, Config: cfg, Input: []byte(`{}`), RootTaskID: taskID}})
	noErr(err)
	noErr(v2test.Assign(ctx, pool, tenantID, taskID, uuid.New()))

	return New(repo, nil, &l), tenantID, taskID
}

// TestHeldStartIsWrittenWhenItsClaimFails: the start report is the acknowledgement the scheduler's
// timeout looks for. A durable request that claims it and then fails must leave the start
// handler to write it, so the task reaches RUNNING.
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
		}
	}

	// Another writer advances the log after the dispatcher read it. The spawn must reach
	// the write with the held start before the guard refuses its stale node.
	parent := repov2.DurableSpawn{TaskID: taskID}
	if err := d.repo.Views().CreateMemo(ctx, tenantID, repov2.DefaultNamespace, parent, 1, []byte("race"), nil); err != nil {
		t.Fatal(err)
	}

	session := &durableSession{sendFn: func(*v1contracts.DurableTaskResponse) error { return nil }}

	_, err := d.handleTriggerRuns(ctx, tenantID, taskID, session, &v1contracts.DurableTaskTriggerRunsRequest{
		DurableTaskExternalId: taskID.String(),
		InvocationCount:       parent.InvocationCount,
		TriggerOpts:           []*v1contracts.TriggerWorkflowRequest{{Name: "durable"}},
	})

	if !repov2.IsDurableLogMoved(err) {
		t.Fatalf("TriggerRuns returned %v, want the write refused for a moved log", err)
	}

	select {
	case err := <-started:
		if err != nil {
			t.Fatalf("the start report returned %v, want it acknowledged", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the failed spawn did not release the held start")
	}

	runs, err := d.repo.Views().LookupRuns(ctx, tenantID, []uuid.UUID{taskID})
	if err != nil {
		t.Fatal(err)
	}

	if len(runs) != 1 || runs[0].Status != "RUNNING" || runs[0].StartedAt == nil {
		t.Errorf("task %s must be RUNNING with its start time after the failed spawn", taskID)
	}
}
