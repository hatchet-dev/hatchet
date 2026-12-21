//go:build !e2e && !load && !rampup && !integration

package admin

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hatchet-dev/hatchet/internal/services/admin/contracts"
	v1contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/testing/harnessv2"
)

func noErr(t *testing.T, err error) {
	t.Helper()

	if err != nil {
		t.Fatal(err)
	}
}

func parentOfKind(t *testing.T, durable bool) (*harnessv2.Harness, uuid.UUID) {
	t.Helper()

	h := harnessv2.New(t)
	parent := h.Task(t, "parent", durable)
	h.Task(t, "child", false)

	return h, h.AssignedTask(t, parent)
}

// spawnChild is a trigger request for the parent's child at an index, with a key when one is given.
func spawnChild(parentID uuid.UUID, index int32, key *string) *v1contracts.TriggerWorkflowRequest {
	parent := parentID.String()

	return &v1contracts.TriggerWorkflowRequest{Name: "child", Input: `{}`, ParentTaskRunExternalId: &parent, ChildIndex: &index, ChildKey: key}
}

func children(ctx context.Context, t *testing.T, pool *pgxpool.Pool, parentID uuid.UUID) []uuid.UUID {
	t.Helper()

	var ids []uuid.UUID

	noErr(t, pool.QueryRow(ctx, `SELECT COALESCE(array_agg(id ORDER BY id), '{}') FROM v2_active_runs WHERE parent_task_id = $1`, parentID).Scan(&ids))

	return ids
}

// newInvocation is what the scheduler does to a durable task's log row when it assigns the task
// again.
func newInvocation(ctx context.Context, t *testing.T, pool *pgxpool.Pool, parentID uuid.UUID) {
	t.Helper()

	_, err := pool.Exec(ctx, `UPDATE v2_durable_task SET invocation_count = invocation_count + 1 WHERE task_id = $1`, parentID)
	noErr(t, err)
}

// raceHook runs each function once, at a point where another request's write can land inside
// this request: afterLookup when the first GetTaskInfo has returned (between this request's read
// of the parent and its own write), afterSpawn when the first SpawnDurable has returned (between a
// refused write and what the request does about it).
type raceHook struct {
	repov2.Repository
	afterLookup func()
	afterSpawn  func()
}

func (r *raceHook) Views() repov2.ViewController {
	return &raceHookViews{ViewController: r.Repository.Views(), hook: r}
}

type raceHookViews struct {
	repov2.ViewController
	hook *raceHook
}

func once(f *func()) {
	if run := *f; run != nil {
		*f = nil
		run()
	}
}

func (v *raceHookViews) GetTaskInfo(ctx context.Context, tenantID, taskID uuid.UUID) (*repov2.TaskInfo, error) {
	info, err := v.ViewController.GetTaskInfo(ctx, tenantID, taskID)

	once(&v.hook.afterLookup)

	return info, err
}

func (v *raceHookViews) SpawnDurable(ctx context.Context, tenantID uuid.UUID, namespace string, spawn repov2.DurableSpawn, tasks []repov2.CreateTaskOpts) error {
	err := v.ViewController.SpawnDurable(ctx, tenantID, namespace, spawn, tasks)

	once(&v.hook.afterSpawn)

	return err
}

// TestConcurrentTriggersOfOneChild: two requests spawn the same child of a durable parent (an SDK
// repeats a trigger whose response was lost), and the first commits after the second has looked
// the child up. The parent must end up with one child, and both requests answer with it.
func TestConcurrentTriggersOfOneChild(t *testing.T) {
	empty := ""

	for _, c := range []struct {
		name string
		key  *string
		// the parent completes: once the first request has committed (the second's spawn finds
		// no parent), or once the second's spawn has been refused for the moved log (its next
		// read of the parent finds none)
		parentEnds, parentEndsAfterRefusal bool
	}{
		{name: "by index"},
		{name: "by an empty key", key: &empty},
		{name: "the parent ends after the first request", parentEnds: true},
		{name: "the parent ends after the second request is refused", parentEndsAfterRefusal: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()

			h, parentID := parentOfKind(t, true)

			endParent := func() {
				_, err := h.Repo.Views().FinalizeTask(ctx, h.TenantID, repov2.DefaultNamespace, repov2.FinalizeTaskOpts{TaskID: parentID, Status: repov2.TaskFinalStatusCompleted, IsDurable: true})
				noErr(t, err)
			}

			var first *v2Trigger

			one := &AdminServiceImpl{repov2: h.Repo}
			hook := &raceHook{Repository: h.Repo, afterLookup: func() {
				var err error

				first, err = one.newV2Trigger(ctx, h.TenantID, spawnChild(parentID, 0, c.key))
				noErr(t, err)

				_, _, err = one.createV2(ctx, h.TenantID, []*v2Trigger{first})
				noErr(t, err)

				if c.parentEnds {
					endParent()
				}
			}}

			if c.parentEndsAfterRefusal {
				hook.afterSpawn = endParent
			}

			two := &AdminServiceImpl{repov2: hook}

			second, err := two.newV2Trigger(ctx, h.TenantID, spawnChild(parentID, 0, c.key))
			noErr(t, err)

			_, _, err = two.createV2(ctx, h.TenantID, []*v2Trigger{second})
			noErr(t, err)

			if first == nil {
				t.Fatal("the first request never ran")
			}

			if got := children(ctx, t, h.Pool, parentID); len(got) != 1 || got[0].String() != first.runID() {
				t.Errorf("parent %s has children %v, want the one the first request created, %s", parentID, got, first.runID())
			}

			if second.runID() != first.runID() {
				t.Errorf("the second request answered with run %s, want the first request's %s", second.runID(), first.runID())
			}
		})
	}
}

// TestBulkTriggerOfOneChildTwice: two items of one request spawn the same child. They are one
// child, and both items answer with it.
func TestBulkTriggerOfOneChildTwice(t *testing.T) {
	empty := ""

	bulk := func(ctx context.Context, a *AdminServiceImpl, tenantID, parentID uuid.UUID) []string {
		res, err := a.bulkTriggerWorkflowV2(ctx, &sqlcv1.Tenant{ID: tenantID}, &contracts.BulkTriggerWorkflowRequest{Workflows: []*v1contracts.TriggerWorkflowRequest{
			spawnChild(parentID, 0, &empty),
			spawnChild(parentID, 0, &empty),
		}})
		noErr(t, err)

		return res.WorkflowRunIds
	}

	t.Run("named by an empty key", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()

		h, parentID := parentOfKind(t, true)
		runs := bulk(ctx, &AdminServiceImpl{repov2: h.Repo}, h.TenantID, parentID)
		got := children(ctx, t, h.Pool, parentID)

		if len(got) != 1 {
			t.Fatalf("parent %s has children %v, want one", parentID, got)
		}

		if want := []string{got[0].String(), got[0].String()}; !slices.Equal(runs, want) {
			t.Errorf("the request answered with runs %v, want %v", runs, want)
		}
	})

	// The parent is not durable, so no guard refuses the request's own write: what the second
	// item's lookup found has to answer the first item too.
	t.Run("another request creates the child between the two lookups", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()

		h, parentID := parentOfKind(t, false)

		var other *v2Trigger

		one := &AdminServiceImpl{repov2: h.Repo}
		two := &AdminServiceImpl{repov2: &raceHook{Repository: h.Repo, afterLookup: func() {
			var err error

			other, err = one.newV2Trigger(ctx, h.TenantID, spawnChild(parentID, 0, &empty))
			noErr(t, err)

			_, _, err = one.createV2(ctx, h.TenantID, []*v2Trigger{other})
			noErr(t, err)
		}}}

		runs := bulk(ctx, two, h.TenantID, parentID)

		if other == nil {
			t.Fatal("the other request never ran")
		}

		if got := children(ctx, t, h.Pool, parentID); len(got) != 1 || got[0].String() != other.runID() {
			t.Errorf("parent %s has children %v, want the one the other request created, %s", parentID, got, other.runID())
		}

		if want := []string{other.runID(), other.runID()}; !slices.Equal(runs, want) {
			t.Errorf("the request answered with runs %v, want %v", runs, want)
		}
	})
}

// TestTriggerFromSupersededInvocation: the parent is assigned again, which starts a new
// invocation, after a request has read it. The request spawned for the invocation it read, so the
// database refuses it for that (V2D01) and the new invocation's log gets no child from it.
func TestTriggerFromSupersededInvocation(t *testing.T) {
	refusedForInvocation := func(t *testing.T, err error) {
		t.Helper()

		if !repov2.IsStaleInvocation(err) || repov2.IsDurableLogMoved(err) {
			t.Errorf("the spawn from the superseded invocation returned %v, want it refused for its invocation", err)
		}
	}

	t.Run("between the read and the write", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()

		h, parentID := parentOfKind(t, true)
		a := &AdminServiceImpl{repov2: h.Repo}

		trigger, err := a.newV2Trigger(ctx, h.TenantID, spawnChild(parentID, 0, nil))
		noErr(t, err)

		newInvocation(ctx, t, h.Pool, parentID)

		_, _, err = a.createV2(ctx, h.TenantID, []*v2Trigger{trigger})
		refusedForInvocation(t, err)

		if got := children(ctx, t, h.Pool, parentID); len(got) != 0 {
			t.Errorf("parent %s has children %v, want none", parentID, got)
		}
	})

	// The write is refused first because another child extended the log, and the new invocation
	// starts before the request reads the log's end again.
	t.Run("after the log moved", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()

		h, parentID := parentOfKind(t, true)

		var other *v2Trigger

		one := &AdminServiceImpl{repov2: h.Repo}
		two := &AdminServiceImpl{repov2: &raceHook{
			Repository: h.Repo,
			afterLookup: func() {
				var err error

				other, err = one.newV2Trigger(ctx, h.TenantID, spawnChild(parentID, 1, nil))
				noErr(t, err)

				_, _, err = one.createV2(ctx, h.TenantID, []*v2Trigger{other})
				noErr(t, err)
			},
			afterSpawn: func() { newInvocation(ctx, t, h.Pool, parentID) },
		}}

		trigger, err := two.newV2Trigger(ctx, h.TenantID, spawnChild(parentID, 0, nil))
		noErr(t, err)

		_, _, err = two.createV2(ctx, h.TenantID, []*v2Trigger{trigger})
		refusedForInvocation(t, err)

		if other == nil {
			t.Fatal("the other request never ran")
		}

		if got := children(ctx, t, h.Pool, parentID); len(got) != 1 || got[0].String() != other.runID() {
			t.Errorf("parent %s has children %v, want only the other request's, %s", parentID, got, other.runID())
		}
	})
}
