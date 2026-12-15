package v2

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// The cold side of the OLAP readers (06-offload.md): the ChunkReader the API's reads use serves a
// chunk whose rows are in Postgres through pgChunkReader and a chunk whose Postgres copy is gone
// (COLD_STORAGE) from its object through the object-store reader, so the retention boundary the list
// paths truncate at (ErrChunkOffloaded) is the end of the object store, not of Postgres.
type coldChunkReader struct {
	pg   ChunkReader
	cold *chunkReader
}

func withColdReads(pg ChunkReader, cold *chunkReader) ChunkReader {
	return &coldChunkReader{pg: pg, cold: cold}
}

// offloaded maps the cold reader's errors to the readers' boundary error: no object store, no
// object yet (the chunk is not where it was said to be) or a tombstone.
func offloaded(chunk Chunk, err error) error {
	switch {
	case err == nil:
		return nil
	case isColdErr(err, ErrChunkExpired):
		return &ErrChunkOffloaded{ChunkID: chunk.ID, State: sqlcv2.V2ChunkStateEXPIRED}
	case isColdErr(err, ErrChunkNotOffloaded), isColdErr(err, ErrNoObjectStore):
		return &ErrChunkOffloaded{ChunkID: chunk.ID, State: chunk.State}
	}

	return err
}

func isColdErr(err, target error) bool {
	return errors.Is(err, target)
}

// useCold says the Postgres reader could not serve the chunk (it is COLD_STORAGE, or its table went
// between the chunk list and the probe) and the object store is the place to look.
func useCold(err error) bool {
	return IsChunkOffloaded(err)
}

func (c *coldChunkReader) ReadUserEvents(ctx context.Context, chunk Chunk, tenantNamespaceID int64, q UserEventQuery) ([]EventRow, error) {
	if chunk.Retained() {
		rows, err := c.pg.ReadUserEvents(ctx, chunk, tenantNamespaceID, q)

		if err == nil || !useCold(err) {
			return rows, err
		}
	}

	events, err := c.coldUserEvents(ctx, chunk, tenantNamespaceID, q)

	if err != nil {
		return nil, err
	}

	if q.Limit > 0 && len(events) > q.Limit {
		events = events[:q.Limit]
	}

	return events, nil
}

func (c *coldChunkReader) CountUserEvents(ctx context.Context, chunk Chunk, tenantNamespaceID int64, q UserEventQuery) (int64, error) {
	if chunk.Retained() {
		n, err := c.pg.CountUserEvents(ctx, chunk, tenantNamespaceID, q)

		if err == nil || !useCold(err) {
			return n, err
		}
	}

	events, err := c.coldUserEvents(ctx, chunk, tenantNamespaceID, q)

	if err != nil {
		return 0, err
	}

	if q.Limit > 0 && len(events) > q.Limit {
		return int64(q.Limit), nil
	}

	return int64(len(events)), nil
}

// coldUserEvents is the user events of the namespace's topic range in the chunk's object, newest
// first, with q's header filters applied in Go (the Postgres reader applies them in SQL).
func (c *coldChunkReader) coldUserEvents(ctx context.Context, chunk Chunk, tenantNamespaceID int64, q UserEventQuery) ([]EventRow, error) {
	events, err := c.cold.ReadNamespace(ctx, chunk.ID, tenantNamespaceID, q.From, q.To, []EventKind{EventKindUserEventReceived}, 0)

	if err != nil {
		return nil, offloaded(chunk, err)
	}

	var filter map[string]json.RawMessage

	if len(q.Metadata) > 0 {
		if err := json.Unmarshal(q.Metadata, &filter); err != nil {
			return nil, err
		}
	}

	out := make([]EventRow, 0, len(events))

	for i := len(events) - 1; i >= 0; i-- {
		ev := events[i]

		if len(q.EventIDs) > 0 && !slices.Contains(q.EventIDs, ev.TopicID) {
			continue
		}

		hdr, err := HeaderOf(ev.Payload)

		if err != nil {
			continue
		}

		if len(q.Keys) > 0 || len(filter) > 0 {
			var h UserEventHeader

			if json.Unmarshal(hdr, &h) != nil {
				continue
			}

			if len(q.Keys) > 0 && !slices.Contains(q.Keys, h.Key) {
				continue
			}

			if len(filter) > 0 && !jsonContains(h.AdditionalMetadata, filter) {
				continue
			}
		}

		out = append(out, eventRowOf(ev.ID, ev.TenantNamespaceID, ev.TopicID, int16(ev.Kind), ev.InsertedAt, hdr, chunk.ID))
	}

	return out, nil
}

// jsonContains is jsonb's @> for an object filter: every pair of the filter is in the document.
func jsonContains(doc []byte, filter map[string]json.RawMessage) bool {
	var have map[string]json.RawMessage

	if json.Unmarshal(doc, &have) != nil {
		return false
	}

	for k, want := range filter {
		got, ok := have[k]

		if !ok {
			return false
		}

		var a, b any

		if json.Unmarshal(got, &a) != nil || json.Unmarshal(want, &b) != nil || !reflect.DeepEqual(a, b) {
			return false
		}
	}

	return true
}

func (c *coldChunkReader) ReadTopic(ctx context.Context, chunk Chunk, tenantNamespaceID int64, topicID uuid.UUID) ([]LogEvent, error) {
	if chunk.Retained() {
		rows, err := c.pg.ReadTopic(ctx, chunk, tenantNamespaceID, topicID)

		if err == nil || !useCold(err) {
			return rows, err
		}
	}

	events, err := c.cold.ReadTopic(ctx, chunk.ID, tenantNamespaceID, topicID, nil)

	if err != nil {
		return nil, offloaded(chunk, err)
	}

	out := make([]LogEvent, 0, len(events))

	for _, ev := range events {
		out = append(out, LogEvent{ID: ev.ID, TopicID: ev.TopicID, Kind: ev.Kind, InsertedAt: ev.InsertedAt, Payload: ev.Payload, ChunkID: chunk.ID})
	}

	return out, nil
}

func (c *coldChunkReader) ReadEvent(ctx context.Context, chunk Chunk, tenantNamespaceID int64, topicID uuid.UUID, eventID int64) (*LogEvent, error) {
	if chunk.Retained() {
		row, err := c.pg.ReadEvent(ctx, chunk, tenantNamespaceID, topicID, eventID)

		if err == nil || !useCold(err) {
			return row, err
		}
	}

	ev, err := c.cold.ReadEvent(ctx, chunk.ID, tenantNamespaceID, topicID, eventID)

	if err != nil {
		return nil, offloaded(chunk, err)
	}

	if ev == nil {
		return nil, nil
	}

	return &LogEvent{ID: ev.ID, TopicID: ev.TopicID, Kind: ev.Kind, InsertedAt: ev.InsertedAt, Payload: ev.Payload, ChunkID: chunk.ID}, nil
}
