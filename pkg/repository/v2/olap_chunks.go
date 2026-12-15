package v2

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/sync/errgroup"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// The per-chunk reads of the log behind the API's GET and LIST paths (05b-olap-core.md, events from
// the log): a task's activity is its topic replayed over the chunks of its span, a user event is the
// USER_EVENT_RECEIVED row of its own topic, the user events list is a backward walk of each
// namespace's key range in the chunks whose time window overlaps the request. One ChunkReader call
// reads one chunk; the caller fans the chunks out, a few at a time in parallel, and merges in Go.
// The Postgres reader below serves a chunk whose rows are still in Postgres (OPEN, CLOSING, SEALED,
// UPLOADED). A chunk in state COLD_STORAGE is in the object store only, which this base cannot read: the
// reader answers ErrChunkOffloaded, and the list paths truncate at that chunk (the retention boundary
// of what is readable). The object-store reader of the offload branch plugs in behind this interface.

// ChunkReader reads one chunk of the log.
type ChunkReader interface {
	// ReadUserEvents is a namespace's user events (USER_EVENT_RECEIVED) in the chunk whose id lies
	// in [q.From, q.To), newest first, at most q.Limit, headers only, with q's filters applied.
	ReadUserEvents(ctx context.Context, chunk Chunk, tenantNamespaceID int64, q UserEventQuery) ([]EventRow, error)
	// CountUserEvents is how many ReadUserEvents would return without its limit, counting at most q.Limit.
	CountUserEvents(ctx context.Context, chunk Chunk, tenantNamespaceID int64, q UserEventQuery) (int64, error)
	// ReadTopic is a topic's events in the chunk, in id order, headers and bodies.
	ReadTopic(ctx context.Context, chunk Chunk, tenantNamespaceID int64, topicID uuid.UUID) ([]LogEvent, error)
	// ReadEvent is one event by primary key, nil when the chunk has no such row.
	ReadEvent(ctx context.Context, chunk Chunk, tenantNamespaceID int64, topicID uuid.UUID, eventID int64) (*LogEvent, error)
}

// Chunk is one chunk of a partition's log as the readers see it: where its rows are and the window
// of time they were written in.
type Chunk struct {
	ID          int64
	PartitionID int16
	State       sqlcv2.V2ChunkState
	// OpenedAt is when the chunk became the partition's active chunk; zero when unknown
	OpenedAt time.Time
	// ClosedAt is when it stopped being active; nil while it is open
	ClosedAt *time.Time
}

// Retained says the chunk's rows are in Postgres.
func (c Chunk) Retained() bool {
	return c.State == sqlcv2.V2ChunkStateOPEN || c.State == sqlcv2.V2ChunkStateCLOSING || c.State == sqlcv2.V2ChunkStateSEALED || c.State == sqlcv2.V2ChunkStateUPLOADED
}

// chunkSlack widens a chunk's window either side: a writer whose placement cache has not seen a roll
// writes to the previous chunk through the seal grace (30 s), and an event's UUIDv7 is minted when
// its push arrives, before the triggers are resolved and the batch is committed, which a bulk push
// under load can stretch to seconds. The slack is the bound assumed on that lag; a chunk at the edge
// of a window costs one empty range probe, so it is generous.
const chunkSlack = 5 * time.Minute

// window is the span of time the chunk's events can carry in their UUIDv7 ids: opened to closed (now
// while open), widened by the slack. A chunk whose opening is unknown is taken to overlap anything.
func (c Chunk) window(now time.Time) (from, to time.Time, known bool) {
	if c.OpenedAt.IsZero() {
		return time.Time{}, time.Time{}, false
	}

	to = now

	if c.ClosedAt != nil {
		to = *c.ClosedAt
	}

	return c.OpenedAt.Add(-chunkSlack), to.Add(chunkSlack), true
}

// overlaps says the chunk can hold an event whose time is in [from, to).
func (c Chunk) overlaps(from, to, now time.Time) bool {
	wf, wt, known := c.window(now)

	if !known {
		return true
	}

	return wf.Before(to) && wt.After(from)
}

// LogEvent is one row of the log as a reader returns it, with its framed payload (header and body).
type LogEvent struct {
	ID         int64
	TopicID    uuid.UUID
	Kind       EventKind
	InsertedAt time.Time
	Payload    []byte
	ChunkID    int64
}

// UserEventQuery is what a user events read asks of one chunk: the id range (= time range, the id
// being the event's UUIDv7), the optional filters on the header, and the cap.
type UserEventQuery struct {
	// From and To bound the event id: [From, To)
	From, To uuid.UUID
	// EventIDs, when set, restricts the read to these ids
	EventIDs []uuid.UUID
	// Keys, when set, is the event key filter
	Keys []string
	// Metadata, when set, is a JSON object every pair of which must be in the event's additional_metadata
	Metadata []byte
	// Limit is the most rows a read returns, or counts
	Limit int
}

// ErrChunkOffloaded is a reader's answer for a chunk whose rows are not where it can read them: in
// the object store only (COLD_STORAGE), or gone (EXPIRED).
type ErrChunkOffloaded struct {
	ChunkID int64
	State   sqlcv2.V2ChunkState
}

func (e *ErrChunkOffloaded) Error() string {
	return fmt.Sprintf("chunk %d is %s: its events are not in Postgres", e.ChunkID, e.State)
}

// IsChunkOffloaded says the error is a reader's ErrChunkOffloaded.
func IsChunkOffloaded(err error) bool {
	var e *ErrChunkOffloaded

	return errors.As(err, &e)
}

// pgChunkReader is the ChunkReader of the chunks whose rows are in Postgres, on db (the pool, or a
// transaction when a caller needs one snapshot).
type pgChunkReader struct {
	db      sqlcv2.DBTX
	queries *sqlcv2.Queries
}

func (r *olapRepository) chunkReader(db sqlcv2.DBTX) ChunkReader {
	return &pgChunkReader{db: db, queries: r.queries}
}

// check refuses a chunk whose rows are not in Postgres.
func (p *pgChunkReader) check(chunk Chunk) error {
	if !chunk.Retained() {
		return &ErrChunkOffloaded{ChunkID: chunk.ID, State: chunk.State}
	}

	return nil
}

// gone maps a probe of a chunk table dropped since the chunk list was read (42P01) to ErrChunkOffloaded.
func (p *pgChunkReader) gone(chunk Chunk, err error) error {
	if isMissingTable(err) {
		return &ErrChunkOffloaded{ChunkID: chunk.ID, State: sqlcv2.V2ChunkStateCOLDSTORAGE}
	}

	return err
}

func (p *pgChunkReader) params(tenantNamespaceID int64, q UserEventQuery) sqlcv2.ReadUserEventsParams {
	return sqlcv2.ReadUserEventsParams{
		TenantNamespaceID: tenantNamespaceID,
		TopicFrom:         q.From,
		TopicTo:           q.To,
		Kind:              int16(EventKindUserEventReceived),
		EventIds:          nullUUIDs(q.EventIDs),
		Keys:              nullStrings(q.Keys),
		Metadata:          q.Metadata,
		RowLimit:          int32(q.Limit), // nolint:gosec
	}
}

func (p *pgChunkReader) ReadUserEvents(ctx context.Context, chunk Chunk, tenantNamespaceID int64, q UserEventQuery) ([]EventRow, error) {
	if err := p.check(chunk); err != nil {
		return nil, err
	}

	rows, err := p.queries.ReadUserEvents(ctx, sqlcv2.ChunkDB(p.db, chunk.ID), p.params(tenantNamespaceID, q))

	if err != nil {
		return nil, fmt.Errorf("could not read the user events of chunk %d: %w", chunk.ID, p.gone(chunk, err))
	}

	out := make([]EventRow, 0, len(rows))

	for _, row := range rows {
		out = append(out, eventRowOf(row.ID, tenantNamespaceID, row.TopicID, int16(EventKindUserEventReceived), row.InsertedAt.Time, row.Header, chunk.ID))
	}

	return out, nil
}

func (p *pgChunkReader) CountUserEvents(ctx context.Context, chunk Chunk, tenantNamespaceID int64, q UserEventQuery) (int64, error) {
	if err := p.check(chunk); err != nil {
		return 0, err
	}

	rp := p.params(tenantNamespaceID, q)
	n, err := p.queries.CountUserEvents(ctx, sqlcv2.ChunkDB(p.db, chunk.ID), sqlcv2.CountUserEventsParams(rp))

	if err != nil {
		return 0, fmt.Errorf("could not count the user events of chunk %d: %w", chunk.ID, p.gone(chunk, err))
	}

	return n, nil
}

func (p *pgChunkReader) ReadTopic(ctx context.Context, chunk Chunk, tenantNamespaceID int64, topicID uuid.UUID) ([]LogEvent, error) {
	if err := p.check(chunk); err != nil {
		return nil, err
	}

	rows, err := p.queries.ReadTopicEvents(ctx, sqlcv2.ChunkDB(p.db, chunk.ID), sqlcv2.ReadTopicEventsParams{TenantNamespaceID: tenantNamespaceID, TopicID: topicID})

	if err != nil {
		return nil, fmt.Errorf("could not read topic %s in chunk %d: %w", topicID, chunk.ID, p.gone(chunk, err))
	}

	out := make([]LogEvent, 0, len(rows))

	for _, row := range rows {
		out = append(out, LogEvent{ID: row.ID, TopicID: topicID, Kind: EventKind(row.Kind), InsertedAt: row.InsertedAt.Time, Payload: row.Payload, ChunkID: chunk.ID})
	}

	return out, nil
}

func (p *pgChunkReader) ReadEvent(ctx context.Context, chunk Chunk, tenantNamespaceID int64, topicID uuid.UUID, eventID int64) (*LogEvent, error) {
	if err := p.check(chunk); err != nil {
		return nil, err
	}

	row, err := p.queries.GetEvent(ctx, sqlcv2.ChunkDB(p.db, chunk.ID), sqlcv2.GetEventParams{TenantNamespaceID: tenantNamespaceID, TopicID: topicID, ID: eventID})

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}

		return nil, fmt.Errorf("could not read event %d of %s in chunk %d: %w", eventID, topicID, chunk.ID, p.gone(chunk, err))
	}

	return &LogEvent{ID: row.ID, TopicID: row.TopicID, Kind: EventKind(row.Kind), InsertedAt: row.InsertedAt.Time, Payload: row.Payload, ChunkID: chunk.ID}, nil
}

// defaultChunkParallelism is how many chunks a read fans out to at once when the repository is not
// told otherwise (V2OLAPChunkParallelism).
const defaultChunkParallelism = 10

// eachChunk runs fn for every chunk, parallelism at a time; the first error cancels the rest and is
// returned. fn gets the chunk's index so results land in order.
func (r *olapRepository) eachChunk(ctx context.Context, chunks []Chunk, fn func(ctx context.Context, i int, c Chunk) error) error {
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(max(r.chunkParallelism, 1))

	for i, c := range chunks {
		g.Go(func() error { return fn(gctx, i, c) })
	}

	return g.Wait()
}

// chunkOf is a chunk table row as the readers see it.
func chunkOf(id int64, partitionID int16, state sqlcv2.V2ChunkState, openedAt, closedAt pgtype.Timestamptz) Chunk {
	c := Chunk{ID: id, PartitionID: partitionID, State: state}

	if openedAt.Valid {
		c.OpenedAt = openedAt.Time
	}

	if closedAt.Valid {
		t := closedAt.Time
		c.ClosedAt = &t
	}

	return c
}

// spanChunks is the chunks a run's events can be in, oldest first, every state: the row's own chunk
// list when it has one (a core view row's ranges are exact), else the retained-or-not span of its
// partition from the chunk before created_chunk_id through the one after finalized_chunk_id, or every
// later chunk while the run is live (resolveChunks has the reasoning).
func (r *olapRepository) spanChunks(ctx context.Context, db sqlcv2.DBTX, run *RunRow) ([]Chunk, error) {
	rows, err := r.queries.ListChunksOfPartitionsFrom(ctx, db, sqlcv2.ListChunksOfPartitionsFromParams{PartitionIds: []int16{chunkPartition(run.CreatedChunkID)}, FromChunkID: run.CreatedChunkID - 1})

	if err != nil {
		return nil, fmt.Errorf("could not list the run's chunks: %w", err)
	}

	var out []Chunk

	for _, row := range rows {
		if run.Chunks != nil {
			if !slices.Contains(run.Chunks, row.ID) {
				continue
			}
		} else if run.FinalizedChunkID != nil && row.ID > *run.FinalizedChunkID+1 {
			continue
		}

		out = append(out, chunkOf(row.ID, row.PartitionID, row.State, row.OpenedAt, row.ClosedAt))
	}

	return out, nil
}

// noteOffloaded logs, once per process, that a read met the boundary of what this base can read.
func (r *olapRepository) noteOffloaded(chunkID int64, what string) {
	r.offloadedOnce.Do(func() {
		r.l.Warn().Int64("chunk_id", chunkID).Msgf("v2 olap: %s reach into a chunk whose events are no longer in Postgres; older %s are offloaded and not served on this build", what, what)
	})
}
