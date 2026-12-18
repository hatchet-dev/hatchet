package v2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// ErrStreamNotFound: no stream has the name in the namespace.
var ErrStreamNotFound = errors.New("stream topic not found")

// StreamGapError: a producer's sequence skipped past the next one the stream expects from it.
type StreamGapError struct {
	ProducerID      string
	LastSeq, GotSeq int64
}

func (e *StreamGapError) Error() string {
	return fmt.Sprintf("producer %s skipped a sequence number: last stored %d, got %d", e.ProducerID, e.LastSeq, e.GotSeq)
}

// StreamAddress is a stream: its name in a namespace of its own, which is no tenant namespace.
type StreamAddress struct {
	Namespace, Topic string
}

// StreamPublish is a producer's next messages to a stream, from FirstSeq on.
type StreamPublish struct {
	StreamAddress
	ProducerID string
	FirstSeq   int64
	Messages   []StreamMessageBody
}

// StreamMessageBody is a message's payload, or the ref of one uploaded on its own, with the
// uploaded payload's size (what the ref stands for; the usage counts it as published).
type StreamMessageBody struct {
	Payload    []byte
	PayloadRef string
	RefSize    int64
}

// StreamMessageHeader is STREAM_MESSAGE's.
type StreamMessageHeader struct {
	Offset      int64     `json:"offset"`
	ProducerID  string    `json:"producer_id"`
	ProducerSeq int64     `json:"producer_seq"`
	PayloadRef  string    `json:"payload_ref,omitempty"`
	At          time.Time `json:"at"`
}

// StreamCursor is where a reader is: after the message at Offset, which is the event EventID of
// the stream's topic. Its string form is opaque to clients.
type StreamCursor struct {
	Offset, EventID int64
}

func (c StreamCursor) String() string {
	return fmt.Sprintf("v2:%d:%d", c.Offset, c.EventID)
}

func ParseStreamCursor(raw string) (StreamCursor, error) {
	parts := strings.Split(raw, ":")

	if len(parts) != 3 || parts[0] != "v2" {
		return StreamCursor{}, fmt.Errorf("invalid stream cursor %q", raw)
	}

	offset, err := strconv.ParseInt(parts[1], 10, 64)

	if err != nil {
		return StreamCursor{}, fmt.Errorf("invalid stream cursor %q", raw)
	}

	eventID, err := strconv.ParseInt(parts[2], 10, 64)

	if err != nil {
		return StreamCursor{}, fmt.Errorf("invalid stream cursor %q", raw)
	}

	return StreamCursor{Offset: offset, EventID: eventID}, nil
}

// StreamEntry is a stored message as a reader gets it.
type StreamEntry struct {
	Cursor     StreamCursor
	Payload    []byte
	PayloadRef string
	CreatedAt  time.Time
}

// StreamState is a stream's row: its topic, and where its messages are.
type StreamState struct {
	TopicID         uuid.UUID
	Chunks          []int64
	LastOffset      int64
	LastEventID     int64
	Start           StreamCursor
	LastPublishedAt time.Time
}

// PublishStream stores a producer's messages on the stream, created on its first publish, and
// returns the payload bytes it stored (an inline payload's length, a reference's RefSize). A message
// at or below the producer's last stored sequence is a retry, and is skipped (and not counted).
func (r *viewController) PublishStream(ctx context.Context, tenantID uuid.UUID, pub StreamPublish) (int64, error) {
	// a stream's events are on the tenant's default namespace: its own namespace is part of its name
	place, err := r.partitions.Resolve(ctx, tenantID, DefaultNamespace)

	if err != nil {
		return 0, err
	}

	topicID, err := uuid.NewV7()

	if err != nil {
		return 0, err
	}

	var (
		fresh    []StreamMessageBody
		firstSeq int64
		offset   int64
		stored   int64
	)

	op := &writeOp{}

	op.prepare = func(ctx context.Context, db sqlcv2.DBTX, _ *lockedRows) error {
		row, err := r.queries.LockStreamForPublish(ctx, db, sqlcv2.LockStreamForPublishParams{TenantID: tenantID, Namespace: pub.Namespace, TopicID: topicID, Name: pub.Topic})

		if err != nil {
			return fmt.Errorf("could not lock the stream: %w", err)
		}

		topicID = row.TopicID

		lastSeq, err := r.queries.GetStreamProducerSeq(ctx, db, sqlcv2.GetStreamProducerSeqParams{TopicID: topicID, ProducerID: pub.ProducerID})

		switch {
		case errors.Is(err, pgx.ErrNoRows):
			lastSeq = pub.FirstSeq - 1
		case err != nil:
			return err
		}

		skip := max(lastSeq-pub.FirstSeq+1, 0)

		if skip >= int64(len(pub.Messages)) {
			return nil
		}

		if firstSeq = pub.FirstSeq + skip; firstSeq != lastSeq+1 {
			return &StreamGapError{ProducerID: pub.ProducerID, LastSeq: lastSeq, GotSeq: firstSeq}
		}

		fresh = pub.Messages[skip:]

		last, err := r.queries.AdvanceStream(ctx, db, sqlcv2.AdvanceStreamParams{TopicID: topicID, N: int64(len(fresh))})

		if err != nil {
			return err
		}

		offset = last - int64(len(fresh))

		return r.queries.PutStreamProducerSeq(ctx, db, sqlcv2.PutStreamProducerSeqParams{TopicID: topicID, ProducerID: pub.ProducerID, LastSeq: firstSeq + int64(len(fresh)) - 1})
	}

	op.queue = func(_ *lockedRows, p *Pipeline, w *wakeup) error {
		if len(fresh) == 0 {
			return nil
		}

		now := time.Now()

		for i, m := range fresh {
			header := StreamMessageHeader{Offset: offset + int64(i) + 1, ProducerID: pub.ProducerID, ProducerSeq: firstSeq + int64(i), PayloadRef: m.PayloadRef, At: now}

			if err := w.append(ctx, r.log, p, topicID, EventKindStreamMessage, header, m.Payload); err != nil {
				return err
			}

			stored += int64(len(m.Payload)) + m.RefSize
		}

		r.queries.UpdateStreamPointer(ctx, p.DB(), []sqlcv2.UpdateStreamPointerParams{{EventSequence: place.EventSequence, ChunkID: place.ChunkID, TopicID: topicID}})

		return nil
	}

	if err := r.one(ctx, tenantID, place, op); err != nil {
		return 0, err
	}

	return stored, nil
}

// GetStream reads a stream's row.
func (r *viewController) GetStream(ctx context.Context, tenantID uuid.UUID, addr StreamAddress) (*StreamState, error) {
	row, err := r.queries.GetStream(ctx, r.pool, sqlcv2.GetStreamParams{TenantID: tenantID, Namespace: addr.Namespace, Name: addr.Topic})

	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrStreamNotFound
	}

	if err != nil {
		return nil, err
	}

	st := &StreamState{
		TopicID:         row.TopicID,
		LastOffset:      row.LastOffset,
		LastEventID:     row.LastEventID,
		Start:           StreamCursor{Offset: row.StartingOffset, EventID: row.StartingEventID},
		LastPublishedAt: row.LastPublishedAt.Time,
	}

	for _, rg := range row.ChunkRanges {
		for c := rg.Lower.Int64; c < rg.Upper.Int64; c++ {
			st.Chunks = append(st.Chunks, c)
		}
	}

	return st, nil
}

// ReadStream reads up to limit of the stream's messages after the cursor, in order.
func (r *viewController) ReadStream(ctx context.Context, tenantID uuid.UUID, st *StreamState, after StreamCursor, limit int) ([]StreamEntry, error) {
	place, err := r.partitions.Resolve(ctx, tenantID, DefaultNamespace)

	if err != nil {
		return nil, err
	}

	var out []StreamEntry

	for _, chunk := range st.Chunks {
		if len(out) >= limit {
			break
		}

		rows, err := r.queries.ListTopicEventsAfter(ctx, sqlcv2.ChunkDB(r.pool, chunk), sqlcv2.ListTopicEventsAfterParams{
			TenantNamespaceID: place.TenantNamespaceID,
			TopicID:           st.TopicID,
			AfterID:           after.EventID,
			Lim:               int32(limit - len(out)), // nolint: gosec // bounded by the caller's page
		})

		if err != nil {
			return nil, fmt.Errorf("could not read the stream's chunk %d: %w", chunk, err)
		}

		for _, ev := range rows {
			if EventKind(ev.Kind) != EventKindStreamMessage {
				continue
			}

			header, err := HeaderOf(ev.Payload)

			if err != nil {
				return nil, err
			}

			body, err := BodyOf(ev.Payload)

			if err != nil {
				return nil, err
			}

			var h StreamMessageHeader

			if err := json.Unmarshal(header, &h); err != nil {
				return nil, err
			}

			out = append(out, StreamEntry{
				Cursor:     StreamCursor{Offset: h.Offset, EventID: ev.ID},
				Payload:    body,
				PayloadRef: h.PayloadRef,
				CreatedAt:  ev.InsertedAt.Time,
			})
		}
	}

	return out, nil
}

// ResetStream starts the readers without a cursor after the given message, else after the stream's
// last one.
func (r *viewController) ResetStream(ctx context.Context, tenantID uuid.UUID, addr StreamAddress, at *StreamCursor) error {
	topicID, err := uuid.NewV7()

	if err != nil {
		return err
	}

	params := sqlcv2.ResetStreamParams{TenantID: tenantID, Namespace: addr.Namespace, TopicID: topicID, Name: addr.Topic}

	if at != nil {
		params.Offset = pgtype.Int8{Int64: at.Offset, Valid: true}
		params.EventID = pgtype.Int8{Int64: at.EventID, Valid: true}
	}

	_, err = r.queries.ResetStream(ctx, r.pool, params)

	return err
}
