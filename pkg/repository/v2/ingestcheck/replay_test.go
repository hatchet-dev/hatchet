//go:build !e2e && !load && !rampup && !integration

package ingestcheck

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	v2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// The replay check: the event log is the source of truth, so every view row must be derivable
// from the events alone. fold rebuilds the views of one topic from its events, written from that
// rule and the view columns in sql/schema/v2.sql; it shares no code with the ingestion layer: the
// frame and the headers are decoded with the structs below, not the writer's.
//
// Projection rules, per event kind, applied in event id order:
//   TASK_CREATED     creates the active row (status QUEUED, columns from the header, the scheduler's
//                    columns at their defaults) and, for a durable task, its durable log row.
//   TASK_STARTED     active row: status RUNNING, started_at set.
//   TASK_COMPLETED,  the active row moves to the finalized view with the final status, the
//   TASK_FAILED      header's error and finalized_event_id; the durable log row and the task's
//                    wait conditions are deleted.
//   DURABLE_ENTRY_   durable log row: latest_node_id, invocation_count; a TASK_COMPLETION wait
//   CREATED          condition for the entry, whose log pointer is this event.
//   DURABLE_ENTRY_   durable log row: latest_satisfied_order + 1; the entry's wait condition is
//   SATISFIED        deleted.
//   USER_EVENT_      no view row.
//   RECEIVED
// An event whose row does not exist (any event after the task's final one) changes nothing.
// last_event_id and chunk_ranges of a row cover the events applied to that row: the lifecycle
// events for the task rows, TASK_CREATED and the DURABLE_* events for the durable log row.
//
// Columns taken from the task version the TASK_CREATED header names (task_version_id, and only
// when the row's revision is still the header's): display_name (the version's name), and the
// readable_data_key of a parent's wait condition (the name of the version the child's TASK_CREATED
// names). schedule_timeout_at is the writer's clock at creation plus the version's
// schedule_timeout: compared against TASK_CREATED's inserted_at plus that timeout, within
// scheduleTimeoutSlack.
//
// Columns not compared: finalized_at (finalized view) and registered_at (wait condition) are the
// DB clock at write time; v2_wait_condition.id is an identity. started_at is compared by nullness
// only: the view takes it from the DB clock when the start is written.
//
// A column that is neither in the topic's events nor a property of the named version is
// underivable: every row's value for it is reported, per column, as a replay failure.

const scheduleTimeoutSlack = 5 * time.Second

type event struct {
	ChunkID     int64
	ID          int64
	TopicID     uuid.UUID
	NamespaceID int64
	Kind        v2.EventKind
	InsertedAt  time.Time
	Payload     []byte
}

var kindNames = map[v2.EventKind]string{
	v2.EventKindTaskCreated:              "TASK_CREATED",
	v2.EventKindTaskAssigned:             "TASK_ASSIGNED",
	v2.EventKindTaskStarted:              "TASK_STARTED",
	v2.EventKindTaskCompleted:            "TASK_COMPLETED",
	v2.EventKindTaskFailed:               "TASK_FAILED",
	v2.EventKindTaskCancelled:            "TASK_CANCELLED",
	v2.EventKindTaskSkipped:              "TASK_SKIPPED",
	v2.EventKindTaskRequeued:             "TASK_REQUEUED",
	v2.EventKindTaskAssignmentLost:       "TASK_ASSIGNMENT_LOST",
	v2.EventKindDurableEntryCreated:      "DURABLE_ENTRY_CREATED",
	v2.EventKindDurableEntrySatisfied:    "DURABLE_ENTRY_SATISFIED",
	v2.EventKindDurableInvocationStarted: "DURABLE_INVOCATION_STARTED",
	v2.EventKindUserEventReceived:        "USER_EVENT_RECEIVED",
}

func kindName(k v2.EventKind) string {
	if n, ok := kindNames[k]; ok {
		return n
	}

	return fmt.Sprintf("KIND_%d", k)
}

func isFinal(k v2.EventKind) bool {
	return k == v2.EventKindTaskCompleted || k == v2.EventKindTaskFailed || k == v2.EventKindTaskCancelled
}

func (e event) String() string {
	return fmt.Sprintf("%d %s", e.ID, kindName(e.Kind))
}

func describe(events []event) string {
	parts := make([]string, len(events))

	for i, e := range events {
		parts[i] = e.String()
	}

	return "[" + strings.Join(parts, ", ") + "]"
}

// The headers, as the log should carry them (event-sourced scheduler design, 2.1 and 2.4).

type waiterRef struct {
	TaskID uuid.UUID `json:"task_id"`
	NodeID int64     `json:"node_id"`
}

type taskCreated struct {
	Namespace     string     `json:"namespace"`
	TaskVersionID uuid.UUID  `json:"task_version_id"`
	Revision      int64      `json:"revision"`
	ActionID      string     `json:"action_id"`
	Queue         string     `json:"queue"`
	Priority      int32      `json:"priority"`
	SlotType      string     `json:"slot_type"`
	Sticky        string     `json:"sticky"`
	DesiredWorker *uuid.UUID `json:"desired_worker_id"`
	ParentTaskID  *uuid.UUID `json:"parent_task_id"`
	Waiter        *waiterRef `json:"waiter"`
	Trigger       *struct {
		EventID uuid.UUID `json:"event_id"`
	} `json:"trigger"`
}

type taskReport struct {
	Attempt         *int32    `json:"attempt"`
	At              time.Time `json:"at"`
	Reason          string    `json:"reason"`
	Error           *string   `json:"error"`
	SatisfiedWaiter *struct {
		waiterRef
		DeliveredBy *uuid.UUID `json:"delivered_by"`
	} `json:"satisfied_waiter"`
}

type durableEntry struct {
	NodeID          int64     `json:"node_id"`
	InvocationCount int32     `json:"invocation_count"`
	Kind            string    `json:"kind"`
	TaskID          uuid.UUID `json:"task_id"`
	Status          string    `json:"status"`
	ChunkID         int64     `json:"chunk_id"`
}

type userEvent struct {
	Namespace string `json:"namespace"`
	Key       string `json:"key"`
}

// header splits the frame (uint32 BE header length | JSON header | body) and returns the header.
func header(payload []byte) ([]byte, error) {
	if len(payload) < 4 {
		return nil, fmt.Errorf("payload of %d bytes has no frame", len(payload))
	}

	n := binary.BigEndian.Uint32(payload)

	if uint64(n)+4 > uint64(len(payload)) {
		return nil, fmt.Errorf("frame header length %d exceeds the payload's %d bytes", n, len(payload))
	}

	return payload[4 : 4+n], nil
}

// decode reads an event's header into the struct of its kind, refusing fields the struct does not
// know so that a header that grows is noticed here.
func decode(e event) (any, error) {
	h, err := header(e.Payload)

	if err != nil {
		return nil, err
	}

	var v any

	switch e.Kind {
	case v2.EventKindTaskCreated:
		v = &taskCreated{}
	case v2.EventKindTaskStarted, v2.EventKindTaskCompleted, v2.EventKindTaskFailed, v2.EventKindTaskCancelled:
		v = &taskReport{}
	case v2.EventKindDurableEntryCreated, v2.EventKindDurableEntrySatisfied:
		v = &durableEntry{}
	case v2.EventKindUserEventReceived:
		v = &userEvent{}
	default:
		return nil, fmt.Errorf("no projection rule for kind %s", kindName(e.Kind))
	}

	dec := json.NewDecoder(bytes.NewReader(h))
	dec.DisallowUnknownFields()

	if err := dec.Decode(v); err != nil {
		return nil, fmt.Errorf("header %s: %w", strconv.Quote(string(h)), err)
	}

	return v, nil
}

// readEvents reads every event of the tenant's namespace from the chunk tables of its namespace's partition,
// ordered by id.
func readEvents(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID) ([]event, error) {
	rows, err := pool.Query(ctx, `
		SELECT c.id, c.table_name, p.id
		FROM v2_tenant_partition p
		JOIN v2_stream_chunk c ON c.partition_id = p.partition_id
		WHERE p.tenant_id = $1 AND p.namespace = $2 AND to_regclass(c.table_name) IS NOT NULL`, tenantID, namespace)

	if err != nil {
		return nil, err
	}

	type chunk struct {
		id    int64
		table string
		// namespaceID is the tenant namespace's id, which keys its events in the log
		namespaceID int64
	}

	chunks, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (chunk, error) {
		var c chunk
		return c, r.Scan(&c.id, &c.table, &c.namespaceID)
	})

	if err != nil {
		return nil, err
	}

	var events []event

	for _, c := range chunks {
		rows, err := pool.Query(ctx, fmt.Sprintf(`SELECT id, topic_id, namespace_id, kind, inserted_at, payload FROM %s WHERE namespace_id = $1`, pgx.Identifier{c.table}.Sanitize()), c.namespaceID)

		if err != nil {
			return nil, err
		}

		chunkEvents, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (event, error) {
			e := event{ChunkID: c.id}
			var kind int16
			err := r.Scan(&e.ID, &e.TopicID, &e.NamespaceID, &kind, &e.InsertedAt, &e.Payload)
			e.Kind = v2.EventKind(kind)
			return e, err
		})

		if err != nil {
			return nil, err
		}

		events = append(events, chunkEvents...)
	}

	sort.Slice(events, func(i, j int) bool { return events[i].ID < events[j].ID })

	return events, nil
}

func byTopic(events []event) map[uuid.UUID][]event {
	topics := make(map[uuid.UUID][]event)

	for _, e := range events {
		topics[e.TopicID] = append(topics[e.TopicID], e)
	}

	return topics
}

// version is the part of a v2_task_version row the fold may read: properties of the version.
type version struct {
	revision        int64
	name            string
	scheduleTimeout time.Duration
}

func readVersions(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID) (map[uuid.UUID]version, error) {
	rows, err := pool.Query(ctx, `
		SELECT id, revision, name, (extract(epoch FROM schedule_timeout) * 1000000)::bigint
		FROM v2_task_version WHERE tenant_id = $1`, tenantID)

	if err != nil {
		return nil, err
	}

	defer rows.Close()

	res := map[uuid.UUID]version{}

	for rows.Next() {
		var (
			id     uuid.UUID
			v      version
			micros int64
		)

		if err := rows.Scan(&id, &v.revision, &v.name, &micros); err != nil {
			return nil, err
		}

		v.scheduleTimeout = time.Duration(micros) * time.Microsecond
		res[id] = v
	}

	return res, rows.Err()
}

// row is a view row as column name -> canonical text, nil for NULL.
type row map[string]*string

// underivable marks a column the fold cannot give from the events or the named version.
var underivable = new(string)

type column struct {
	name string
	// expr selects the column as the canonical text fold produces
	expr string
	json bool
	// approx: microseconds compared within scheduleTimeoutSlack
	approx bool
}

func col(name string) column { return column{name: name, expr: name + "::text"} }

func jsonCol(name string) column { return column{name: name, expr: name + "::text", json: true} }

func isSet(name string) column {
	return column{name: name, expr: fmt.Sprintf("(%s IS NOT NULL)::text", name)}
}

func approxMicros(name string) column {
	return column{name: name, expr: fmt.Sprintf("(extract(epoch FROM %s) * 1000000)::bigint::text", name), approx: true}
}

type view struct {
	table   string
	columns []column
	key     func(row) string
}

var activeView = view{
	table: "v2_active_runs",
	columns: []column{
		col("tenant_id"), col("namespace"), col("last_event_id"), col("chunk_ranges"), col("id"),
		col("task_version_id"), col("status"), col("root_task_id"), col("parent_task_id"), col("child_index"),
		col("child_key"), col("display_name"), col("action_id"), col("queue"), col("priority"), col("sticky"),
		col("desired_worker_id"), jsonCol("desired_worker_labels"), col("concurrency_keys"),
		col("concurrency_max_runs"), col("rate_limit_keys"), col("rate_limit_units"), col("batch_key"),
		approxMicros("schedule_timeout_at"), col("idempotency_key"), col("triggering_event_id"),
		col("created_event_id"), jsonCol("additional_metadata"), col("retry_count"), col("app_retry_count"),
		col("internal_retry_count"), col("retry_after"), col("worker_id"), col("batch_id"), col("assigned_at"),
		isSet("started_at"), col("timeout_at"),
	},
	key: func(r row) string { return *r["id"] },
}

var finalizedView = view{
	table: "v2_finalized_runs",
	columns: []column{
		col("tenant_id"), col("namespace"), col("last_event_id"), col("chunk_ranges"), col("id"),
		col("task_version_id"), col("status"), col("root_task_id"), col("parent_task_id"), col("child_index"),
		col("child_key"), col("display_name"), col("retry_count"), col("worker_id"), isSet("started_at"),
		col("error_message"), col("created_event_id"), col("finalized_event_id"),
	},
	key: func(r row) string { return *r["id"] },
}

var durableView = view{
	table: "v2_durable_log_view",
	columns: []column{
		col("tenant_id"), col("namespace"), col("last_event_id"), col("chunk_ranges"), col("task_id"),
		col("invocation_count"), col("latest_node_id"), col("latest_branch_id"), col("latest_satisfied_order"),
		jsonCol("snapshot"), col("snapshot_event_id"),
	},
	key: func(r row) string { return *r["task_id"] },
}

var waitView = view{
	table: "v2_wait_condition",
	columns: []column{
		col("tenant_id"), col("namespace"), col("last_event_id"), col("chunk_ranges"), col("task_id"),
		col("durable_node_id"), col("kind"), col("or_group_id"), col("action"), col("readable_data_key"),
		col("expression"), col("event_key"), col("wait_for_task_id"), col("sleep_until"),
	},
	key: func(r row) string { return waitKey(r["task_id"], r["durable_node_id"], r["wait_for_task_id"]) },
}

func waitKey(task, node, waitFor *string) string {
	s := func(p *string) string {
		if p == nil {
			return "NULL"
		}
		return *p
	}

	return s(task) + " node " + s(node) + " waiting on " + s(waitFor)
}

// topicOf is the topic a view row belongs to: the task whose events project it.
func (v view) topicOf(r row) uuid.UUID {
	name := "id"

	if v.table == durableView.table || v.table == waitView.table {
		name = "task_id"
	}

	return uuid.MustParse(*r[name])
}

func readView(ctx context.Context, pool *pgxpool.Pool, v view, tenantID uuid.UUID) (map[string]row, error) {
	exprs := make([]string, len(v.columns))

	for i, c := range v.columns {
		exprs[i] = c.expr
	}

	rows, err := pool.Query(ctx, fmt.Sprintf(`SELECT %s FROM %s WHERE tenant_id = $1`, strings.Join(exprs, ", "), v.table), tenantID)

	if err != nil {
		return nil, err
	}

	defer rows.Close()

	res := make(map[string]row)

	for rows.Next() {
		vals := make([]*string, len(v.columns))
		dest := make([]any, len(v.columns))

		for i := range vals {
			dest[i] = &vals[i]
		}

		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}

		r := make(row, len(v.columns))

		for i, c := range v.columns {
			r[c.name] = vals[i]
		}

		res[v.key(r)] = r
	}

	return res, rows.Err()
}

// projection is the views of one topic as its events give them.
type projection struct {
	active, finalized, durable row
	waits                      map[string]row
}

func str(s string) *string { return &s }

func optUUID(u *uuid.UUID) *string {
	if u == nil {
		return nil
	}

	return str(u.String())
}

func i64(i int64) *string { return str(strconv.FormatInt(i, 10)) }

// chunkRanges formats a set of chunk ids as Postgres prints an int8range[] of consecutive runs.
func chunkRanges(chunks map[int64]bool) *string {
	ids := make([]int64, 0, len(chunks))

	for id := range chunks {
		ids = append(ids, id)
	}

	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	var parts []string

	for i := 0; i < len(ids); {
		j := i

		for j+1 < len(ids) && ids[j+1] == ids[j]+1 {
			j++
		}

		parts = append(parts, fmt.Sprintf(`"[%d,%d)"`, ids[i], ids[j]+1))
		i = j + 1
	}

	return str("{" + strings.Join(parts, ",") + "}")
}

// world is what the fold of one topic may read besides the topic's own events: the versions, and
// the TASK_CREATED header of each topic (a parent's wait names its child's version through it).
type world struct {
	tenantID uuid.UUID
	versions map[uuid.UUID]version
	created  map[uuid.UUID]*taskCreated
}

// versionName is the name of the version a TASK_CREATED header names, while the row is still at
// that revision.
func (w world) versionName(h *taskCreated) *string {
	v, ok := w.versions[h.TaskVersionID]

	if !ok || v.revision != h.Revision {
		return underivable
	}

	return str(v.name)
}

// fold projects one topic's events, which must be sorted by id and already decoded.
func fold(w world, topic uuid.UUID, events []event, headers []any) projection {
	p := projection{waits: make(map[string]row)}

	var (
		taskChunks    = map[int64]bool{}
		durableChunks = map[int64]bool{}
		ns            string
	)

	touchTask := func(e event) {
		taskChunks[e.ChunkID] = true
		p.active["last_event_id"] = i64(e.ID)
		p.active["chunk_ranges"] = chunkRanges(taskChunks)
	}

	touchDurable := func(e event) {
		durableChunks[e.ChunkID] = true
		p.durable["last_event_id"] = i64(e.ID)
		p.durable["chunk_ranges"] = chunkRanges(durableChunks)
	}

	for i, e := range events {
		switch h := headers[i].(type) {
		case *taskCreated:
			if p.active != nil || p.finalized != nil {
				continue
			}

			ns = h.Namespace

			var trigger *uuid.UUID

			if h.Trigger != nil {
				trigger = &h.Trigger.EventID
			}

			deadline := underivable

			if v, ok := w.versions[h.TaskVersionID]; ok && v.revision == h.Revision {
				deadline = i64(e.InsertedAt.Add(v.scheduleTimeout).UnixMicro())
			}

			p.active = row{
				"tenant_id": str(w.tenantID.String()), "namespace": str(h.Namespace), "id": str(topic.String()),
				"task_version_id": str(h.TaskVersionID.String()), "status": str("QUEUED"),
				"root_task_id": underivable, "parent_task_id": optUUID(h.ParentTaskID),
				"child_index": underivable, "child_key": underivable, "display_name": w.versionName(h),
				"action_id": str(h.ActionID), "queue": str(h.Queue), "priority": i64(int64(h.Priority)),
				"sticky": str(h.Sticky), "desired_worker_id": optUUID(h.DesiredWorker),
				"desired_worker_labels": nil, "concurrency_keys": nil, "concurrency_max_runs": nil,
				"rate_limit_keys": nil, "rate_limit_units": nil, "batch_key": nil,
				"schedule_timeout_at": deadline, "idempotency_key": nil, "triggering_event_id": optUUID(trigger),
				"created_event_id": i64(e.ID), "additional_metadata": underivable, "retry_count": str("0"),
				"app_retry_count": str("0"), "internal_retry_count": str("0"), "retry_after": nil, "worker_id": nil,
				"batch_id": nil, "assigned_at": nil, "started_at": str("false"), "timeout_at": nil,
			}
			touchTask(e)

			if h.SlotType == v2.SlotTypeDurable {
				p.durable = row{
					"tenant_id": str(w.tenantID.String()), "namespace": str(h.Namespace), "task_id": str(topic.String()),
					"invocation_count": str("0"), "latest_node_id": str("0"), "latest_branch_id": str("0"),
					"latest_satisfied_order": str("0"), "snapshot": nil, "snapshot_event_id": nil,
				}
				touchDurable(e)
			}

		case *taskReport:
			if p.active == nil {
				continue
			}

			touchTask(e)

			if e.Kind == v2.EventKindTaskStarted {
				p.active["status"] = str("RUNNING")
				p.active["started_at"] = str("true")
				continue
			}

			a := p.active
			status := map[v2.EventKind]string{
				v2.EventKindTaskCompleted: "COMPLETED", v2.EventKindTaskFailed: "FAILED", v2.EventKindTaskCancelled: "CANCELLED",
			}[e.Kind]

			p.finalized = row{
				"tenant_id": a["tenant_id"], "namespace": a["namespace"], "last_event_id": a["last_event_id"],
				"chunk_ranges": a["chunk_ranges"], "id": a["id"], "task_version_id": a["task_version_id"],
				"status": str(status), "root_task_id": a["root_task_id"], "parent_task_id": a["parent_task_id"],
				"child_index": a["child_index"], "child_key": a["child_key"], "display_name": a["display_name"],
				"retry_count": a["retry_count"], "worker_id": a["worker_id"], "started_at": a["started_at"],
				"error_message": h.Error, "created_event_id": a["created_event_id"], "finalized_event_id": i64(e.ID),
			}
			p.active = nil
			p.durable = nil
			p.waits = map[string]row{}

		case *durableEntry:
			if p.durable == nil {
				continue
			}

			if e.Kind == v2.EventKindDurableEntryCreated {
				p.durable["latest_node_id"] = i64(h.NodeID)
				p.durable["invocation_count"] = i64(int64(h.InvocationCount))
				touchDurable(e)

				readable := underivable

				if child, ok := w.created[h.TaskID]; ok {
					readable = w.versionName(child)
				}

				wc := row{
					"tenant_id": str(w.tenantID.String()), "namespace": str(ns), "task_id": str(topic.String()),
					"last_event_id": i64(e.ID), "chunk_ranges": chunkRanges(map[int64]bool{e.ChunkID: true}),
					"durable_node_id": i64(h.NodeID), "kind": str("TASK_COMPLETION"), "or_group_id": str(h.TaskID.String()),
					"action": str("QUEUE"), "readable_data_key": readable, "expression": nil, "event_key": nil,
					"wait_for_task_id": str(h.TaskID.String()), "sleep_until": nil,
				}
				p.waits[waitView.key(wc)] = wc

				continue
			}

			order, _ := strconv.ParseInt(*p.durable["latest_satisfied_order"], 10, 64)
			p.durable["latest_satisfied_order"] = i64(order + 1)
			touchDurable(e)
			delete(p.waits, waitKey(str(topic.String()), i64(h.NodeID), str(h.TaskID.String())))

		case *userEvent:
		}
	}

	return p
}

// checkReplay rebuilds the tenant's views from its events and compares them with the tables.
func checkReplay(ctx context.Context, t *testing.T, pool *pgxpool.Pool, tenantID uuid.UUID) {
	t.Helper()

	events, err := readEvents(ctx, pool, tenantID)

	if err != nil {
		t.Fatalf("replay: could not read the log: %v", err)
	}

	versions, err := readVersions(ctx, pool, tenantID)

	if err != nil {
		t.Fatalf("replay: could not read the task versions: %v", err)
	}

	var namespaceID int64

	if err := pool.QueryRow(ctx, `SELECT id FROM v2_tenant_partition WHERE tenant_id = $1 AND namespace = $2`, tenantID, namespace).Scan(&namespaceID); err != nil {
		t.Fatalf("replay: could not read the namespace's surrogate: %v", err)
	}

	topics := byTopic(events)
	r := newReport(t, "replay")

	want := map[string]map[string]row{
		activeView.table: {}, finalizedView.table: {}, durableView.table: {}, waitView.table: {},
	}

	// topics whose events do not all decode cannot be folded; their rows are not compared. One
	// example is shown per kind.
	undecoded := map[uuid.UUID]bool{}
	decodeFailures := map[string]int{}
	decodeExamples := map[string]string{}
	decoded := map[uuid.UUID][]any{}
	w := world{tenantID: tenantID, versions: versions, created: map[uuid.UUID]*taskCreated{}}

	topicIDs := make([]uuid.UUID, 0, len(topics))

	for id := range topics {
		topicIDs = append(topicIDs, id)
	}

	sort.Slice(topicIDs, func(i, j int) bool { return topics[topicIDs[i]][0].ID < topics[topicIDs[j]][0].ID })

	for _, topic := range topicIDs {
		evs := topics[topic]
		headers := make([]any, len(evs))

		for i, e := range evs {
			if e.NamespaceID != namespaceID {
				r.fail("topic %s event %s carries namespace_id %d, the namespace's is %d", topic, e, e.NamespaceID, namespaceID)
			}

			h, err := decode(e)

			if err != nil {
				undecoded[topic] = true

				if decodeFailures[kindName(e.Kind)]++; decodeFailures[kindName(e.Kind)] == 1 {
					decodeExamples[kindName(e.Kind)] = fmt.Sprintf("topic %s event %s: %v; topic events %s", topic, e, err, describe(evs))
				}

				continue
			}

			headers[i] = h

			if c, ok := h.(*taskCreated); ok && w.created[topic] == nil {
				w.created[topic] = c
			}
		}

		decoded[topic] = headers
	}

	for _, topic := range topicIDs {
		if undecoded[topic] {
			continue
		}

		p := fold(w, topic, topics[topic], decoded[topic])

		if p.active != nil {
			want[activeView.table][topic.String()] = p.active
		}

		if p.finalized != nil {
			want[finalizedView.table][topic.String()] = p.finalized
		}

		if p.durable != nil {
			want[durableView.table][topic.String()] = p.durable
		}

		for k, wc := range p.waits {
			want[waitView.table][k] = wc
		}
	}

	if len(undecoded) > 0 {
		kinds := make([]string, 0, len(decodeExamples))

		for k := range decodeExamples {
			kinds = append(kinds, k)
		}

		sort.Strings(kinds)

		r.fail("%d of %d topics not compared because a header does not decode; failures by kind: %v",
			len(undecoded), len(topics), decodeFailures)

		for _, k := range kinds {
			r.fail("header does not decode (first of %d %s): %s", decodeFailures[k], k, decodeExamples[k])
		}
	}

	// underivable columns are reported once per view and column
	type gap struct {
		rows, nonNull int
		example       string
	}

	gaps := map[string]*gap{}
	// column mismatches by view and column, so that a capped report still says what it hid
	diffs := map[string]int{}
	var gapKeys []string

	for _, v := range []view{activeView, finalizedView, durableView, waitView} {
		have, err := readView(ctx, pool, v, tenantID)

		if err != nil {
			t.Fatalf("replay: could not read %s: %v", v.table, err)
		}

		keys := map[string]bool{}

		for k := range have {
			keys[k] = true
		}

		for k := range want[v.table] {
			keys[k] = true
		}

		sorted := make([]string, 0, len(keys))

		for k := range keys {
			sorted = append(sorted, k)
		}

		sort.Strings(sorted)

		for _, k := range sorted {
			wr, hr := want[v.table][k], have[k]

			var topic uuid.UUID

			if hr != nil {
				topic = v.topicOf(hr)
			} else {
				topic = v.topicOf(wr)
			}

			if undecoded[topic] {
				continue
			}

			evs := describe(topics[topic])

			switch {
			case hr == nil:
				r.fail("%s row %s: the log gives a row, the view has none; topic events %s", v.table, k, evs)
			case wr == nil:
				r.fail("%s row %s: the view has a row the log does not give; topic events %s", v.table, k, evs)
			default:
				for _, c := range v.columns {
					if wr[c.name] == underivable {
						gk := v.table + "." + c.name
						g := gaps[gk]

						if g == nil {
							g = &gap{example: fmt.Sprintf("row %s has %s", k, show(hr[c.name]))}
							gaps[gk] = g
							gapKeys = append(gapKeys, gk)
						}

						g.rows++

						if hr[c.name] != nil {
							g.nonNull++
						}

						continue
					}

					if !sameValue(c, wr[c.name], hr[c.name]) {
						diffs[v.table+"."+c.name]++
						r.fail("%s row %s column %s: the log gives %s, the view has %s; topic events %s",
							v.table, k, c.name, show(wr[c.name]), show(hr[c.name]), evs)
					}
				}
			}
		}
	}

	if len(diffs) > 0 {
		t.Errorf("replay: column mismatches by view and column (all, uncapped): %v", diffs)
	}

	// reported apart from the row diffs, so that neither hides the other
	gr := newReport(t, "replay")

	for _, gk := range gapKeys {
		g := gaps[gk]
		gr.fail("%s is in neither the topic's events nor the version its TASK_CREATED names: %d rows not derivable, %d of them non-NULL in the view; e.g. %s",
			gk, g.rows, g.nonNull, g.example)
	}

	r.done()
	gr.done()
}

func sameValue(c column, a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}

	if c.approx {
		x, errX := strconv.ParseInt(*a, 10, 64)
		y, errY := strconv.ParseInt(*b, 10, 64)

		if errX != nil || errY != nil {
			return false
		}

		d := time.Duration(x-y) * time.Microsecond

		return d < scheduleTimeoutSlack && d > -scheduleTimeoutSlack
	}

	if !c.json {
		return *a == *b
	}

	var x, y any

	if json.Unmarshal([]byte(*a), &x) != nil || json.Unmarshal([]byte(*b), &y) != nil {
		return *a == *b
	}

	return reflect.DeepEqual(x, y)
}

func show(s *string) string {
	if s == nil {
		return "NULL"
	}

	return strconv.Quote(*s)
}

// report collects the failures of one invariant and prints a bounded number of them.
type report struct {
	t         *testing.T
	invariant string
	count     int
}

const maxReported = 25

func newReport(t *testing.T, invariant string) *report {
	return &report{t: t, invariant: invariant}
}

func (r *report) fail(format string, args ...any) {
	r.t.Helper()
	r.count++

	if r.count <= maxReported {
		r.t.Errorf("%s: "+format, append([]any{r.invariant}, args...)...)
	}
}

func (r *report) done() {
	r.t.Helper()

	if r.count > maxReported {
		r.t.Errorf("%s: %d more violations not shown (%d in all)", r.invariant, r.count-maxReported, r.count)
	}
}
