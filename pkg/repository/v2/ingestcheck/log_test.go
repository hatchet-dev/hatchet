//go:build !e2e && !load && !rampup && !integration

package ingestcheck

import (
	"context"
	"encoding/binary"
	"fmt"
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
	v2.EventKindWorkerRegistered:         "WORKER_REGISTERED",
	v2.EventKindWorkerHeartbeat:          "WORKER_HEARTBEAT",
}

func kindName(k v2.EventKind) string {
	if n, ok := kindNames[k]; ok {
		return n
	}

	return fmt.Sprintf("KIND_%d", k)
}

func isFinal(k v2.EventKind) bool {
	return k == v2.EventKindTaskCompleted || k == v2.EventKindTaskFailed || k == v2.EventKindTaskCancelled || k == v2.EventKindTaskSkipped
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

// fields decodes an event's JSON header.
func fields(e event) (map[string]any, error) {
	h, err := header(e.Payload)

	if err != nil {
		return nil, err
	}

	v, err := decodeJSON(h)

	if err != nil {
		return nil, fmt.Errorf("event %s header %s: %w", e, strconv.Quote(string(h)), err)
	}

	m, ok := v.(map[string]any)

	if !ok {
		return nil, fmt.Errorf("event %s header %s is not an object", e, strconv.Quote(string(h)))
	}

	return m, nil
}

// readEvents reads every event of the tenant's namespace from the chunk tables of its namespace's partition,
// ordered by id.
func readEvents(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID) ([]event, error) {
	rows, err := pool.Query(ctx, `
		SELECT c.id, c.table_name, p.id
		FROM v2_tenant_namespace p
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
		rows, err := pool.Query(ctx, fmt.Sprintf(`SELECT id, topic_id, tenant_namespace_id, kind, inserted_at, payload FROM %s WHERE tenant_namespace_id = $1`, pgx.Identifier{c.table}.Sanitize()), c.namespaceID)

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
