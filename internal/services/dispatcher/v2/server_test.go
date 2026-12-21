//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/internal/services/dispatcher/contracts"
	v1contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/testing/harnessv2"
)

// TestHeldStartIsWrittenWhenItsClaimFails: the start report is the acknowledgement the scheduler's
// timeout looks for. A durable request that claims it and then fails must leave the start
// handler to write it, so the task reaches RUNNING.
func TestHeldStartIsWrittenWhenItsClaimFails(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	h := harnessv2.New(t)
	tenantID := h.TenantID
	taskID := h.AssignedTask(t, h.Task(t, "durable", true))
	l := zerolog.Nop()
	d := New(h.Repo, nil, &l)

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
	parent := repov2.DurableSpawn{TaskID: taskID, InvocationCount: 1}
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
