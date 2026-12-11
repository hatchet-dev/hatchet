//go:build !e2e && !load && !rampup && !integration

package foldcheck

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	v2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

const namespace = v2.DefaultNamespace

// The disagreements a scenario can name, by column.
const (
	dbClock = "the SQL writes the database's now(); the event header carries the engine's clock, so the view is not a function of the log"

	heldStart = "SpawnDurable's held-back start appends TASK_STARTED with the held time but writes started_at = now()"
)

type known map[string]string

func TestPushCreatesTasks(t *testing.T) {
	tn := newTenant(t)
	tn.register("plain", false, "order.created")
	tn.register("durable", true, "order.created")
	tn.register("untriggered", false, "")

	tasks := tn.push("order.created", `{"source":"push"}`)
	require.Len(t, tasks, 2)

	tn.check(nil)
}

func TestStartThenComplete(t *testing.T) {
	tn := newTenant(t)
	tn.register("plain", false, "k")
	task := tn.push("k", "")["plain"]

	tn.start(task)
	tn.check(known{"active.StartedAt": dbClock})

	tn.finalize(v2.FinalizeTaskOpts{TaskID: task, Status: v2.TaskFinalStatusCompleted, Payload: []byte(`{"ok":true}`)})
	tn.check(known{"finalized.StartedAt": dbClock, "finalized.FinalizedAt": dbClock})
}

// The worker's start report arrives with its final report: FinalizeTask appends TASK_STARTED and
// the final event in one batch.
func TestFailWithHeldStart(t *testing.T) {
	tn := newTenant(t)
	tn.register("plain", false, "k")
	task := tn.push("k", "")["plain"]

	startedAt := time.Now().Add(-time.Minute)
	msg := "boom"

	tn.finalize(v2.FinalizeTaskOpts{TaskID: task, Status: v2.TaskFinalStatusFailed, ErrorMessage: &msg, StartedAt: &startedAt})
	tn.check(known{"finalized.FinalizedAt": dbClock})
}

// A durable task spawns two children; the second finishes first and satisfies its own entry
// only; then the first; then the parent.
func TestDurableSpawnAndChildrenSatisfyParent(t *testing.T) {
	tn := newTenant(t)
	tn.register("parent", true, "k")
	child := tn.register("child", false, "")
	parent := tn.push("k", `{"run":"parent"}`)["parent"]

	tn.start(parent)

	c1 := tn.spawn(parent, 1, child, nil)
	c2 := tn.spawn(parent, 2, child, nil)
	tn.check(known{"active.StartedAt": dbClock})

	tn.finalize(v2.FinalizeTaskOpts{TaskID: c2, Status: v2.TaskFinalStatusCompleted, Payload: []byte(`2`), Waiter: &v2.Waiter{TaskID: parent, NodeID: 2}})
	tn.check(known{"active.StartedAt": dbClock, "finalized.FinalizedAt": dbClock})

	tn.start(c1)
	tn.finalize(v2.FinalizeTaskOpts{TaskID: c1, Status: v2.TaskFinalStatusFailed, ErrorMessage: ptr("child failed"), Waiter: &v2.Waiter{TaskID: parent, NodeID: 1}})
	tn.check(known{"active.StartedAt": dbClock, "finalized.StartedAt": dbClock, "finalized.FinalizedAt": dbClock})

	tn.finalize(v2.FinalizeTaskOpts{TaskID: parent, Status: v2.TaskFinalStatusCompleted, IsDurable: true})
	tn.check(known{"finalized.StartedAt": dbClock, "finalized.FinalizedAt": dbClock})
}

// The parent is cancelled before its child ends: the child's end appends nothing to the parent's
// topic, so the parent's final event stays its last.
func TestChildEndsAfterParent(t *testing.T) {
	tn := newTenant(t)
	tn.register("parent", true, "k")
	child := tn.register("child", false, "")
	parent := tn.push("k", "")["parent"]

	c := tn.spawn(parent, 1, child, nil)

	tn.finalize(v2.FinalizeTaskOpts{TaskID: parent, Status: v2.TaskFinalStatusCancelled, IsDurable: true})
	tn.check(known{"finalized.FinalizedAt": dbClock})

	tn.finalize(v2.FinalizeTaskOpts{TaskID: c, Status: v2.TaskFinalStatusCompleted, Waiter: &v2.Waiter{TaskID: parent, NodeID: 1}})
	tn.check(known{"finalized.FinalizedAt": dbClock})
}

// The parent's start report is still held back (the dispatcher's start linger) when it spawns:
// SpawnDurable appends the parent's TASK_STARTED in the same batch.
func TestSpawnWithHeldStart(t *testing.T) {
	tn := newTenant(t)
	tn.register("parent", true, "k")
	child := tn.register("child", false, "")
	parent := tn.push("k", "")["parent"]

	startedAt := time.Now().Add(-time.Minute)

	tn.spawn(parent, 1, child, &startedAt)
	tn.check(known{"active.StartedAt": heldStart})
}

// tenant is a fresh tenant with its default namespace placed, so nothing else is in its log or
// its view rows.
type tenant struct {
	t    *testing.T
	ctx  context.Context
	id   uuid.UUID
	repo v2.Repository
}

func newTenant(t *testing.T) *tenant {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)

	l := zerolog.Nop()
	tn := &tenant{t: t, ctx: ctx, id: uuid.Must(uuid.NewV7()), repo: v2.NewRepository(pool, nil, &l)}

	_, err := sqlcv2.New().AssignNamespace(ctx, pool, sqlcv2.AssignNamespaceParams{TenantID: tn.id, Namespace: namespace})
	require.NoError(t, err)
	require.NoError(t, tn.repo.Partitions().Refresh(ctx))

	return tn
}

func (tn *tenant) register(name string, durable bool, eventKey string) *v2.TaskConfig {
	kind := sqlcv2.V2TaskVersionKindTASK

	if durable {
		kind = sqlcv2.V2TaskVersionKindDURABLETASK
	}

	var triggers []string

	if eventKey != "" {
		triggers = []string{eventKey}
	}

	cfg, err := tn.repo.Configs().PutTaskConfig(tn.ctx, tn.id, namespace, v2.PutTaskConfigOpts{
		Name:            name,
		Kind:            kind,
		Checksum:        uuid.NewString(),
		DefaultPriority: 1,
		Sticky:          sqlcv2.V2StickyStrategyNONE,
		EventTriggers:   triggers,
		TaskConfigOpts:  v2.TaskConfigOpts{ActionID: "action:" + name, ScheduleTimeout: time.Minute, ExecutionTimeout: time.Minute},
	})
	require.NoError(tn.t, err)

	return cfg
}

// push is the ingestor's push: the user event and a task of every version its key triggers, by
// version name.
func (tn *tenant) push(key, metadata string) map[string]uuid.UUID {
	configs, err := tn.repo.Configs().ListForEventKey(tn.ctx, tn.id, namespace, key)
	require.NoError(tn.t, err)

	event := &v2.UserEvent{ID: uuid.Must(uuid.NewV7()), Key: key, Payload: []byte(`{"pushed":true}`)}
	tasks := make([]v2.CreateTaskOpts, 0, len(configs))
	ids := make(map[string]uuid.UUID, len(configs))

	for _, cfg := range configs {
		id := uuid.Must(uuid.NewV7())
		opts := v2.CreateTaskOpts{ID: id, Config: cfg, Input: event.Payload, RootTaskID: id, TriggeringEventID: &event.ID}

		if metadata != "" {
			opts.AdditionalMetadata = []byte(metadata)
		}

		tasks = append(tasks, opts)
		ids[cfg.Name] = id
	}

	require.NoError(tn.t, tn.repo.Views().CreateTasks(tn.ctx, tn.id, namespace, []*v2.UserEvent{event}, tasks))

	return ids
}

func (tn *tenant) start(task uuid.UUID) {
	require.NoError(tn.t, tn.repo.Views().StartTask(tn.ctx, tn.id, namespace, task, nil))
}

func (tn *tenant) finalize(opts v2.FinalizeTaskOpts) {
	_, err := tn.repo.Views().FinalizeTask(tn.ctx, tn.id, namespace, opts)
	require.NoError(tn.t, err)
}

// spawn is the dispatcher's durable spawn of one child as entry node of the parent's log, at the
// parent's first invocation.
func (tn *tenant) spawn(parent uuid.UUID, node int64, child *v2.TaskConfig, heldStart *time.Time) uuid.UUID {
	id := uuid.Must(uuid.NewV7())
	index := int32(node - 1)
	key := fmt.Sprintf("child-%d", index)

	err := tn.repo.Views().SpawnDurable(tn.ctx, tn.id, namespace, v2.DurableSpawn{TaskID: parent, StartedAt: heldStart}, []v2.CreateTaskOpts{{
		ID:                 id,
		Config:             child,
		Input:              []byte(`{"child":true}`),
		RootTaskID:         id,
		ParentTaskID:       &parent,
		ChildIndex:         &index,
		ChildKey:           &key,
		AdditionalMetadata: []byte(fmt.Sprintf(`{"spawned_by":%q}`, parent)),
		NodeID:             node,
	}})
	require.NoError(tn.t, err)

	return id
}

// check folds every topic of the tenant's log and compares the states with the view rows. Each
// column in k is expected to disagree, for the reason given; any other disagreement fails, and so
// does a column in k that agrees.
func (tn *tenant) check(k known) {
	tn.t.Helper()

	folded := make(map[uuid.UUID]*v2.TaskState)

	for _, ev := range tn.readLog() {
		s, ok := folded[ev.TopicID]

		if !ok {
			s = &v2.TaskState{}
			folded[ev.TopicID] = s
		}

		s.Apply(ev)
	}

	viewed := tn.readViews()

	disagreements := make(map[string][]string)

	for topic := range union(folded, viewed) {
		for column, d := range diff(folded[topic], viewed[topic]) {
			disagreements[column] = append(disagreements[column], fmt.Sprintf("task %s: %s", topic, d))
		}
	}

	for column, ds := range disagreements {
		if reason, ok := k[column]; ok {
			tn.t.Logf("known disagreement on %s (%s): %v", column, reason, ds)
		} else {
			tn.t.Errorf("fold and SQL disagree on %s: %v", column, ds)
		}
	}

	for column := range k {
		if _, ok := disagreements[column]; !ok {
			tn.t.Errorf("%s is marked as a known disagreement, but fold and SQL agree on it: remove the mark", column)
		}
	}
}

// readLog reads the namespace's events as the scheduler's tail does: by tenant_namespace_id, the
// header projected out of the payload (v2.HeaderSQL), in id order.
func (tn *tenant) readLog() []v2.EventRow {
	rows, err := pool.Query(tn.ctx, `
		SELECT n.id, c.table_name
		FROM v2_tenant_namespace n
		JOIN v2_stream_chunk c ON c.partition_id = n.partition_id
		WHERE n.tenant_id = $1 AND n.namespace = $2 AND to_regclass(c.table_name) IS NOT NULL`, tn.id, namespace)
	require.NoError(tn.t, err)

	type chunk struct {
		namespaceID int64
		table       string
	}

	chunks, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (chunk, error) {
		var c chunk
		return c, r.Scan(&c.namespaceID, &c.table)
	})
	require.NoError(tn.t, err)

	var events []v2.EventRow

	for _, c := range chunks {
		rows, err := pool.Query(tn.ctx, fmt.Sprintf(`SELECT id, tenant_namespace_id, topic_id, kind, inserted_at, %s FROM %s WHERE tenant_namespace_id = $1`,
			v2.HeaderSQL, pgx.Identifier{c.table}.Sanitize()), c.namespaceID)
		require.NoError(tn.t, err)

		chunkEvents, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (v2.EventRow, error) {
			var e v2.EventRow
			var kind int16
			err := r.Scan(&e.ID, &e.TenantNamespaceID, &e.TopicID, &kind, &e.InsertedAt, &e.Header)
			e.Kind = v2.EventKind(kind)
			return e, err
		})
		require.NoError(tn.t, err)

		events = append(events, chunkEvents...)
	}

	sort.Slice(events, func(i, j int) bool { return events[i].ID < events[j].ID })

	return events
}

// readViews reads the tenant's rows of the four views into the fold's state shape.
func (tn *tenant) readViews() map[uuid.UUID]*v2.TaskState {
	states := make(map[uuid.UUID]*v2.TaskState)

	state := func(id uuid.UUID) *v2.TaskState {
		if s, ok := states[id]; ok {
			return s
		}

		s := &v2.TaskState{}
		states[id] = s

		return s
	}

	var id uuid.UUID

	rows, err := pool.Query(tn.ctx, `
		SELECT id, last_event_id, created_event_id, namespace, task_version_id, status, root_task_id, parent_task_id,
			child_index, child_key, action_id, queue, priority, sticky, desired_worker_id, desired_worker_labels,
			triggering_event_id, additional_metadata, started_at
		FROM v2_active_runs WHERE tenant_id = $1`, tn.id)
	require.NoError(tn.t, err)

	for rows.Next() {
		a := &v2.ActiveRun{}
		require.NoError(tn.t, rows.Scan(&id, &a.LastEventID, &a.CreatedEventID, &a.Namespace, &a.TaskVersionID, &a.Status, &a.RootTaskID, &a.ParentTaskID,
			&a.ChildIndex, &a.ChildKey, &a.ActionID, &a.Queue, &a.Priority, &a.Sticky, &a.DesiredWorkerID, &a.DesiredWorkerLabels,
			&a.TriggeringEventID, &a.AdditionalMetadata, &a.StartedAt))
		state(id).Active = a
	}

	require.NoError(tn.t, rows.Err())

	rows, err = pool.Query(tn.ctx, `
		SELECT id, last_event_id, created_event_id, finalized_event_id, namespace, task_version_id, status, root_task_id,
			parent_task_id, child_index, child_key, started_at, finalized_at, error_message
		FROM v2_finalized_runs WHERE tenant_id = $1`, tn.id)
	require.NoError(tn.t, err)

	for rows.Next() {
		f := &v2.FinalizedRun{}
		require.NoError(tn.t, rows.Scan(&id, &f.LastEventID, &f.CreatedEventID, &f.FinalizedEventID, &f.Namespace, &f.TaskVersionID, &f.Status, &f.RootTaskID,
			&f.ParentTaskID, &f.ChildIndex, &f.ChildKey, &f.StartedAt, &f.FinalizedAt, &f.ErrorMessage))
		state(id).Finalized = f
	}

	require.NoError(tn.t, rows.Err())

	rows, err = pool.Query(tn.ctx, `
		SELECT task_id, last_event_id, latest_node_id, latest_satisfied_order
		FROM v2_durable_log_view WHERE tenant_id = $1`, tn.id)
	require.NoError(tn.t, err)

	for rows.Next() {
		d := &v2.DurableLog{}
		require.NoError(tn.t, rows.Scan(&id, &d.LastEventID, &d.LatestNodeID, &d.LatestSatisfiedOrder))
		state(id).Durable = d
	}

	require.NoError(tn.t, rows.Err())

	rows, err = pool.Query(tn.ctx, `
		SELECT task_id, last_event_id, durable_node_id, wait_for_task_id
		FROM v2_wait_condition WHERE tenant_id = $1 AND kind = 'TASK_COMPLETION' ORDER BY id`, tn.id)
	require.NoError(tn.t, err)

	for rows.Next() {
		var w v2.WaitCondition
		require.NoError(tn.t, rows.Scan(&id, &w.LastEventID, &w.DurableNodeID, &w.WaitForTaskID))
		s := state(id)
		s.Waits = append(s.Waits, w)
	}

	require.NoError(tn.t, rows.Err())

	return states
}

// diff compares two states column by column, keyed "active.StartedAt" and so on; a row that exists
// on one side only is keyed by the row ("durable"), the wait conditions as a whole ("waits").
// Values are compared as JSON, which makes jsonb's normalization and pointer identity irrelevant;
// times are compared at the microsecond, the precision Postgres keeps.
func diff(folded, viewed *v2.TaskState) map[string]string {
	if folded == nil {
		folded = &v2.TaskState{}
	}

	if viewed == nil {
		viewed = &v2.TaskState{}
	}

	out := make(map[string]string)

	rows := []struct {
		name         string
		fold, viewed any
	}{
		{"active", folded.Active, viewed.Active},
		{"finalized", folded.Finalized, viewed.Finalized},
		{"durable", folded.Durable, viewed.Durable},
	}

	for _, r := range rows {
		f, v := columns(r.fold), columns(r.viewed)

		if (f == nil) != (v == nil) {
			out[r.name] = fmt.Sprintf("fold has %v, views have %v", f, v)
			continue
		}

		for c := range f {
			if !reflect.DeepEqual(f[c], v[c]) {
				out[r.name+"."+c] = fmt.Sprintf("fold %v, views %v", f[c], v[c])
			}
		}
	}

	f, v := asJSON(folded.Waits), asJSON(viewed.Waits)

	if len(folded.Waits) == 0 && len(viewed.Waits) == 0 {
		f, v = nil, nil
	}

	if !reflect.DeepEqual(f, v) {
		out["waits"] = fmt.Sprintf("fold %v, views %v", f, v)
	}

	return out
}

// columns is a row as column name to JSON value; nil for a row that does not exist.
func columns(row any) map[string]any {
	if reflect.ValueOf(row).IsNil() {
		return nil
	}

	m, _ := asJSON(row).(map[string]any)

	return m
}

func asJSON(v any) any {
	b, err := json.Marshal(v)

	if err != nil {
		panic(err)
	}

	var out any

	if err := json.Unmarshal(b, &out); err != nil {
		panic(err)
	}

	return truncateTimes(out)
}

// truncateTimes cuts every RFC 3339 timestamp in a decoded JSON value to the microsecond, in UTC.
func truncateTimes(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for k, x := range v {
			v[k] = truncateTimes(x)
		}
	case []any:
		for i, x := range v {
			v[i] = truncateTimes(x)
		}
	case string:
		if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
			return t.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
		}
	}

	return v
}

func union(a, b map[uuid.UUID]*v2.TaskState) map[uuid.UUID]bool {
	out := make(map[uuid.UUID]bool, len(a)+len(b))

	for id := range a {
		out[id] = true
	}

	for id := range b {
		out[id] = true
	}

	return out
}

func ptr[T any](v T) *T {
	return &v
}
