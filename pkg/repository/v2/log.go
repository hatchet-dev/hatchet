package v2

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// EventLog is the append side of the event log. The ingestion layer's writes go through it, so
// that an implementation that forwards to the scheduler can replace the one that writes Postgres.
type EventLog interface {
	// Append queues the insert of one framed event of the topic onto p, into the chunk of place,
	// keyed by place.TenantNamespaceID (the row has no tenant). The handle reads the row back once the
	// batch is sent; that row is what the wake-up carries. The first append on p makes the batch
	// take its transaction id ahead of the insert (Pipeline.takeTransactionID).
	Append(ctx context.Context, p *Pipeline, place Placement, topicID uuid.UUID, kind EventKind, payload []byte) *AppendedEvent
	// AppendWhileWaiting is Append onto the topic of a durable task that is waiting on the writer,
	// conditional on that task's durable log row still existing in the batch's transaction. A task
	// that is already final gets no event (its final event stays the last of its topic); the handle
	// then reads back Skipped instead of a row.
	AppendWhileWaiting(ctx context.Context, p *Pipeline, place Placement, tenantID, topicID uuid.UUID, kind EventKind, payload []byte) *AppendedEvent
	// AppendWhileAssigned is Append onto a task's own topic, conditional on the task's active row
	// being ASSIGNED in the batch's transaction: how TASK_STARTED is written, so that a task has one.
	// A task that is already running gets no event; the handle then reads back Skipped.
	AppendWhileAssigned(ctx context.Context, p *Pipeline, place Placement, tenantID, topicID uuid.UUID, kind EventKind, payload []byte) *AppendedEvent
}

// AppendedEvent is the handle of one queued event insert.
type AppendedEvent struct {
	EventRow
	// Skipped is set by Read when a conditional append inserted nothing.
	Skipped bool
	read    func() (int64, time.Time, error)
	// conditional appends read no row back when their condition did not hold
	conditional bool
}

// Read reads back id and inserted_at. It must be called after the pipeline is sent, in queue
// order with the pipeline's other reads.
func (e *AppendedEvent) Read() error {
	id, insertedAt, err := e.read()

	if err != nil {
		if e.conditional && errors.Is(err, pgx.ErrNoRows) {
			e.Skipped = true
			return nil
		}

		return err
	}

	e.ID = id
	e.InsertedAt = insertedAt

	return nil
}

// eventLog appends to the active chunk table of the namespace's partition.
type eventLog struct {
	*sharedRepository
}

func newEventLog(shared *sharedRepository) EventLog {
	return &eventLog{sharedRepository: shared}
}

func (l *eventLog) Append(ctx context.Context, p *Pipeline, place Placement, topicID uuid.UUID, kind EventKind, payload []byte) *AppendedEvent {
	p.takeTransactionID()

	res := l.queries.InsertEvent(ctx, p.Chunk(place.ChunkID), []sqlcv2.InsertEventParams{{
		TenantNamespaceID: place.TenantNamespaceID,
		TopicID:           topicID,
		Kind:              int16(kind),
		Payload:           payload,
	}})

	e := newAppendedEvent(place, topicID, kind, payload)
	e.read = readInserted(res.QueryRow)

	return e
}

func (l *eventLog) AppendWhileWaiting(ctx context.Context, p *Pipeline, place Placement, tenantID, topicID uuid.UUID, kind EventKind, payload []byte) *AppendedEvent {
	p.takeTransactionID()

	res := l.queries.InsertEventWhileWaiting(ctx, p.Chunk(place.ChunkID), []sqlcv2.InsertEventWhileWaitingParams{{
		TenantNamespaceID: place.TenantNamespaceID,
		TopicID:           topicID,
		Kind:              int16(kind),
		Payload:           payload,
		TenantID:          tenantID,
	}})

	e := newAppendedEvent(place, topicID, kind, payload)
	e.conditional = true
	e.read = readInserted(res.QueryRow)

	return e
}

// insertedRow is the id and instant an event insert returns, whichever query inserted it.
type insertedRow interface {
	~struct {
		ID         int64              `json:"id"`
		InsertedAt pgtype.Timestamptz `json:"inserted_at"`
	}
}

// readInserted reads an event insert's row once its batch has run.
func readInserted[R insertedRow](queryRow func(func(int, *R, error))) func() (int64, time.Time, error) {
	return func() (id int64, insertedAt time.Time, err error) {
		queryRow(func(_ int, row *R, rowErr error) {
			if rowErr != nil {
				err = rowErr
				return
			}

			r := sqlcv2.InsertEventRow(*row)
			id, insertedAt = r.ID, r.InsertedAt.Time
		})

		return id, insertedAt, err
	}
}

func (l *eventLog) AppendWhileAssigned(ctx context.Context, p *Pipeline, place Placement, tenantID, topicID uuid.UUID, kind EventKind, payload []byte) *AppendedEvent {
	p.takeTransactionID()

	res := l.queries.InsertEventWhileAssigned(ctx, p.Chunk(place.ChunkID), []sqlcv2.InsertEventWhileAssignedParams{{
		TenantNamespaceID: place.TenantNamespaceID,
		TopicID:           topicID,
		Kind:              int16(kind),
		Payload:           payload,
		TenantID:          tenantID,
	}})

	e := newAppendedEvent(place, topicID, kind, payload)
	e.conditional = true

	e.read = func() (id int64, insertedAt time.Time, err error) {
		res.QueryRow(func(_ int, row *sqlcv2.InsertEventWhileAssignedRow, rowErr error) {
			if rowErr != nil {
				err = rowErr
				return
			}

			id, insertedAt = row.ID, row.InsertedAt.Time
		})

		return id, insertedAt, err
	}

	return e
}

func newAppendedEvent(place Placement, topicID uuid.UUID, kind EventKind, payload []byte) *AppendedEvent {
	// a payload that is not framed has no header for the wake-up to carry
	header, _ := HeaderOf(payload)

	return &AppendedEvent{EventRow: EventRow{TenantNamespaceID: place.TenantNamespaceID, TopicID: topicID, Kind: kind, Header: header, ChunkID: place.ChunkID}}
}
