//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"context"
	"log"
	"os"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/internal/services/admin/contracts"
	v1contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/pkg/auth/authz"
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

func noErr(t *testing.T, err error) {
	t.Helper()

	if err != nil {
		t.Fatal(err)
	}
}

// durableParent is a fresh tenant with a durable task "parent", assigned to a worker as the
// scheduler leaves it, and a definition "child" for it to spawn.
func durableParent(ctx context.Context, t *testing.T) (repo repov2.Repository, tenantID, parentID uuid.UUID) {
	t.Helper()

	return parentOfKind(ctx, t, true)
}

func parentOfKind(ctx context.Context, t *testing.T, durable bool) (repo repov2.Repository, tenantID, parentID uuid.UUID) {
	t.Helper()

	l := zerolog.Nop()
	repo = repov2.NewRepository(pool, pool, 30*24*time.Hour, nil, &l)

	tenantID, parentID = uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	namespace := repov2.DefaultNamespace

	// placing a namespace is the scheduler's job
	_, err := sqlcv2.New().AssignNamespace(ctx, pool, sqlcv2.AssignNamespaceParams{TenantID: tenantID, Namespace: namespace})
	noErr(t, err)
	noErr(t, repo.Partitions().Refresh(ctx))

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
		noErr(t, err)

		return cfg
	}

	parent := put("parent", durable)
	put("child", false)

	_, err = repo.Views().CreateTasks(ctx, tenantID, namespace, nil, []repov2.CreateTaskOpts{{ID: parentID, Config: parent, Input: []byte(`{}`), RootTaskID: parentID}})
	noErr(t, err)
	noErr(t, v2test.Assign(ctx, pool, tenantID, parentID, uuid.New()))

	return repo, tenantID, parentID
}

// spawnChild is a trigger request for the parent's child at an index, with a key when one is given.
func spawnChild(parentID uuid.UUID, index int32, key *string) *v1contracts.TriggerWorkflowRequest {
	parent := parentID.String()

	return &v1contracts.TriggerWorkflowRequest{Name: "child", Input: `{}`, ParentTaskRunExternalId: &parent, ChildIndex: &index, ChildKey: key}
}

func children(ctx context.Context, t *testing.T, parentID uuid.UUID) []uuid.UUID {
	t.Helper()

	var ids []uuid.UUID

	noErr(t, pool.QueryRow(ctx, `SELECT COALESCE(array_agg(id ORDER BY id), '{}') FROM v2_active_runs WHERE parent_task_id = $1`, parentID).Scan(&ids))

	return ids
}

// newInvocation is what the scheduler does to a durable task's log row when it assigns the task
// again.
func newInvocation(ctx context.Context, t *testing.T, parentID uuid.UUID) {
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

			repo, tenantID, parentID := durableParent(ctx, t)

			endParent := func() {
				_, err := repo.Views().FinalizeTask(ctx, tenantID, repov2.DefaultNamespace, repov2.FinalizeTaskOpts{TaskID: parentID, Status: repov2.TaskFinalStatusCompleted, IsDurable: true})
				noErr(t, err)
			}

			var first *workflowTrigger

			one := &WorkflowService{repo: repo}
			hook := &raceHook{Repository: repo, afterLookup: func() {
				var err error

				first, err = one.newTrigger(ctx, tenantID, spawnChild(parentID, 0, c.key))
				noErr(t, err)

				_, _, err = one.createRuns(ctx, tenantID, []*workflowTrigger{first})
				noErr(t, err)

				if c.parentEnds {
					endParent()
				}
			}}

			if c.parentEndsAfterRefusal {
				hook.afterSpawn = endParent
			}

			two := &WorkflowService{repo: hook}

			second, err := two.newTrigger(ctx, tenantID, spawnChild(parentID, 0, c.key))
			noErr(t, err)

			_, _, err = two.createRuns(ctx, tenantID, []*workflowTrigger{second})
			noErr(t, err)

			if first == nil {
				t.Fatal("the first request never ran")
			}

			if got := children(ctx, t, parentID); len(got) != 1 || got[0].String() != first.runID() {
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

	bulk := func(ctx context.Context, a *WorkflowService, tenantID, parentID uuid.UUID) []string {
		res, err := a.BulkTriggerWorkflow(ctx, tenantID, &contracts.BulkTriggerWorkflowRequest{Workflows: []*v1contracts.TriggerWorkflowRequest{
			spawnChild(parentID, 0, &empty),
			spawnChild(parentID, 0, &empty),
		}})
		noErr(t, err)

		return res.WorkflowRunIds
	}

	t.Run("named by an empty key", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()

		repo, tenantID, parentID := durableParent(ctx, t)
		runs := bulk(ctx, &WorkflowService{repo: repo}, tenantID, parentID)
		got := children(ctx, t, parentID)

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

		repo, tenantID, parentID := parentOfKind(ctx, t, false)

		var other *workflowTrigger

		one := &WorkflowService{repo: repo}
		two := &WorkflowService{repo: &raceHook{Repository: repo, afterLookup: func() {
			var err error

			other, err = one.newTrigger(ctx, tenantID, spawnChild(parentID, 0, &empty))
			noErr(t, err)

			_, _, err = one.createRuns(ctx, tenantID, []*workflowTrigger{other})
			noErr(t, err)
		}}}

		runs := bulk(ctx, two, tenantID, parentID)

		if other == nil {
			t.Fatal("the other request never ran")
		}

		if got := children(ctx, t, parentID); len(got) != 1 || got[0].String() != other.runID() {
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

		repo, tenantID, parentID := durableParent(ctx, t)
		a := &WorkflowService{repo: repo}

		trigger, err := a.newTrigger(ctx, tenantID, spawnChild(parentID, 0, nil))
		noErr(t, err)

		newInvocation(ctx, t, parentID)

		_, _, err = a.createRuns(ctx, tenantID, []*workflowTrigger{trigger})
		refusedForInvocation(t, err)

		if got := children(ctx, t, parentID); len(got) != 0 {
			t.Errorf("parent %s has children %v, want none", parentID, got)
		}
	})

	// The write is refused first because another child extended the log, and the new invocation
	// starts before the request reads the log's end again.
	t.Run("after the log moved", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()

		repo, tenantID, parentID := durableParent(ctx, t)

		var other *workflowTrigger

		one := &WorkflowService{repo: repo}
		two := &WorkflowService{repo: &raceHook{
			Repository: repo,
			afterLookup: func() {
				var err error

				other, err = one.newTrigger(ctx, tenantID, spawnChild(parentID, 1, nil))
				noErr(t, err)

				_, _, err = one.createRuns(ctx, tenantID, []*workflowTrigger{other})
				noErr(t, err)
			},
			afterSpawn: func() { newInvocation(ctx, t, parentID) },
		}}

		trigger, err := two.newTrigger(ctx, tenantID, spawnChild(parentID, 0, nil))
		noErr(t, err)

		_, _, err = two.createRuns(ctx, tenantID, []*workflowTrigger{trigger})
		refusedForInvocation(t, err)

		if other == nil {
			t.Fatal("the other request never ran")
		}

		if got := children(ctx, t, parentID); len(got) != 1 || got[0].String() != other.runID() {
			t.Errorf("parent %s has children %v, want only the other request's, %s", parentID, got, other.runID())
		}
	})
}

// TestBulkTriggerRefusedByItsParentCreatesNothing: the request's plain run is written after the
// child of its durable parent, whose spawn can be refused, so the refusal leaves no run behind.
func TestBulkTriggerRefusedByItsParentCreatesNothing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	repo, tenantID, parentID := durableParent(ctx, t)
	a := &WorkflowService{repo: repo}

	var triggers []*workflowTrigger

	for _, req := range []*v1contracts.TriggerWorkflowRequest{{Name: "child", Input: `{}`}, spawnChild(parentID, 0, nil)} {
		trigger, err := a.newTrigger(ctx, tenantID, req)
		noErr(t, err)

		triggers = append(triggers, trigger)
	}

	newInvocation(ctx, t, parentID)

	if _, _, err := a.createRuns(ctx, tenantID, triggers); !repov2.IsStaleInvocation(err) {
		t.Fatalf("the request returned %v, want its spawn refused for the superseded invocation", err)
	}

	var runs int

	noErr(t, pool.QueryRow(ctx, `SELECT count(*) FROM v2_active_runs WHERE tenant_id = $1 AND id <> $2`, tenantID, parentID).Scan(&runs))

	if runs != 0 {
		t.Errorf("the refused request created %d runs, want none", runs)
	}
}

func TestSandboxTriggersOnlyWorkflowsWithRequiresAuth(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	l := zerolog.Nop()
	repo := repov2.NewRepository(pool, pool, 30*24*time.Hour, nil, &l)
	tenantID := uuid.Must(uuid.NewV7())

	for name, requiresAuth := range map[string]bool{"guarded": true, "open": false} {
		_, err := repo.Configs().PutTaskConfig(ctx, tenantID, repov2.DefaultNamespace, repov2.PutTaskConfigOpts{
			Name:            name,
			Checksum:        uuid.NewString(),
			DefaultPriority: 1,
			RequiresAuth:    requiresAuth,
			Sticky:          sqlcv2.V2StickyStrategyNONE,
			TaskConfigOpts:  repov2.TaskConfigOpts{ActionID: "action:" + name, ScheduleTimeout: 5 * time.Minute, ExecutionTimeout: time.Minute},
		})
		noErr(t, err)
	}

	sandbox := authz.WithPrincipal(ctx, authz.TokenPrincipal{
		Kind:     authz.RunToken,
		TenantID: &tenantID,
		Run:      &authz.RunContext{Workflows: []string{"*"}},
	})

	workflows := NewWorkflowService(nil, repo)
	admin := NewAdminService(nil, repo)

	for rpc, trigger := range map[string]func(ctx context.Context, name string) error{
		"TriggerWorkflow": func(ctx context.Context, name string) error {
			_, err := workflows.TriggerWorkflow(ctx, tenantID, &v1contracts.TriggerWorkflowRequest{Name: name, Input: `{}`})
			return err
		},
		"BulkTriggerWorkflow": func(ctx context.Context, name string) error {
			_, err := workflows.BulkTriggerWorkflow(ctx, tenantID, &contracts.BulkTriggerWorkflowRequest{Workflows: []*v1contracts.TriggerWorkflowRequest{{Name: name, Input: `{}`}}})
			return err
		},
		"TriggerWorkflowRun": func(ctx context.Context, name string) error {
			_, err := admin.TriggerWorkflowRun(ctx, tenantID, &v1contracts.TriggerWorkflowRunRequest{WorkflowName: name, Input: []byte(`{}`)})
			return err
		},
	} {
		t.Run(rpc, func(t *testing.T) {
			noErr(t, trigger(sandbox, "guarded"))
			noErr(t, trigger(ctx, "open"))

			if err := trigger(sandbox, "open"); connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Errorf("a sandbox triggering a workflow without requires_auth returned %v, want permission denied", err)
			}

			if err := trigger(sandbox, "missing"); connect.CodeOf(err) != connect.CodeNotFound {
				t.Errorf("a sandbox triggering an unregistered workflow returned %v, want not found", err)
			}
		})
	}
}
