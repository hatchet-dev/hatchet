package v2

import (
	"context"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// EventLog is the append side of the event log. The ingestion layer's writes go through it, so
// that an implementation that forwards to the scheduler can replace the one that writes Postgres.
type EventLog interface {
	// Append queues the insert of one event of the topic onto p, into the chunk of place.
	Append(ctx context.Context, p *Pipeline, place Placement, tenantID, topicID uuid.UUID, kind EventKind, payload []byte)
}

// eventLog appends to the active chunk table of the namespace's partition.
type eventLog struct {
	*sharedRepository
}

func newEventLog(shared *sharedRepository) EventLog {
	return &eventLog{sharedRepository: shared}
}

func (l *eventLog) Append(ctx context.Context, p *Pipeline, place Placement, tenantID, topicID uuid.UUID, kind EventKind, payload []byte) {
	if payload == nil {
		payload = []byte{}
	}

	l.queries.InsertEvent(ctx, p.Chunk(place.ChunkID), []sqlcv2.InsertEventParams{{
		TenantID: tenantID,
		TopicID:  topicID,
		Kind:     int16(kind),
		Payload:  payload,
	}})
}
