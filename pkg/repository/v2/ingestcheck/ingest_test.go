//go:build !e2e && !load && !rampup && !integration

package ingestcheck

import (
	"context"
	"flag"
	"log"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hatchet-dev/hatchet/pkg/repository/v2/v2test"
)

var pool *pgxpool.Pool

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	flag.Parse()

	// every test runs with the transaction id check on; a benchmark measures without it
	benchmarking := flag.Lookup("test.bench").Value.String() != ""

	p, stop, err := v2test.Start(context.Background(), !benchmarking)

	if err != nil {
		log.Print(err)
		return 1
	}

	defer stop()

	pool = p

	if benchmarking {
		// take the disk out of the numbers: with every commit waiting for its flush, the flush is
		// most of each command and hides what the batch itself costs
		if _, err := pool.Exec(context.Background(), `ALTER SYSTEM SET synchronous_commit = off`); err != nil {
			log.Print(err)
			return 1
		}

		if _, err := pool.Exec(context.Background(), `SELECT pg_reload_conf()`); err != nil {
			log.Print(err)
			return 1
		}
	}

	return m.Run()
}

// newTenant is a fresh tenant: nothing in the log or the views belongs to it yet.
func newTenant(ctx context.Context, t *testing.T) (uuid.UUID, Driver) {
	t.Helper()

	tenantID := uuid.Must(uuid.NewV7())
	d, err := newViewControllerDriver(ctx, pool, tenantID)

	if err != nil {
		t.Fatalf("could not set up the driver: %v", err)
	}

	return tenantID, d
}

func noErr(t *testing.T, err error) {
	t.Helper()

	if err != nil {
		t.Fatalf("%v", err)
	}
}

// TestFlows: each command in turn, with the events and the view rows it must leave.
func TestFlows(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	t.Run("push_creates_task_from_trigger", func(t *testing.T) {
		tenantID, d := newTenant(ctx, t)

		noErr(t, d.RegisterTask(ctx, TaskDef{Name: "plain", Priority: 3, EventKey: "order.created"}))
		noErr(t, d.RegisterTask(ctx, TaskDef{Name: "untriggered", Priority: 1}))

		pushed, err := d.PushEvent(ctx, "order.created", []byte(`{"order":1}`), []byte(`{"source":"flow"}`))
		noErr(t, err)

		if len(pushed.Tasks) != 1 {
			t.Fatalf("the push created %d tasks, want 1: only plain has the key", len(pushed.Tasks))
		}

		task := pushed.Tasks[0]

		expectLog(ctx, t, tenantID, pushed.EventID, "user event",
			ev{"USER_EVENT_RECEIVED", map[string]any{"namespace": namespace, "key": "order.created"}})

		created := expectLog(ctx, t, tenantID, task, "task",
			ev{"TASK_CREATED", map[string]any{
				"namespace": namespace,
				"action_id": "action:plain",
				"priority":  3,
				"trigger":   map[string]any{"event_id": pushed.EventID},
			}})

		expectRow(ctx, t, "v2_active_runs", "id = $1", row{
			"status":              "QUEUED",
			"display_name":        "plain",
			"action_id":           "action:plain",
			"priority":            3,
			"triggering_event_id": pushed.EventID,
			"parent_task_id":      null,
			"additional_metadata": map[string]any{"source": "flow"},
			"started_at":          null,
			"created_event_id":    created[0].ID,
			"last_event_id":       created[0].ID,
		}, task)

		expectRow(ctx, t, "v2_durable_task", "task_id = $1", nil, task)
	})
}

// TestWaitConditionPointer: a wait condition's log pointer is the parent's DURABLE_ENTRY_CREATED,
// the event that created it, on the parent's own topic.
func TestWaitConditionPointer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	tenantID, d := newTenant(ctx, t)

	noErr(t, d.RegisterTask(ctx, TaskDef{Name: "parent", Durable: true, EventKey: "k"}))
	noErr(t, d.RegisterTask(ctx, TaskDef{Name: "child"}))

	pushed, err := d.PushEvent(ctx, "k", []byte(`{}`), nil)
	noErr(t, err)
	parent := pushed.Tasks[0]
	noErr(t, d.Assign(ctx, parent))
	noErr(t, d.Start(ctx, parent))

	spawned, err := d.Spawn(ctx, parent, "child", []byte(`{}`))
	noErr(t, err)

	parentLog := expectLog(ctx, t, tenantID, parent, "parent",
		ev{kind: "TASK_CREATED"},
		ev{kind: "TASK_STARTED"},
		ev{kind: "DURABLE_ENTRY_CREATED"})

	expectRow(ctx, t, "v2_wait_condition", "task_id = $1", row{
		"wait_for_task_id": spawned.TaskID,
		"last_event_id":    parentLog[2].ID,
	}, parent)
}

// TestTaskCreatedHeader: a spawned child's TASK_CREATED carries every value its active row holds
// from the spawn, so that the row can be rebuilt from the log.
func TestTaskCreatedHeader(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	tenantID, d := newTenant(ctx, t)

	noErr(t, d.RegisterTask(ctx, TaskDef{Name: "parent", Durable: true, EventKey: "k"}))
	noErr(t, d.RegisterTask(ctx, TaskDef{Name: "child"}))

	pushed, err := d.PushEvent(ctx, "k", []byte(`{}`), nil)
	noErr(t, err)
	parent := pushed.Tasks[0]
	noErr(t, d.Assign(ctx, parent))
	noErr(t, d.Start(ctx, parent))

	spawned, err := d.Spawn(ctx, parent, "child", []byte(`{}`))
	noErr(t, err)
	child := spawned.TaskID

	// what the driver's spawn passed (driver_test.go: Spawn)
	metadata := map[string]any{"spawned_by": parent}

	expectRow(ctx, t, "v2_active_runs", "id = $1", row{
		"additional_metadata": metadata,
		"child_index":         0,
		"child_key":           "child-0",
		"root_task_id":        child,
	}, child)

	expectLog(ctx, t, tenantID, child, "child",
		ev{"TASK_CREATED", map[string]any{
			"additional_metadata": metadata,
			"child_index":         0,
			"child_key":           "child-0",
			"root_task_id":        child,
		}})
}
