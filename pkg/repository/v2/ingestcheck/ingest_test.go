//go:build !e2e && !load && !rampup && !integration

package ingestcheck

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	v2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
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

	t.Run("start_then_complete", func(t *testing.T) {
		tenantID, d := newTenant(ctx, t)

		noErr(t, d.RegisterTask(ctx, TaskDef{Name: "plain", EventKey: "k"}))
		pushed, err := d.PushEvent(ctx, "k", []byte(`{}`), nil)
		noErr(t, err)
		task := pushed.Tasks[0]

		noErr(t, d.Assign(ctx, task))
		noErr(t, d.Start(ctx, task))

		started := expectLog(ctx, t, tenantID, task, "task", ev{kind: "TASK_CREATED"}, ev{kind: "TASK_STARTED"})

		expectRow(ctx, t, "v2_active_runs", "id = $1", row{
			"status":        "RUNNING",
			"started_at":    set,
			"last_event_id": started[1].ID,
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
			"created_event_id":   done[0].ID,
			"finalized_event_id": done[2].ID,
			"last_event_id":      done[2].ID,
		}, task)
	})

	t.Run("start_then_fail", func(t *testing.T) {
		tenantID, d := newTenant(ctx, t)

		noErr(t, d.RegisterTask(ctx, TaskDef{Name: "plain", EventKey: "k"}))
		pushed, err := d.PushEvent(ctx, "k", []byte(`{}`), nil)
		noErr(t, err)
		task := pushed.Tasks[0]

		noErr(t, d.Assign(ctx, task))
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
			"finalized_event_id": done[2].ID,
			"last_event_id":      done[2].ID,
		}, task)
	})

	t.Run("durable_spawn_child_satisfies_parent", func(t *testing.T) {
		tenantID, d := newTenant(ctx, t)

		noErr(t, d.RegisterTask(ctx, TaskDef{Name: "parent", Durable: true, EventKey: "k"}))
		noErr(t, d.RegisterTask(ctx, TaskDef{Name: "child"}))

		pushed, err := d.PushEvent(ctx, "k", []byte(`{}`), nil)
		noErr(t, err)
		parent := pushed.Tasks[0]
		noErr(t, d.Assign(ctx, parent))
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
			"parent_task_id": parent,
		}, child)

		expectRow(ctx, t, "v2_durable_task", "task_id = $1", row{
			"latest_node_id":         1,
			"latest_satisfied_order": 0,
			"last_event_id":          parentLog[2].ID,
		}, parent)

		expectRow(ctx, t, "v2_wait_condition", "task_id = $1", row{
			"durable_node_id":   1,
			"kind":              "TASK_COMPLETION",
			"wait_for_task_id":  child,
			"readable_data_key": "child",
		}, parent)

		// the child finishes: its end satisfies the parent's entry 1
		noErr(t, d.Assign(ctx, child))
		noErr(t, d.Start(ctx, child))
		satisfied, err := d.Complete(ctx, child, []byte(`{"child":"done"}`))
		noErr(t, err)

		if want := (Satisfied{ParentID: parent, NodeID: 1, Order: 1}); satisfied == nil || *satisfied != want {
			t.Errorf("completing child %s returned satisfied entry %+v, want %+v", child, satisfied, want)
		}

		childLog := expectLog(ctx, t, tenantID, child, "child",
			ev{kind: "TASK_CREATED"},
			ev{kind: "TASK_STARTED"},
			ev{"TASK_COMPLETED", map[string]any{"satisfied_waiter": map[string]any{"task_id": parent, "node_id": 1}}})

		parentLog = expectLog(ctx, t, tenantID, parent, "parent",
			ev{kind: "TASK_CREATED"},
			ev{kind: "TASK_STARTED"},
			ev{kind: "DURABLE_ENTRY_CREATED"},
			ev{"DURABLE_ENTRY_SATISFIED", map[string]any{"node_id": 1, "task_id": child, "status": "COMPLETED", "chunk_id": childLog[2].ChunkID}})

		expectRow(ctx, t, "v2_finalized_runs", "id = $1", row{"status": "COMPLETED", "parent_task_id": parent}, child)
		expectRow(ctx, t, "v2_active_runs", "id = $1", nil, child)
		expectRow(ctx, t, "v2_active_runs", "id = $1", row{"status": "RUNNING"}, parent)
		expectRow(ctx, t, "v2_durable_task", "task_id = $1", row{
			"latest_node_id":         1,
			"latest_satisfied_order": 1,
			"last_event_id":          parentLog[3].ID,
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

		expectRow(ctx, t, "v2_finalized_runs", "id = $1", row{"status": "COMPLETED", "finalized_event_id": parentLog[4].ID}, parent)
		expectRow(ctx, t, "v2_active_runs", "id = $1", nil, parent)
		expectRow(ctx, t, "v2_durable_task", "task_id = $1", nil, parent)
	})

	t.Run("worker_registers_then_heartbeats", func(t *testing.T) {
		tenantID, d := newTenant(ctx, t)

		worker, err := d.RegisterWorker(ctx, "worker")
		noErr(t, err)
		noErr(t, d.Heartbeat(ctx, worker))

		// the worker's events are on its topic, not its id (the public handle the SDK holds)
		var topic uuid.UUID
		noErr(t, pool.QueryRow(ctx, `SELECT topic_id FROM v2_worker WHERE id = $1`, worker).Scan(&topic))

		workerLog := expectLog(ctx, t, tenantID, topic, "worker",
			ev{"WORKER_REGISTERED", map[string]any{
				"namespace": namespace,
				"name":      "worker",
				"actions":   []string{"action:worker"},
				"slots":     map[string]any{v2.SlotTypeDefault: 10},
			}},
			ev{kind: "WORKER_HEARTBEAT"})

		expectRow(ctx, t, "v2_worker", "id = $1", row{
			"name":          "worker",
			"last_event_id": workerLog[1].ID,
		}, worker)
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
	noErr(t, d.Assign(ctx, parent))
	noErr(t, d.Start(ctx, parent))

	spawned, err := d.Spawn(ctx, parent, "child", []byte(`{}`))
	noErr(t, err)
	child := spawned.TaskID
	noErr(t, d.Assign(ctx, child))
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
	expectRow(ctx, t, "v2_durable_task", "task_id = $1", nil, parent)
	expectRow(ctx, t, "v2_wait_condition", "task_id = $1", nil, parent)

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

// TestStartedOnce: a task has one TASK_STARTED however its start reaches the log, and its row's
// started_at is the time in that event. The dispatcher writes a start three ways: the start report
// on its own, or carried by the next thing the worker says about the task (its final report, or a
// durable task's first spawn). A carried start can follow one that is already written, when the
// report went to another process or was sent twice.
func TestStartedOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	// the time a held-back report carries: earlier than the batch that writes it
	reported := time.Now().Add(-time.Second).Truncate(time.Microsecond)

	for _, c := range []struct {
		name string
		// report is what the worker says after the task is assigned
		report func(d Driver, task uuid.UUID) error
		// carried is set when the one start is the carried one, at the reported time
		carried bool
	}{
		{name: "start_reported_twice", report: func(d Driver, task uuid.UUID) error {
			return errors.Join(d.Start(ctx, task), d.Start(ctx, task))
		}},
		{name: "final_report_carries_the_start", carried: true, report: func(d Driver, task uuid.UUID) error {
			_, err := d.CompleteCarryingStart(ctx, task, reported, []byte(`{}`))
			return err
		}},
		{name: "final_report_carries_a_start_already_written", report: func(d Driver, task uuid.UUID) error {
			if err := d.Start(ctx, task); err != nil {
				return err
			}

			_, err := d.CompleteCarryingStart(ctx, task, reported, []byte(`{}`))

			return err
		}},
		{name: "spawn_carries_the_start", carried: true, report: func(d Driver, task uuid.UUID) error {
			_, err := d.SpawnCarryingStart(ctx, task, reported, "child", []byte(`{}`))
			return err
		}},
		{name: "spawn_carries_a_start_already_written", report: func(d Driver, task uuid.UUID) error {
			if err := d.Start(ctx, task); err != nil {
				return err
			}

			_, err := d.SpawnCarryingStart(ctx, task, reported, "child", []byte(`{}`))

			return err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			tenantID, d := newTenant(ctx, t)

			noErr(t, d.RegisterTask(ctx, TaskDef{Name: "parent", Durable: true, EventKey: "k"}))
			noErr(t, d.RegisterTask(ctx, TaskDef{Name: "child"}))

			pushed, err := d.PushEvent(ctx, "k", []byte(`{}`), nil)
			noErr(t, err)
			task := pushed.Tasks[0]

			noErr(t, d.Assign(ctx, task))
			noErr(t, c.report(d, task))

			events, err := readEvents(ctx, pool, tenantID)
			noErr(t, err)

			startedAt, err := readStartedAt(ctx, tenantID)
			noErr(t, err)

			at, problem := startedOnce(byTopic(events)[task], startedAt[task])

			if problem != "" {
				t.Fatalf("task %s: %s", task, problem)
			}

			if at == nil {
				t.Fatalf("task %s has no TASK_STARTED", task)
			}

			if c.carried && !at.Equal(reported) {
				t.Errorf("task %s started at %s, want the reported time %s", task, at, reported)
			}

			if !c.carried && !at.After(reported) {
				t.Errorf("task %s started at %s, want the time of the start report, which is after the carried time %s", task, at, reported)
			}
		})
	}
}

// startedOnce checks one task's start: at most one TASK_STARTED on its topic, and the row's
// started_at (nil when NULL) is the time in that event's header, to Postgres's microsecond. It
// returns the event's time and what is wrong, if anything.
func startedOnce(evs []event, startedAt *time.Time) (*time.Time, string) {
	var starts []event

	for _, e := range evs {
		if e.Kind == v2.EventKindTaskStarted {
			starts = append(starts, e)
		}
	}

	if len(starts) > 1 {
		return nil, fmt.Sprintf("the topic has %d TASK_STARTED events %s; topic events %s", len(starts), describe(starts), describe(evs))
	}

	if len(starts) == 0 {
		if startedAt != nil {
			return nil, fmt.Sprintf("the row has started_at %s, but the topic has no TASK_STARTED; topic events %s", show(startedAt), describe(evs))
		}

		return nil, ""
	}

	f, err := fields(starts[0])

	if err != nil {
		return nil, err.Error()
	}

	s, _ := f["at"].(string)
	at, err := time.Parse(time.RFC3339Nano, s)

	if err != nil {
		return nil, fmt.Sprintf("event %s has at %v: %v", starts[0], f["at"], err)
	}

	at = at.Truncate(time.Microsecond)

	if startedAt == nil || !startedAt.Equal(at) {
		return &at, fmt.Sprintf("the row has started_at %s, but event %s says the task started at %s", show(startedAt), starts[0], show(at))
	}

	return &at, ""
}

// readStartedAt is started_at of every task of the tenant, active or finalized; nil when NULL.
func readStartedAt(ctx context.Context, tenantID uuid.UUID) (map[uuid.UUID]*time.Time, error) {
	rows, err := pool.Query(ctx, `
		SELECT id, started_at FROM v2_active_runs WHERE tenant_id = $1
		UNION ALL
		SELECT id, started_at FROM v2_finalized_runs WHERE tenant_id = $1`, tenantID)

	if err != nil {
		return nil, err
	}

	defer rows.Close()

	res := map[uuid.UUID]*time.Time{}

	for rows.Next() {
		var (
			id uuid.UUID
			at *time.Time
		)

		if err := rows.Scan(&id, &at); err != nil {
			return nil, err
		}

		res[id] = at
	}

	return res, rows.Err()
}

// TestReportNeedsAssignment: a worker's report applies only to a task that is assigned to a worker.
// A queued task refuses it and nothing is written: the task was never given out, or Postgres lost
// the assignment in a crash and the scheduler will give it out again.
func TestReportNeedsAssignment(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	for _, c := range []struct {
		name   string
		report func(d Driver, task uuid.UUID) error
	}{
		{"start", func(d Driver, task uuid.UUID) error { return d.Start(ctx, task) }},
		{"complete", func(d Driver, task uuid.UUID) error {
			_, err := d.Complete(ctx, task, []byte(`{}`))
			return err
		}},
		{"fail", func(d Driver, task uuid.UUID) error {
			_, err := d.Fail(ctx, task, "boom")
			return err
		}},
		{"complete_carrying_start", func(d Driver, task uuid.UUID) error {
			_, err := d.CompleteCarryingStart(ctx, task, time.Now(), []byte(`{}`))
			return err
		}},
		{"spawn_carrying_start", func(d Driver, task uuid.UUID) error {
			_, err := d.SpawnCarryingStart(ctx, task, time.Now(), "child", []byte(`{}`))
			return err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			tenantID, d := newTenant(ctx, t)

			noErr(t, d.RegisterTask(ctx, TaskDef{Name: "parent", Durable: true, EventKey: "k"}))
			noErr(t, d.RegisterTask(ctx, TaskDef{Name: "child"}))

			pushed, err := d.PushEvent(ctx, "k", []byte(`{}`), nil)
			noErr(t, err)
			task := pushed.Tasks[0]

			if err := c.report(d, task); !errors.Is(err, ErrNotActive) {
				t.Errorf("the report on queued task %s returned %v, want it refused as not active", task, err)
			}

			created := expectLog(ctx, t, tenantID, task, "task", ev{kind: "TASK_CREATED"})

			expectRow(ctx, t, "v2_active_runs", "id = $1", row{
				"status":        "QUEUED",
				"started_at":    null,
				"last_event_id": created[0].ID,
			}, task)
			expectRow(ctx, t, "v2_active_runs", "parent_task_id = $1", nil, task)
			expectRow(ctx, t, "v2_finalized_runs", "id = $1", nil, task)
		})
	}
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
	// finalized: how many Complete or Fail calls returned success, per task
	finalized map[uuid.UUID]int
	// sent: the tasks a Complete or Fail was sent for
	sent map[uuid.UUID]struct{}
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

func (r *record) sending(task uuid.UUID) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.sent[task] = struct{}{}
}

func (r *record) finished(task uuid.UUID, s *Satisfied) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.finalized[task]++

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
// duplicate starts, final reports that carry a start, double finalizes, and (on half of the parents) a spawn and the children's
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
		finalized: map[uuid.UUID]int{},
		sent:      map[uuid.UUID]struct{}{},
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
	t.Run("views_match_log", func(t *testing.T) { checkViewsMatchLog(ctx, t, tenantID, topics, rec) })
	t.Run("started_once", func(t *testing.T) { checkStartedOnce(ctx, t, tenantID, topics) })
	t.Run("one_final_report_applies", func(t *testing.T) { checkOneFinalReportApplies(t, rec) })
}

// runParent creates a durable parent, spawns and starts its children, then fires the racing
// commands together.
func runParent(ctx context.Context, d Driver, rng *rand.Rand, i int, rec *record) error {
	pushed, err := d.PushEvent(ctx, "parent", []byte(fmt.Sprintf(`{"run":%d}`, i)), nil)

	if err != nil {
		return err
	}

	parent := pushed.Tasks[0]

	if err := d.Assign(ctx, parent); err != nil {
		return err
	}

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

		if err := d.Assign(ctx, s.TaskID); err != nil {
			return err
		}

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
		// a final report that carries the start, whether or not the start is already written
		carry := rng.Intn(3) == 0

		rec.sending(task)

		return func() error {
			var (
				s   *Satisfied
				err error
			)

			switch {
			case fail:
				s, err = d.Fail(ctx, task, "failed")
			case carry:
				s, err = d.CompleteCarryingStart(ctx, task, time.Now(), []byte(`{"out":1}`))
			default:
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
		if err := d.Assign(ctx, child); err != nil {
			return err
		}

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

// checkStartedOnce: every task has at most one TASK_STARTED, and its row's started_at is the time
// in that event, or NULL without one.
func checkStartedOnce(ctx context.Context, t *testing.T, tenantID uuid.UUID, topics map[uuid.UUID][]event) {
	r := newReport(t, "started_once")

	startedAt, err := readStartedAt(ctx, tenantID)
	noErr(t, err)

	for topic, evs := range topics {
		if evs[0].Kind != v2.EventKindTaskCreated {
			continue
		}

		if _, problem := startedOnce(evs, startedAt[topic]); problem != "" {
			r.fail("task %s: %s", topic, problem)
		}
	}

	r.done()
}

// checkOneFinalReportApplies: every task here is assigned when its final reports are sent, so
// exactly one of them applies. The others are refused because that one came first; a report
// refused for any other reason leaves the count at zero.
func checkOneFinalReportApplies(t *testing.T, rec *record) {
	r := newReport(t, "one_final_report_applies")

	for task := range rec.sent {
		if n := rec.finalized[task]; n != 1 {
			r.fail("task %s was sent a final report and %d of them applied, want 1", task, n)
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

	rows, err := pool.Query(ctx, `SELECT task_id, latest_satisfied_order FROM v2_durable_task WHERE task_id = ANY($1::uuid[])`, parents)

	if err != nil {
		t.Fatal(err)
	}

	defer rows.Close()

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

			n, ok := f["node_id"].(json.Number)

			if !ok {
				r.fail("parent %s event %s has node_id %v, want a number", parent, e, f["node_id"])
				continue
			}

			node, err := n.Int64()

			if err != nil {
				r.fail("parent %s event %s: node_id: %v", parent, e, err)
				continue
			}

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
			r.fail("parent %s: v2_durable_task.latest_satisfied_order is %d, the topic has %d DURABLE_ENTRY_SATISFIED events %v; topic events %s",
				parent, order, rank, detail, describe(evs))
		}

		// while the parent runs, every child that finished satisfied its entry: an order came back
		// and the parent's topic has the event
		if _, active := views[parent]; active {
			for node, child := range rec.spawns[parent] {
				if rec.finalized[child] == 0 {
					continue
				}

				if _, ok := nodeSeen[node]; !ok {
					r.fail("parent %s is running, its child %s (node %d) finished, but the topic has no DURABLE_ENTRY_SATISFIED for the node; topic events %s",
						parent, child, node, describe(evs))
				}

				if _, ok := rec.orders[parent][node]; !ok {
					r.fail("parent %s is running, its child %s (node %d) finished, but the finish returned no satisfied entry", parent, child, node)
				}
			}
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

// checkViewsMatchLog: every task is in exactly one of the active and finalized views. It is
// finalized exactly when its topic has a final event, with that event's status and
// finalized_event_id, and exactly when one finalize returned success. A finalized task has no
// durable log row and no wait conditions, and nothing waits on it.
func checkViewsMatchLog(ctx context.Context, t *testing.T, tenantID uuid.UUID, topics map[uuid.UUID][]event, rec *record) {
	r := newReport(t, "views_match_log")

	type state struct {
		view, status       string
		finalizedEventID   *int64
		durableRows, waits int
	}

	states := map[uuid.UUID]*state{}

	at := func(id uuid.UUID) *state {
		if states[id] == nil {
			states[id] = &state{}
		}

		return states[id]
	}

	rows, err := pool.Query(ctx, `
		SELECT id, 'active', status::text, NULL::bigint FROM v2_active_runs WHERE tenant_id = $1
		UNION ALL
		SELECT id, 'finalized', status::text, finalized_event_id FROM v2_finalized_runs WHERE tenant_id = $1`, tenantID)
	noErr(t, err)

	for rows.Next() {
		var (
			id               uuid.UUID
			view, status     string
			finalizedEventID *int64
		)

		noErr(t, rows.Scan(&id, &view, &status, &finalizedEventID))

		s := at(id)

		if s.view != "" {
			r.fail("task %s is in both the %s and the %s view", id, s.view, view)
		}

		s.view, s.status, s.finalizedEventID = view, status, finalizedEventID
	}

	noErr(t, rows.Err())

	durable, err := pool.Query(ctx, `SELECT task_id FROM v2_durable_task WHERE tenant_id = $1`, tenantID)
	noErr(t, err)

	ids, err := pgx.CollectRows(durable, pgx.RowTo[uuid.UUID])
	noErr(t, err)

	for _, id := range ids {
		at(id).durableRows++
	}

	waits, err := pool.Query(ctx, `SELECT task_id, wait_for_task_id FROM v2_wait_condition WHERE tenant_id = $1`, tenantID)
	noErr(t, err)

	type wait struct{ Task, For *uuid.UUID }

	ws, err := pgx.CollectRows(waits, pgx.RowToStructByPos[wait])
	noErr(t, err)

	for _, w := range ws {
		at(*w.Task).waits++

		if w.For != nil && at(*w.For).view == "finalized" {
			r.fail("task %s waits on %s, which is finalized", *w.Task, *w.For)
		}
	}

	for topic, evs := range topics {
		if evs[0].Kind != v2.EventKindTaskCreated {
			continue
		}

		s := at(topic)

		var final *event

		for i := range evs {
			if isFinal(evs[i].Kind) {
				final = &evs[i]
				break
			}
		}

		switch {
		case s.view == "":
			r.fail("task %s is in neither view; topic events %s", topic, describe(evs))
		case final == nil && s.view != "active":
			r.fail("task %s has no final event but is %s %s; topic events %s", topic, s.view, s.status, describe(evs))
		case final != nil && s.view != "finalized":
			r.fail("task %s has final event %s but is %s %s; topic events %s", topic, final, s.view, s.status, describe(evs))
		case final != nil && s.status != strings.TrimPrefix(kindName(final.Kind), "TASK_"):
			r.fail("task %s has final event %s but status %s", topic, final, s.status)
		case final != nil && (s.finalizedEventID == nil || *s.finalizedEventID != final.ID):
			r.fail("task %s has final event %s but finalized_event_id %v", topic, final, show(s.finalizedEventID))
		}

		if final != nil && (s.durableRows > 0 || s.waits > 0) {
			r.fail("finalized task %s still has %d durable log rows and %d wait conditions", topic, s.durableRows, s.waits)
		}

		if n := rec.finalized[topic]; (final != nil) != (n == 1) || n > 1 {
			r.fail("task %s: %d finalizes returned success; topic events %s", topic, n, describe(evs))
		}
	}

	r.done()
}
