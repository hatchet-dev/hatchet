//go:build !e2e && !load && !rampup && !integration

package ingestcheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	v2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

var pool *pgxpool.Pool

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	ctx := context.Background()

	container, err := postgres.Run(ctx,
		"postgres:15.6",
		postgres.WithDatabase("hatchet"),
		postgres.WithUsername("hatchet"),
		postgres.WithPassword("hatchet"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(60*time.Second),
		),
	)

	if err != nil {
		log.Printf("could not start Postgres: %v", err)
		return 1
	}

	defer container.Terminate(ctx) // nolint: errcheck

	url, err := container.ConnectionString(ctx, "sslmode=disable")

	if err != nil {
		log.Printf("could not read the connection string: %v", err)
		return 1
	}

	if err := loadSchema(ctx, url); err != nil {
		log.Printf("could not load the v2 schema: %v", err)
		return 1
	}

	config, err := pgxpool.ParseConfig(url)

	if err != nil {
		log.Print(err)
		return 1
	}

	config.MaxConns = 64
	// the engine's v2 pool settings (pkg/config/loader: V2StatementTimeout, V2IdleInTransactionTimeout)
	config.ConnConfig.RuntimeParams["statement_timeout"] = "5000"
	config.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = "10000"
	config.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET TIME ZONE 'UTC'")
		return err
	}

	if pool, err = pgxpool.NewWithConfig(ctx, config); err != nil {
		log.Print(err)
		return 1
	}

	defer pool.Close()

	return m.Run()
}

// loadSchema does what `go run ./hack/v2-schema` does on an empty database: load sql/schema/v2.sql,
// create the 64 log partitions and the finalized view's daily partitions around today.
func loadSchema(ctx context.Context, url string) error {
	_, file, _, _ := runtime.Caller(0)

	schema, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "..", "..", "sql", "schema", "v2.sql"))

	if err != nil {
		return err
	}

	conn, err := pgx.Connect(ctx, url)

	if err != nil {
		return err
	}

	defer conn.Close(ctx)

	if _, err := conn.Exec(ctx, string(schema)); err != nil {
		return err
	}

	if _, err := conn.Exec(ctx, `SELECT v2_create_partition(p::smallint) FROM generate_series(0, 63) p`); err != nil {
		return err
	}

	for d := -1; d <= 2; d++ {
		day := time.Now().UTC().AddDate(0, 0, d).Format("2006-01-02")

		if _, err := conn.Exec(ctx, `SELECT create_v2_uuid7_range_partition('v2_finalized_runs', $1::date)`, day); err != nil {
			return err
		}
	}

	return nil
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
			"priority":            "3",
			"triggering_event_id": pushed.EventID.String(),
			"parent_task_id":      null,
			"started_at":          null,
			"created_event_id":    id(created[0]),
			"last_event_id":       id(created[0]),
		}, task)
	})

	t.Run("start_then_complete", func(t *testing.T) {
		tenantID, d := newTenant(ctx, t)

		noErr(t, d.RegisterTask(ctx, TaskDef{Name: "plain", EventKey: "k"}))
		pushed, err := d.PushEvent(ctx, "k", []byte(`{}`), nil)
		noErr(t, err)
		task := pushed.Tasks[0]

		noErr(t, d.Start(ctx, task))

		started := expectLog(ctx, t, tenantID, task, "task", ev{kind: "TASK_CREATED"}, ev{kind: "TASK_STARTED"})

		expectRow(ctx, t, "v2_active_runs", "id = $1", row{
			"status":        "RUNNING",
			"started_at":    set,
			"last_event_id": id(started[1]),
		}, task)

		s, err := d.Complete(ctx, task, []byte(`{"ok":true}`))
		noErr(t, err)

		if s != nil {
			t.Errorf("completing task %s returned satisfied entry %+v; it has no waiter", task, s)
		}

		done := expectLog(ctx, t, tenantID, task, "task",
			ev{kind: "TASK_CREATED"},
			ev{kind: "TASK_STARTED"},
			ev{"TASK_COMPLETED", map[string]any{"reason": "worker_report"}})

		expectRow(ctx, t, "v2_active_runs", "id = $1", nil, task)
		expectRow(ctx, t, "v2_finalized_runs", "id = $1", row{
			"status":             "COMPLETED",
			"display_name":       "plain",
			"started_at":         set,
			"error_message":      null,
			"created_event_id":   id(done[0]),
			"finalized_event_id": id(done[2]),
			"last_event_id":      id(done[2]),
		}, task)
	})

	t.Run("start_then_fail", func(t *testing.T) {
		tenantID, d := newTenant(ctx, t)

		noErr(t, d.RegisterTask(ctx, TaskDef{Name: "plain", EventKey: "k"}))
		pushed, err := d.PushEvent(ctx, "k", []byte(`{}`), nil)
		noErr(t, err)
		task := pushed.Tasks[0]

		noErr(t, d.Start(ctx, task))
		_, err = d.Fail(ctx, task, "boom")
		noErr(t, err)

		done := expectLog(ctx, t, tenantID, task, "task",
			ev{kind: "TASK_CREATED"},
			ev{kind: "TASK_STARTED"},
			ev{"TASK_FAILED", map[string]any{"error": "boom"}})

		expectRow(ctx, t, "v2_active_runs", "id = $1", nil, task)
		expectRow(ctx, t, "v2_finalized_runs", "id = $1", row{
			"status":             "FAILED",
			"error_message":      "boom",
			"finalized_event_id": id(done[2]),
			"last_event_id":      id(done[2]),
		}, task)
	})

	t.Run("durable_spawn_child_satisfies_parent", func(t *testing.T) {
		tenantID, d := newTenant(ctx, t)

		noErr(t, d.RegisterTask(ctx, TaskDef{Name: "parent", Durable: true, EventKey: "k"}))
		noErr(t, d.RegisterTask(ctx, TaskDef{Name: "child"}))

		pushed, err := d.PushEvent(ctx, "k", []byte(`{}`), nil)
		noErr(t, err)
		parent := pushed.Tasks[0]
		noErr(t, d.Start(ctx, parent))

		spawned, err := d.Spawn(ctx, parent, "child", []byte(`{"n":1}`))
		noErr(t, err)
		child := spawned.TaskID

		if spawned.NodeID != 1 {
			t.Errorf("the first spawn of parent %s got node %d, want 1", parent, spawned.NodeID)
		}

		// after the spawn: the parent's entry, the child queued, and the parent waiting on it
		parentLog := expectLog(ctx, t, tenantID, parent, "parent",
			ev{kind: "TASK_CREATED"},
			ev{kind: "TASK_STARTED"},
			ev{"DURABLE_ENTRY_CREATED", map[string]any{"node_id": 1, "kind": "RUN", "task_id": child}})

		expectLog(ctx, t, tenantID, child, "child",
			ev{"TASK_CREATED", map[string]any{
				"action_id":      "action:child",
				"parent_task_id": parent,
				"waiter":         map[string]any{"task_id": parent, "node_id": 1},
			}})

		expectRow(ctx, t, "v2_active_runs", "id = $1", row{
			"status":         "QUEUED",
			"display_name":   "child",
			"parent_task_id": parent.String(),
		}, child)

		expectRow(ctx, t, "v2_durable_log_view", "task_id = $1", row{
			"latest_node_id":         "1",
			"latest_satisfied_order": "0",
			"last_event_id":          id(parentLog[2]),
		}, parent)

		expectRow(ctx, t, "v2_wait_condition", "task_id = $1", row{
			"durable_node_id":   "1",
			"kind":              "TASK_COMPLETION",
			"wait_for_task_id":  child.String(),
			"readable_data_key": "child",
		}, parent)

		// the child finishes: its end satisfies the parent's entry 1
		noErr(t, d.Start(ctx, child))
		satisfied, err := d.Complete(ctx, child, []byte(`{"child":"done"}`))
		noErr(t, err)

		if want := (Satisfied{ParentID: parent, NodeID: 1, Order: 1}); satisfied == nil || *satisfied != want {
			t.Errorf("completing child %s returned satisfied entry %+v, want %+v", child, satisfied, want)
		}

		expectLog(ctx, t, tenantID, child, "child",
			ev{kind: "TASK_CREATED"},
			ev{kind: "TASK_STARTED"},
			ev{"TASK_COMPLETED", map[string]any{"satisfied_waiter": map[string]any{"task_id": parent, "node_id": 1}}})

		parentLog = expectLog(ctx, t, tenantID, parent, "parent",
			ev{kind: "TASK_CREATED"},
			ev{kind: "TASK_STARTED"},
			ev{kind: "DURABLE_ENTRY_CREATED"},
			ev{"DURABLE_ENTRY_SATISFIED", map[string]any{"node_id": 1, "task_id": child, "status": "COMPLETED"}})

		expectRow(ctx, t, "v2_finalized_runs", "id = $1", row{"status": "COMPLETED", "parent_task_id": parent.String()}, child)
		expectRow(ctx, t, "v2_active_runs", "id = $1", row{"status": "RUNNING"}, parent)
		expectRow(ctx, t, "v2_durable_log_view", "task_id = $1", row{
			"latest_node_id":         "1",
			"latest_satisfied_order": "1",
			"last_event_id":          id(parentLog[3]),
		}, parent)
		expectRow(ctx, t, "v2_wait_condition", "task_id = $1", nil, parent)

		// the parent finishes: its durable log row goes with it
		_, err = d.Complete(ctx, parent, []byte(`{}`))
		noErr(t, err)

		parentLog = expectLog(ctx, t, tenantID, parent, "parent",
			ev{kind: "TASK_CREATED"},
			ev{kind: "TASK_STARTED"},
			ev{kind: "DURABLE_ENTRY_CREATED"},
			ev{kind: "DURABLE_ENTRY_SATISFIED"},
			ev{kind: "TASK_COMPLETED"})

		expectRow(ctx, t, "v2_finalized_runs", "id = $1", row{"status": "COMPLETED", "finalized_event_id": id(parentLog[4])}, parent)
		expectRow(ctx, t, "v2_durable_log_view", "task_id = $1", nil, parent)
	})
}

// TestLateChild: a durable parent finalizes while its child is still running; the child finishes
// afterwards, carrying the waiter its assignment named, as the dispatcher does. The parent's log
// must end at its own final event.
func TestLateChild(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	tenantID, d := newTenant(ctx, t)

	noErr(t, d.RegisterTask(ctx, TaskDef{Name: "parent", Durable: true, EventKey: "k"}))
	noErr(t, d.RegisterTask(ctx, TaskDef{Name: "child"}))

	pushed, err := d.PushEvent(ctx, "k", []byte(`{}`), nil)
	noErr(t, err)
	parent := pushed.Tasks[0]
	noErr(t, d.Start(ctx, parent))

	spawned, err := d.Spawn(ctx, parent, "child", []byte(`{}`))
	noErr(t, err)
	child := spawned.TaskID
	noErr(t, d.Start(ctx, child))

	_, err = d.Complete(ctx, parent, []byte(`{}`))
	noErr(t, err)

	if _, err := d.Spawn(ctx, parent, "child", []byte(`{}`)); !errors.Is(err, ErrNotActive) {
		t.Errorf("a spawn on finalized parent %s returned %v, want ErrNotActive", parent, err)
	}

	satisfied, err := d.Complete(ctx, child, []byte(`{}`))
	noErr(t, err)

	if satisfied != nil {
		t.Errorf("the child %s finishing after its parent %s returned satisfied entry %+v, want none", child, parent, satisfied)
	}

	expectRow(ctx, t, "v2_finalized_runs", "id = $1", row{"status": "COMPLETED"}, child)
	expectRow(ctx, t, "v2_finalized_runs", "id = $1", row{"status": "COMPLETED"}, parent)
	expectRow(ctx, t, "v2_durable_log_view", "task_id = $1", nil, parent)

	expectLog(ctx, t, tenantID, parent, "parent",
		ev{kind: "TASK_CREATED"},
		ev{kind: "TASK_STARTED"},
		ev{kind: "DURABLE_ENTRY_CREATED"},
		ev{kind: "TASK_COMPLETED"})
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
	noErr(t, d.Start(ctx, parent))

	spawned, err := d.Spawn(ctx, parent, "child", []byte(`{}`))
	noErr(t, err)

	parentLog := expectLog(ctx, t, tenantID, parent, "parent",
		ev{kind: "TASK_CREATED"},
		ev{kind: "TASK_STARTED"},
		ev{kind: "DURABLE_ENTRY_CREATED"})

	expectRow(ctx, t, "v2_wait_condition", "task_id = $1", row{
		"wait_for_task_id": spawned.TaskID.String(),
		"last_event_id":    id(parentLog[2]),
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
	noErr(t, d.Start(ctx, parent))

	spawned, err := d.Spawn(ctx, parent, "child", []byte(`{}`))
	noErr(t, err)
	child := spawned.TaskID

	// what the driver's spawn passed (driver_test.go: Spawn)
	metadata := fmt.Sprintf(`{"spawned_by":%q}`, parent)

	expectRow(ctx, t, "v2_active_runs", "id = $1", row{
		"additional_metadata": metadata,
		"child_index":         "0",
		"child_key":           "child-0",
		"root_task_id":        child.String(),
	}, child)

	expectLog(ctx, t, tenantID, child, "child",
		ev{"TASK_CREATED", map[string]any{
			"additional_metadata": map[string]any{"spawned_by": parent},
			"child_index":         0,
			"child_key":           "child-0",
			"root_task_id":        child,
		}})
}

func envInt(t *testing.T, name string, def int64) int64 {
	s := os.Getenv(name)

	if s == "" {
		return def
	}

	v, err := strconv.ParseInt(s, 10, 64)

	if err != nil {
		t.Fatalf("%s=%q is not an integer", name, s)
	}

	return v
}

// record is what the commands of the concurrency run answered.
type record struct {
	mu sync.Mutex
	// spawns: parent -> node -> child
	spawns map[uuid.UUID]map[int64]uuid.UUID
	// orders: parent -> node -> the satisfied order the child's finish returned
	orders map[uuid.UUID]map[int64]int64
	// finalized: tasks for which a Complete or Fail returned success
	finalized map[uuid.UUID]bool
	// twice: satisfied entries returned by more than one finish
	twice []string
}

func (r *record) spawned(parent uuid.UUID, s Spawned) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.spawns[parent] == nil {
		r.spawns[parent] = map[int64]uuid.UUID{}
	}

	r.spawns[parent][s.NodeID] = s.TaskID
}

func (r *record) finished(task uuid.UUID, s *Satisfied) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.finalized[task] = true

	if s == nil {
		return
	}

	if r.orders[s.ParentID] == nil {
		r.orders[s.ParentID] = map[int64]int64{}
	}

	if prev, ok := r.orders[s.ParentID][s.NodeID]; ok {
		r.twice = append(r.twice, fmt.Sprintf("parent %s node %d returned order %d and then %d", s.ParentID, s.NodeID, prev, s.Order))
	}

	r.orders[s.ParentID][s.NodeID] = s.Order
}

// TestConcurrency races commands over many durable parents: siblings finalizing together,
// duplicate starts, double finalizes, and (on half of the parents) a spawn and the children's
// finishes racing the parent's own finalize. Some parents are left running with a child that never
// finishes, so the durable log rows and wait conditions are still there to compare. Once every
// command has returned it checks the log and the views.
func TestConcurrency(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	seed := envInt(t, "INGEST_CHECK_SEED", time.Now().UnixNano())
	parents := int(envInt(t, "INGEST_CHECK_PARENTS", 120))
	parallel := int(envInt(t, "INGEST_CHECK_PARALLEL", 24))

	t.Logf("seed %d (rerun with INGEST_CHECK_SEED=%d), %d parents, %d at a time", seed, seed, parents, parallel)

	tenantID, d := newTenant(ctx, t)

	noErr(t, d.RegisterTask(ctx, TaskDef{Name: "parent", Durable: true, EventKey: "parent"}))
	noErr(t, d.RegisterTask(ctx, TaskDef{Name: "child"}))

	rec := &record{
		spawns:    map[uuid.UUID]map[int64]uuid.UUID{},
		orders:    map[uuid.UUID]map[int64]int64{},
		finalized: map[uuid.UUID]bool{},
	}

	sem := make(chan struct{}, parallel)

	var wg sync.WaitGroup

	for i := 0; i < parents; i++ {
		wg.Add(1)
		sem <- struct{}{}

		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()

			if err := runParent(ctx, d, rand.New(rand.NewSource(seed+int64(i))), i, rec); err != nil {
				t.Errorf("parent run %d: %v", i, err)
			}
		}(i)
	}

	wg.Wait()

	if t.Failed() {
		t.FailNow()
	}

	events, err := readEvents(ctx, pool, tenantID)
	noErr(t, err)
	topics := byTopic(events)

	t.Logf("%d events on %d topics", len(events), len(topics))

	t.Run("final_event_is_last", func(t *testing.T) { checkFinalIsLast(t, topics) })
	t.Run("satisfied_order", func(t *testing.T) { checkSatisfiedOrder(ctx, t, topics, rec) })
	t.Run("finalize_result", func(t *testing.T) { checkFinalizeResult(ctx, t, tenantID, rec) })
}

// runParent creates a durable parent, spawns and starts its children, then fires the racing
// commands together.
func runParent(ctx context.Context, d Driver, rng *rand.Rand, i int, rec *record) error {
	pushed, err := d.PushEvent(ctx, "parent", []byte(fmt.Sprintf(`{"run":%d}`, i)), nil)

	if err != nil {
		return err
	}

	parent := pushed.Tasks[0]

	if err := d.Start(ctx, parent); err != nil {
		return err
	}

	var children []uuid.UUID

	for n := 2 + rng.Intn(7); len(children) < n; {
		s, err := d.Spawn(ctx, parent, "child", []byte(fmt.Sprintf(`{"child":%d}`, len(children))))

		if err != nil {
			return fmt.Errorf("spawn on parent %s: %w", parent, err)
		}

		rec.spawned(parent, s)
		children = append(children, s.TaskID)

		if rng.Intn(5) > 0 {
			if err := d.Start(ctx, s.TaskID); err != nil {
				return err
			}
		}
	}

	var (
		ops    []func() error
		mu     sync.Mutex
		late   []uuid.UUID
		racing = rng.Intn(2) == 0
		// left running: the parent and its first child never finish
		running = !racing && rng.Intn(3) == 0
	)

	finish := func(task uuid.UUID, fail bool) func() error {
		return func() error {
			var (
				s   *Satisfied
				err error
			)

			if fail {
				s, err = d.Fail(ctx, task, "failed")
			} else {
				s, err = d.Complete(ctx, task, []byte(`{"out":1}`))
			}

			if errors.Is(err, ErrNotActive) {
				return nil
			}

			if err != nil {
				return fmt.Errorf("finalize %s: %w", task, err)
			}

			rec.finished(task, s)

			return nil
		}
	}

	for j, child := range children {
		if running && j == 0 {
			continue
		}

		fail := rng.Intn(4) == 0
		ops = append(ops, finish(child, fail))

		if rng.Intn(3) == 0 {
			ops = append(ops, finish(child, !fail))
		}

		if rng.Intn(3) == 0 {
			child := child
			// a duplicate start racing the finish: refused once the task is final, which the
			// dispatcher drops (server.go: start)
			ops = append(ops, func() error {
				if err := d.Start(ctx, child); err != nil && !errors.Is(err, ErrNotActive) {
					return err
				}

				return nil
			})
		}
	}

	if racing {
		ops = append(ops, finish(parent, false))
		ops = append(ops, func() error {
			s, err := d.Spawn(ctx, parent, "child", []byte(`{"late":true}`))

			if errors.Is(err, ErrNotActive) {
				return nil
			}

			if err != nil {
				return fmt.Errorf("spawn racing the finalize of parent %s: %w", parent, err)
			}

			rec.spawned(parent, s)

			mu.Lock()
			late = append(late, s.TaskID)
			mu.Unlock()

			return nil
		})
	}

	rng.Shuffle(len(ops), func(a, b int) { ops[a], ops[b] = ops[b], ops[a] })

	start := make(chan struct{})
	errorsC := make(chan error, len(ops))

	var wg sync.WaitGroup

	for _, op := range ops {
		wg.Add(1)

		go func(op func() error) {
			defer wg.Done()
			<-start

			if err := op(); err != nil {
				errorsC <- err
			}
		}(op)
	}

	close(start)
	wg.Wait()
	close(errorsC)

	if err, ok := <-errorsC; ok {
		return err
	}

	if !racing && !running {
		if err := finish(parent, false)(); err != nil {
			return err
		}
	}

	// a child spawned in the race finishes afterwards, whether or not its parent is final by then
	for _, child := range late {
		if err := d.Start(ctx, child); err != nil {
			return err
		}

		if err := finish(child, false)(); err != nil {
			return err
		}
	}

	return nil
}

// checkFinalIsLast: a task's final lifecycle event is the last event of its topic, and there is
// one of them.
func checkFinalIsLast(t *testing.T, topics map[uuid.UUID][]event) {
	r := newReport(t, "final_event_is_last")

	for topic, evs := range topics {
		var finals []event

		for _, e := range evs {
			if isFinal(e.Kind) {
				finals = append(finals, e)
			}
		}

		if len(finals) == 0 {
			continue
		}

		if len(finals) > 1 {
			r.fail("topic %s has %d final lifecycle events %s; topic events %s", topic, len(finals), describe(finals), describe(evs))
		}

		var after []event

		for _, e := range evs {
			if e.ID > finals[0].ID {
				after = append(after, e)
			}
		}

		if len(after) > 0 {
			r.fail("topic %s has events %s after its final event %s; topic events %s", topic, describe(after), finals[0], describe(evs))
		}
	}

	r.done()
}

// checkSatisfiedOrder: on each parent's topic, the DURABLE_ENTRY_SATISFIED events in id order are
// the parent's satisfied entries 1..n. The header carries no order, so an event's order is its rank
// among the topic's satisfied events; it must equal the order the child's finish returned for the
// event's node (when the finish returned one), and the durable view's latest_satisfied_order of a
// parent still running must be the count of its satisfied events.
func checkSatisfiedOrder(ctx context.Context, t *testing.T, topics map[uuid.UUID][]event, rec *record) {
	r := newReport(t, "satisfied_order")

	for _, s := range rec.twice {
		r.fail("a satisfied entry was returned twice: %s", s)
	}

	parents := make([]uuid.UUID, 0, len(rec.spawns))

	for parent := range rec.spawns {
		parents = append(parents, parent)
	}

	views := map[uuid.UUID]int64{}

	rows, err := pool.Query(ctx, `SELECT task_id, latest_satisfied_order FROM v2_durable_log_view WHERE task_id = ANY($1::uuid[])`, parents)

	if err != nil {
		t.Fatal(err)
	}

	for rows.Next() {
		var (
			id    uuid.UUID
			order int64
		)

		if err := rows.Scan(&id, &order); err != nil {
			t.Fatal(err)
		}

		views[id] = order
	}

	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	for _, parent := range parents {
		evs := topics[parent]

		var (
			rank     int64
			detail   []string
			nodeSeen = map[int64]int64{}
		)

		for _, e := range evs {
			if e.Kind != v2.EventKindDurableEntrySatisfied {
				continue
			}

			f, err := fields(e)

			if err != nil {
				r.fail("parent %s: %v", parent, err)
				continue
			}

			node, _ := f["node_id"].(json.Number).Int64()
			satisfiedBy := f["task_id"]
			rank++

			if prev, ok := nodeSeen[node]; ok {
				r.fail("parent %s node %d is satisfied twice, at ranks %d and %d; topic events %s", parent, node, prev, rank, describe(evs))
			}

			nodeSeen[node] = rank
			child := rec.spawns[parent][node]

			if satisfiedBy != child.String() {
				r.fail("parent %s event %s satisfies node %d with task %v, but node %d was spawned as child %s", parent, e, node, satisfiedBy, node, child)
			}

			returned, ok := rec.orders[parent][node]

			detail = append(detail, fmt.Sprintf("event %d node %d child %s rank %d returned %s", e.ID, node, child, rank, returnedOrder(returned, ok)))

			if ok && returned != rank {
				r.fail("parent %s event %s (node %d, child %s) is satisfied entry %d of its topic, but the child's finish returned order %d; satisfied events %v; topic events %s",
					parent, e, node, child, rank, returned, detail, describe(evs))
			}
		}

		if order, ok := views[parent]; ok && order != rank {
			r.fail("parent %s: v2_durable_log_view.latest_satisfied_order is %d, the topic has %d DURABLE_ENTRY_SATISFIED events %v; topic events %s",
				parent, order, rank, detail, describe(evs))
		}

		// every order a finish returned names an event of the topic
		for node, order := range rec.orders[parent] {
			if _, ok := nodeSeen[node]; !ok {
				r.fail("parent %s: the finish of child %s returned satisfied order %d for node %d, but the topic has no DURABLE_ENTRY_SATISFIED for that node; topic events %s",
					parent, rec.spawns[parent][node], order, node, describe(evs))
			}
		}
	}

	r.done()
}

func returnedOrder(order int64, ok bool) string {
	if !ok {
		return "nothing"
	}

	return strconv.FormatInt(order, 10)
}

// checkFinalizeResult: a finalize that returned success left the task in the finalized view and
// out of the active view.
func checkFinalizeResult(ctx context.Context, t *testing.T, tenantID uuid.UUID, rec *record) {
	r := newReport(t, "finalize_result")

	ids := make([]uuid.UUID, 0, len(rec.finalized))

	for id := range rec.finalized {
		ids = append(ids, id)
	}

	rows, err := pool.Query(ctx, `
		SELECT id,
			EXISTS (SELECT 1 FROM v2_finalized_runs f WHERE f.id = t.id AND f.tenant_id = $1),
			EXISTS (SELECT 1 FROM v2_active_runs a WHERE a.id = t.id AND a.tenant_id = $1)
		FROM unnest($2::uuid[]) AS t(id)`, tenantID, ids)

	if err != nil {
		t.Fatal(err)
	}

	defer rows.Close()

	for rows.Next() {
		var (
			id                uuid.UUID
			finalized, active bool
		)

		if err := rows.Scan(&id, &finalized, &active); err != nil {
			t.Fatal(err)
		}

		if !finalized || active {
			r.fail("task %s was finalized successfully but is in the finalized view: %v, in the active view: %v", id, finalized, active)
		}
	}

	r.done()
}
