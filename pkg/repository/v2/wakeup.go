package v2

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// EventRow is an event as a cursor read of the log returns it: the row without its body. The
// wake-up a writer publishes after its batch commits carries the batch's rows in this shape, and
// the scheduler applies them exactly as it applies rows it read from the log itself, routing each
// by its TenantNamespaceID. There is no tenant on the row: the tenant is the namespace's. ChunkID
// is the chunk the row was written to: a reader that wants the body (the run subscriptions, for a
// completed run's output) reads it there by primary key, with no lookup of the chunk.
type EventRow struct {
	ID                int64           `json:"id"`
	TenantNamespaceID int64           `json:"tenant_namespace_id"`
	TopicID           uuid.UUID       `json:"topic_id"`
	Kind              EventKind       `json:"kind"`
	InsertedAt        time.Time       `json:"inserted_at"`
	Header            json.RawMessage `json:"header"`
	ChunkID           int64           `json:"chunk_id"`
}

// wakeup is the message one write batch publishes once it has committed: the events the batch
// appended, on the subject of the partition they were written to. A batch is one namespace, so
// one partition. Delivery is best effort and nothing here retries: a lost wake-up is recovered by
// the scheduler's tail of the partition's log.
type wakeup struct {
	// tenantID is the namespace's tenant, for the message envelope only; the rows do not carry it
	tenantID uuid.UUID
	place    Placement
	events   []*AppendedEvent
	// queue publishes it packed with the process's other wake-ups; nil publishes nothing
	queue *wakeQueue
}

func (r *viewController) newWakeup(tenantID uuid.UUID, place Placement) *wakeup {
	return &wakeup{tenantID: tenantID, place: place, queue: r.wakes}
}

// append frames the header and the body, queues the event onto p and records it for the wake-up.
func (w *wakeup) append(ctx context.Context, log EventLog, p *Pipeline, topicID uuid.UUID, kind EventKind, header any, body []byte) error {
	payload, err := Frame(header, body)

	if err != nil {
		return err
	}

	w.events = append(w.events, log.Append(ctx, p, w.place, topicID, kind, payload))

	return nil
}

// publish queues the wake-up. Call it only once the batch has committed. It returns at once, as
// the caller is an RPC response or the hand-off of a satisfied entry to its worker. The scheduler
// takes a wake-up in any order (observe, and the pointer rule), and a wake-up that is lost is the
// tail's to recover.
func (w *wakeup) publish() {
	if w.queue == nil || len(w.events) == 0 {
		return
	}

	w.queue.add(w.tenantID, w.place.PartitionID, w.rows())
}

// rows is the batch's written events, in id order.
func (w *wakeup) rows() []EventRow {
	rows := make([]EventRow, len(w.events))

	for i, e := range w.events {
		rows[i] = e.EventRow
	}

	return rows
}
