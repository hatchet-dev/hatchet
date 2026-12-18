package v2

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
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
	pubsub msgqueue.PubSub
	l      *zerolog.Logger
	// tenantID is the namespace's tenant, for the message envelope only; the rows do not carry it
	tenantID uuid.UUID
	place    Placement
	events   []*AppendedEvent
	// queue, when set, publishes it packed with the process's other wake-ups
	queue *wakeQueue
}

func (r *viewController) newWakeup(tenantID uuid.UUID, place Placement) *wakeup {
	return &wakeup{pubsub: r.pubsub, l: r.l, tenantID: tenantID, place: place, queue: r.wakes}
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

// publish sends the wake-up. Call it only once the batch has committed. It returns at once: the
// publish itself runs on its own goroutine, off the caller's path, because on Postgres pub/sub a
// publish is a round trip (SELECT pg_notify) and the caller is an RPC response or the hand-off of
// a satisfied entry to its worker. The scheduler takes a wake-up in any order (observe, and the
// pointer rule), and a wake-up that is lost is the tail's to recover, as before.
func (w *wakeup) publish(ctx context.Context) {
	if w.pubsub == nil || len(w.rows()) == 0 {
		return
	}

	if w.queue != nil {
		w.queue.add(w.tenantID, w.place.PartitionID, w.rows())
		return
	}

	// the RPC's context ends with its response; the publish outlives it, bounded on its own
	ctx = context.WithoutCancel(ctx)

	go func() {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		w.send(ctx)
	}()
}

// rows is the batch's written events, in id order.
func (w *wakeup) rows() []EventRow {
	rows := make([]EventRow, len(w.events))

	for i, e := range w.events {
		rows[i] = e.EventRow
	}

	return rows
}

// send publishes the wake-up synchronously.
func (w *wakeup) send(ctx context.Context) {
	rows := w.rows()

	// one payload: the batch's rows, in id order
	msg, err := msgqueue.NewTenantMessage(w.tenantID, msgqueue.MsgIDV2Events, true, false, rows)

	if err != nil {
		w.l.Error().Err(err).Msg("v2: could not encode wake-up")
		return
	}

	if err := w.pubsub.Pub(ctx, msgqueue.V2PartitionTopic(w.place.PartitionID), msg); err != nil {
		w.l.Warn().Err(err).Int16("partition_id", w.place.PartitionID).Msg("v2: could not publish wake-up")
		return
	}

	w.l.Debug().Int16("partition_id", w.place.PartitionID).Int("events", len(rows)).Int64("first_event_id", rows[0].ID).Msg("v2: published wake-up")
}
