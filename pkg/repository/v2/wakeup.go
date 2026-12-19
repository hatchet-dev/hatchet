package v2

import (
	"context"

	"github.com/google/uuid"
)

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
