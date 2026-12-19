package v2

import (
	"context"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// Read reads back id and inserted_at. It must be called after the pipeline is sent, in queue
// order with the pipeline's other reads.
func (e *AppendedEvent) Read() error {
	var err error

	if e.guarded != nil {
		found, err := e.guarded(e)
		e.missing = !found

		return err
	}

	e.res.QueryRow(func(_ int, row *sqlcv2.InsertEventRow, rowErr error) {
		if rowErr != nil {
			err = rowErr
			return
		}

		e.ID, e.InsertedAt = row.ID, row.InsertedAt.Time
	})

	return err
}

func newEventLog(shared *sharedRepository) EventLog {
	return &eventLog{sharedRepository: shared}
}

func (l *eventLog) Append(ctx context.Context, p *Pipeline, place Placement, topicID uuid.UUID, kind EventKind, payload []byte) *AppendedEvent {
	p.takeTransactionID()

	e := newAppendedEvent(place, topicID, kind, payload)

	e.res = l.queries.InsertEvent(ctx, p.GenericChunk(place.ChunkID), []sqlcv2.InsertEventParams{{
		TenantNamespaceID: place.TenantNamespaceID,
		TopicID:           topicID,
		Kind:              int16(kind),
		Payload:           payload,
	}})

	return e
}

func newAppendedEvent(place Placement, topicID uuid.UUID, kind EventKind, payload []byte) *AppendedEvent {
	// a payload that is not framed has no header for the wake-up to carry
	header, _ := HeaderOf(payload)

	return &AppendedEvent{EventRow: EventRow{TenantNamespaceID: place.TenantNamespaceID, TopicID: topicID, Kind: kind, Header: header, ChunkID: place.ChunkID}}
}
