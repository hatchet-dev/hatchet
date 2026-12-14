//go:build !e2e && !load && !rampup && !integration

package admin

import (
	"context"
	"log"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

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

	l := zerolog.Nop()
	repo = repov2.NewRepository(pool, nil, &l)
	tenantID, parentID = uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	namespace := repov2.DefaultNamespace

	// placing a namespace is the scheduler's job
	_, err := sqlcv2.New().AssignNamespace(ctx, pool, sqlcv2.AssignNamespaceParams{TenantID: tenantID, Namespace: namespace})
	noErr(t, err)
	noErr(t, repo.Partitions().Refresh(ctx))

	put := func(name string, kind sqlcv2.V2TaskVersionKind) *repov2.TaskConfig {
		cfg, err := repo.Configs().PutTaskConfig(ctx, tenantID, namespace, repov2.PutTaskConfigOpts{
			Name:     name,
			Kind:     kind,
			Checksum: uuid.NewString(),
			Sticky:   sqlcv2.V2StickyStrategyNONE,
			TaskConfigOpts: repov2.TaskConfigOpts{
				ActionID:         "action:" + name,
				ScheduleTimeout:  5 * time.Minute,
				ExecutionTimeout: time.Minute,
			},
		})
		noErr(t, err)

		return cfg
	}

	parent := put("parent", sqlcv2.V2TaskVersionKindDURABLETASK)
	put("child", sqlcv2.V2TaskVersionKindTASK)

	_, err = repo.Views().CreateTasks(ctx, tenantID, namespace, nil, []repov2.CreateTaskOpts{{ID: parentID, Config: parent, Input: []byte(`{}`), RootTaskID: parentID}})
	noErr(t, err)
	noErr(t, v2test.Assign(ctx, pool, tenantID, parentID, uuid.New()))

	return repo, tenantID, parentID
}

// spawnFirstChild is a trigger request for the parent's child 0.
func spawnFirstChild(parentID uuid.UUID) *v1contracts.TriggerWorkflowRequest {
	parent, index := parentID.String(), int32(0)

	return &v1contracts.TriggerWorkflowRequest{Name: "child", Input: `{}`, ParentTaskRunExternalId: &parent, ChildIndex: &index}
}

func children(ctx context.Context, t *testing.T, parentID uuid.UUID) []uuid.UUID {
	t.Helper()

	var ids []uuid.UUID

	noErr(t, pool.QueryRow(ctx, `SELECT COALESCE(array_agg(id ORDER BY id), '{}') FROM v2_active_runs WHERE parent_task_id = $1`, parentID).Scan(&ids))

	return ids
}

// lookupHook runs after once, when the first FindChild has returned: the point at which another
// request's write lands between this request's lookup of the child and its own write.
type lookupHook struct {
	repov2.Repository
	after func()
}

func (r *lookupHook) Views() repov2.ViewController {
	return &lookupHookViews{ViewController: r.Repository.Views(), hook: r}
}

type lookupHookViews struct {
	repov2.ViewController
	hook *lookupHook
}

func (v *lookupHookViews) FindChild(ctx context.Context, tenantID, parentID uuid.UUID, spawnKey string) (uuid.UUID, bool, error) {
	id, found, err := v.ViewController.FindChild(ctx, tenantID, parentID, spawnKey)

	if after := v.hook.after; after != nil {
		v.hook.after = nil
		after()
	}

	return id, found, err
}

// TestConcurrentTriggersOfOneChild: two requests spawn the same child of a durable parent (an SDK
// repeats a trigger whose response was lost), and the first commits after the second has looked
// the child up. The parent must end up with one child, and both requests answer with it.
func TestConcurrentTriggersOfOneChild(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	repo, tenantID, parentID := durableParent(ctx, t)

	var first *v2Trigger

	one := &AdminServiceImpl{repov2: repo}
	two := &AdminServiceImpl{repov2: &lookupHook{Repository: repo, after: func() {
		var err error

		first, err = one.newV2Trigger(ctx, tenantID, spawnFirstChild(parentID))
		noErr(t, err)

		_, _, err = one.createV2(ctx, tenantID, []*v2Trigger{first})
		noErr(t, err)
	}}}

	second, err := two.newV2Trigger(ctx, tenantID, spawnFirstChild(parentID))
	noErr(t, err)

	_, _, err = two.createV2(ctx, tenantID, []*v2Trigger{second})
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
}

// TestTriggerFromSupersededInvocation: the parent is assigned again between a request's read of
// it and its write, which starts a new invocation. The request spawned for the invocation it read,
// so it is refused and the new invocation's log gets no child.
func TestTriggerFromSupersededInvocation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	repo, tenantID, parentID := durableParent(ctx, t)
	a := &AdminServiceImpl{repov2: repo}

	trigger, err := a.newV2Trigger(ctx, tenantID, spawnFirstChild(parentID))
	noErr(t, err)

	// what the scheduler does to the log row when it assigns a durable task
	_, err = pool.Exec(ctx, `UPDATE v2_durable_log_view SET invocation_count = invocation_count + 1 WHERE task_id = $1`, parentID)
	noErr(t, err)

	if _, _, err := a.createV2(ctx, tenantID, []*v2Trigger{trigger}); err == nil {
		t.Errorf("the spawn from the superseded invocation succeeded, want it refused")
	}

	if got := children(ctx, t, parentID); len(got) != 0 {
		t.Errorf("parent %s has children %v, want none", parentID, got)
	}
}
