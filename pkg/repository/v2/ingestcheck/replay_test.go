//go:build !e2e && !load && !rampup && !integration

package ingestcheck

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	v2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// The replay check: the event log is the source of truth, so every view row must be derivable
// from the events alone. fold rebuilds the views of one topic from its events, written from that
// rule and the view columns in sql/schema/v2.sql; it shares no code with the ingestion layer.
//
// Projection rules, per event kind, applied in event id order:
//   TASK_CREATED     creates the active row (status QUEUED, columns from the payload, the scheduler's
//                    columns at their defaults) and, for a durable task, its durable log row.
//   TASK_STARTED     active row: status RUNNING, started_at set.
//   TASK_COMPLETED,  the active row moves to the finalized view with the final status, the
//   TASK_FAILED      failure's message and finalized_event_id; the durable log row and the task's
//                    wait conditions are deleted.
//   DURABLE_ENTRY_   durable log row: latest_node_id, invocation_count; a TASK_COMPLETION wait
//   CREATED          condition for the entry.
//   DURABLE_ENTRY_   durable log row: latest_satisfied_order; the entry's wait condition is deleted.
//   SATISFIED
//   USER_EVENT_      no view row.
//   RECEIVED
// An event whose row does not exist (any event after the task's final one) changes nothing.
// last_event_id and chunk_ranges of a row cover the events applied to that row: the lifecycle
// events for the task rows, TASK_CREATED and the DURABLE_* events for the durable log row.
//
// Columns not compared: finalized_at (finalized view) and registered_at (wait condition) are the
// DB clock at write time; v2_wait_condition.id is an identity. started_at is compared by
// nullness only: the view takes it from the DB clock when the start is written.

type event struct {
	ChunkID int64
	ID      int64
	TopicID uuid.UUID
	Kind    v2.EventKind
	Payload []byte
}

var kindNames = map[v2.EventKind]string{
	v2.EventKindTaskCreated:              "TASK_CREATED",
	v2.EventKindTaskQueued:               "TASK_QUEUED",
	v2.EventKindTaskAssigned:             "TASK_ASSIGNED",
	v2.EventKindTaskStarted:              "TASK_STARTED",
	v2.EventKindTaskCompleted:            "TASK_COMPLETED",
	v2.EventKindTaskFailed:               "TASK_FAILED",
	v2.EventKindTaskCancelled:            "TASK_CANCELLED",
	v2.EventKindTaskRequeued:             "TASK_REQUEUED",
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

// readEvents reads every event of the tenant from the chunk tables of its namespace's partition,
// ordered by id.
func readEvents(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID) ([]event, error) {
	rows, err := pool.Query(ctx, `
		SELECT c.id, c.table_name
		FROM v2_tenant_partition p
		JOIN v2_stream_chunk c ON c.partition_id = p.partition_id
		WHERE p.tenant_id = $1 AND p.namespace = $2 AND to_regclass(c.table_name) IS NOT NULL`, tenantID, namespace)

	if err != nil {
		return nil, err
	}

	type chunk struct {
		id    int64
		table string
	}

	chunks, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (chunk, error) {
		var c chunk
		return c, r.Scan(&c.id, &c.table)
	})

	if err != nil {
		return nil, err
	}

	var events []event

	for _, c := range chunks {
		rows, err := pool.Query(ctx, fmt.Sprintf(`SELECT id, topic_id, kind, payload FROM %s WHERE tenant_id = $1`, pgx.Identifier{c.table}.Sanitize()), tenantID)

		if err != nil {
			return nil, err
		}

		chunkEvents, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (event, error) {
			e := event{ChunkID: c.id}
			var kind int16
			err := r.Scan(&e.ID, &e.TopicID, &kind, &e.Payload)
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

// row is a view row as column name -> canonical text, nil for NULL.
type row map[string]*string

type column struct {
	name string
	// expr selects the column as the canonical text fold produces
	expr string
	json bool
}

func col(name string) column { return column{name: name, expr: name + "::text"} }

func jsonCol(name string) column { return column{name: name, expr: name + "::text", json: true} }

func isSet(name string) column {
	return column{name: name, expr: fmt.Sprintf("(%s IS NOT NULL)::text", name)}
}

func epochMicros(name string) column {
	return column{name: name, expr: fmt.Sprintf("(extract(epoch FROM %s) * 1000000)::bigint::text", name)}
}

type view struct {
	table   string
	columns []column
	key     func(row) string
}

var activeView = view{
	table: "v2_active_tasks_view",
	columns: []column{
		col("id"), col("tenant_id"), col("namespace"), col("config_id"), col("status"), col("root_task_id"),
		col("parent_task_id"), col("child_index"), col("child_key"), col("display_name"), col("action_id"),
		col("queue"), col("priority"), col("sticky"), col("desired_worker_id"), jsonCol("desired_worker_labels"),
		col("concurrency_keys"), col("concurrency_max_runs"), col("rate_limit_keys"), col("rate_limit_units"),
		col("batch_key"), epochMicros("schedule_timeout_at"), col("idempotency_key"), col("triggering_event_id"),
		col("created_event_id"), jsonCol("additional_metadata"), col("retry_count"), col("app_retry_count"),
		col("internal_retry_count"), col("retry_after"), col("worker_id"), col("batch_id"), col("assigned_at"),
		isSet("started_at"), col("timeout_at"), col("last_event_id"), col("chunk_ranges"),
	},
	key: func(r row) string { return *r["id"] },
}

var finalizedView = view{
	table: "v2_finalized_tasks_view",
	columns: []column{
		col("id"), col("tenant_id"), col("namespace"), col("config_id"), col("status"), col("root_task_id"),
		col("parent_task_id"), col("child_index"), col("child_key"), col("display_name"), col("retry_count"),
		col("worker_id"), isSet("started_at"), col("error_message"), col("created_event_id"),
		col("finalized_event_id"), jsonCol("additional_metadata"), col("last_event_id"), col("chunk_ranges"),
	},
	key: func(r row) string { return *r["id"] },
}

var durableView = view{
	table: "v2_durable_log_view",
	columns: []column{
		col("task_id"), col("tenant_id"), col("namespace"), col("invocation_count"), col("latest_node_id"),
		col("latest_branch_id"), col("latest_satisfied_order"), jsonCol("snapshot"), col("snapshot_event_id"),
		col("last_event_id"), col("chunk_ranges"),
	},
	key: func(r row) string { return *r["task_id"] },
}

var waitView = view{
	table: "v2_wait_condition",
	columns: []column{
		col("tenant_id"), col("namespace"), col("task_id"), col("durable_node_id"), col("kind"), col("or_group_id"),
		col("action"), col("readable_data_key"), col("expression"), col("event_key"), col("wait_for_task_id"),
		col("sleep_until"),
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

func optStr(s *string) *string { return s }

func optUUID(u *uuid.UUID) *string {
	if u == nil {
		return nil
	}

	return str(u.String())
}

func optInt32(i *int32) *string {
	if i == nil {
		return nil
	}

	return str(strconv.FormatInt(int64(*i), 10))
}

func optJSON(b json.RawMessage) *string {
	if len(b) == 0 {
		return nil
	}

	return str(string(b))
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

// fold projects one topic's events, which must be sorted by id and already decoded.
func fold(tenantID, topic uuid.UUID, events []event, payloads []v2.EventPayload) projection {
	p := projection{waits: make(map[string]row)}

	var (
		taskChunks    = map[int64]bool{}
		durableChunks = map[int64]bool{}
		namespace     string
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
		switch pl := payloads[i].(type) {
		case *v2.TaskCreatedPayload:
			if p.active != nil || p.finalized != nil {
				continue
			}

			namespace = pl.Namespace

			p.active = row{
				"id": str(topic.String()), "tenant_id": str(tenantID.String()), "namespace": str(pl.Namespace),
				"config_id": str(pl.ConfigID.String()), "status": str("QUEUED"), "root_task_id": str(pl.RootTaskID.String()),
				"parent_task_id": optUUID(pl.ParentTaskID), "child_index": optInt32(pl.ChildIndex), "child_key": optStr(pl.ChildKey),
				"display_name": str(pl.DisplayName), "action_id": str(pl.ActionID), "queue": str(pl.Queue),
				"priority": i64(int64(pl.Priority)), "sticky": str("NONE"), "desired_worker_id": nil,
				"desired_worker_labels": nil, "concurrency_keys": nil, "concurrency_max_runs": nil, "rate_limit_keys": nil,
				"rate_limit_units": nil, "batch_key": nil, "schedule_timeout_at": i64(pl.ScheduleTimeoutAt.UnixMicro()),
				"idempotency_key": nil, "triggering_event_id": optUUID(pl.TriggeringEventID), "created_event_id": i64(e.ID),
				"additional_metadata": optJSON(pl.AdditionalMetadata), "retry_count": str("0"), "app_retry_count": str("0"),
				"internal_retry_count": str("0"), "retry_after": nil, "worker_id": nil, "batch_id": nil, "assigned_at": nil,
				"started_at": str("false"), "timeout_at": nil,
			}
			touchTask(e)

			if pl.IsDurable {
				p.durable = row{
					"task_id": str(topic.String()), "tenant_id": str(tenantID.String()), "namespace": str(pl.Namespace),
					"invocation_count": str("0"), "latest_node_id": str("0"), "latest_branch_id": str("0"),
					"latest_satisfied_order": str("0"), "snapshot": nil, "snapshot_event_id": nil,
				}
				touchDurable(e)
			}

		case *v2.TaskStartedPayload:
			if p.active == nil {
				continue
			}

			p.active["status"] = str("RUNNING")
			p.active["started_at"] = str("true")
			touchTask(e)

		case *v2.TaskCompletedPayload, *v2.TaskFailedPayload:
			if p.active == nil {
				continue
			}

			touchTask(e)

			a := p.active
			status, message := "COMPLETED", (*string)(nil)

			if failed, ok := pl.(*v2.TaskFailedPayload); ok {
				status, message = "FAILED", str(failed.ErrorMessage)
			}

			p.finalized = row{
				"id": a["id"], "tenant_id": a["tenant_id"], "namespace": a["namespace"], "config_id": a["config_id"],
				"status": str(status), "root_task_id": a["root_task_id"], "parent_task_id": a["parent_task_id"],
				"child_index": a["child_index"], "child_key": a["child_key"], "display_name": a["display_name"],
				"retry_count": a["retry_count"], "worker_id": a["worker_id"], "started_at": a["started_at"],
				"error_message": message, "created_event_id": a["created_event_id"], "finalized_event_id": i64(e.ID),
				"additional_metadata": a["additional_metadata"], "last_event_id": a["last_event_id"],
				"chunk_ranges": a["chunk_ranges"],
			}
			p.active = nil
			p.durable = nil
			p.waits = map[string]row{}

		case *v2.DurableEntryCreatedPayload:
			if p.durable == nil {
				continue
			}

			p.durable["latest_node_id"] = i64(pl.NodeID)
			p.durable["invocation_count"] = i64(int64(pl.InvocationCount))
			touchDurable(e)

			w := row{
				"tenant_id": str(tenantID.String()), "namespace": str(namespace), "task_id": str(topic.String()),
				"durable_node_id": i64(pl.NodeID), "kind": str("TASK_COMPLETION"), "or_group_id": str(pl.OrGroupID.String()),
				"action": str("QUEUE"), "readable_data_key": str(pl.ReadableDataKey), "expression": nil, "event_key": nil,
				"wait_for_task_id": str(pl.ChildTaskID.String()), "sleep_until": nil,
			}
			p.waits[waitView.key(w)] = w

		case *v2.DurableEntrySatisfiedPayload:
			if p.durable == nil {
				continue
			}

			p.durable["latest_satisfied_order"] = i64(pl.SatisfiedOrder)
			touchDurable(e)
			delete(p.waits, waitKey(str(topic.String()), i64(pl.NodeID), str(pl.ChildTaskID.String())))

		case *v2.UserEventReceivedPayload:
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

	topicIDs := make([]uuid.UUID, 0, len(topics))

	for id := range topics {
		topicIDs = append(topicIDs, id)
	}

	sort.Slice(topicIDs, func(i, j int) bool { return topics[topicIDs[i]][0].ID < topics[topicIDs[j]][0].ID })

	for _, topic := range topicIDs {
		evs := topics[topic]
		payloads := make([]v2.EventPayload, len(evs))

		for i, e := range evs {
			pl, err := v2.DecodePayload(e.Kind, e.Payload)

			if err != nil {
				undecoded[topic] = true

				if decodeFailures[kindName(e.Kind)]++; decodeFailures[kindName(e.Kind)] == 1 {
					decodeExamples[kindName(e.Kind)] = fmt.Sprintf("topic %s event %s: %v; payload %s; topic events %s",
						topic, e, err, truncate(e.Payload), describe(evs))
				}

				continue
			}

			payloads[i] = pl
		}

		if undecoded[topic] {
			continue
		}

		p := fold(tenantID, topic, evs, payloads)

		if p.active != nil {
			want[activeView.table][topic.String()] = p.active
		}

		if p.finalized != nil {
			want[finalizedView.table][topic.String()] = p.finalized
		}

		if p.durable != nil {
			want[durableView.table][topic.String()] = p.durable
		}

		for k, w := range p.waits {
			want[waitView.table][k] = w
		}
	}

	if len(undecoded) > 0 {
		kinds := make([]string, 0, len(decodeExamples))

		for k := range decodeExamples {
			kinds = append(kinds, k)
		}

		sort.Strings(kinds)

		r.fail("%d of %d topics not compared because a payload does not decode; failures by kind: %v",
			len(undecoded), len(topics), decodeFailures)

		for _, k := range kinds {
			r.fail("payload does not decode (first of %d %s): %s", decodeFailures[k], k, decodeExamples[k])
		}
	}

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
			w, h := want[v.table][k], have[k]

			var topic uuid.UUID

			if h != nil {
				topic = v.topicOf(h)
			} else {
				topic = v.topicOf(w)
			}

			if undecoded[topic] {
				continue
			}

			evs := describe(topics[topic])

			switch {
			case h == nil:
				r.fail("%s row %s: the log gives a row, the view has none; topic events %s", v.table, k, evs)
			case w == nil:
				r.fail("%s row %s: the view has a row the log does not give; topic events %s", v.table, k, evs)
			default:
				for _, c := range v.columns {
					if !sameValue(c, w[c.name], h[c.name]) {
						r.fail("%s row %s column %s: the log gives %s, the view has %s; topic events %s",
							v.table, k, c.name, show(w[c.name]), show(h[c.name]), evs)
					}
				}
			}
		}
	}

	r.done()
}

func sameValue(c column, a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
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

func truncate(b []byte) string {
	if len(b) > 120 {
		return strconv.Quote(string(b[:120])) + "..."
	}

	return strconv.Quote(string(b))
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
