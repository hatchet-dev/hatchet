package v2

import (
	"context"
	"errors"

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
