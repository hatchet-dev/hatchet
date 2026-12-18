package v2

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// The reading half of the scheduling repository: the snapshot a partition's owner starts from, the
// batched cursor read of its namespaces' logs and the per-namespace checkpoint (event-sourced
// scheduler design 3.3, 4.4; from the prototype's LoadNamespace). Decisions are written by pass.go.

// NamespaceWorker is an UP worker as the scheduler rebuilds it from the views: ID is its public
// handle, TopicID its topic in the log (its events arrive under it).
type NamespaceWorker struct {
	ID               uuid.UUID
	TopicID          uuid.UUID
	ProcessID        uuid.UUID
	DurableProcessID *uuid.UUID
	Actions          []string
	Slots            map[string]int32
	Labels           []WorkerLabel
	LastEventID      int64
	// ProcessLive: the process holding the worker's action stream had a live lease at the snapshot.
	// A worker whose process is gone is stranded UP (nothing wrote its WORKER_DOWN) and the
	// scheduler downs it on its first pass.
	ProcessLive bool
}

// NamespaceSnapshot is everything a namespace's scheduler holds in memory, read from the views.
type NamespaceSnapshot struct {
	Runs    []*sqlcv2.ListActiveRunsByNamespaceRow
	Workers []*NamespaceWorker
	Waits   []*sqlcv2.ListWaitConditionsByNamespaceRow
	// WaitsUntil: every wait with a sleep due before it, or with an event condition, is in Waits
	WaitsUntil time.Time
	// Concurrency holds the runs' concurrency keys, by run then position
	Concurrency []*sqlcv2.ListActiveRunConcurrencyRow
	RateLimits  []*sqlcv2.ListRateLimitsByNamespaceRow
	// PausedVersions are the namespace's paused definitions
	PausedVersions []PausedTaskVersion
}

// PartitionSnapshot is one repeatable-read snapshot of a partition's namespaces, with the positions
// their cursors start from: Horizon is the partition sequence's last_value inside the snapshot, so
// every committed event with id <= Horizon is either in the views or in flight; Starts holds, by
// namespace, the position a predecessor's OWNER row left for it (absent when none: the cursor then
// starts a bounded distance below the horizon).
type PartitionSnapshot struct {
	Horizon int64
	Starts  map[int64]int64
	// Oldest is the position below which the partition's log is no longer in Postgres (the OLAP
	// writer's start for a namespace with no checkpoint); not read by the scheduler
	Oldest int64
	// Namespaces by v2_tenant_namespace.id
	Namespaces map[int64]*NamespaceSnapshot
}

// LoadSnapshot reads the horizon, each namespace's checkpoint and the views of the given namespaces
// of the partition in one REPEATABLE READ transaction (design 4.4, steps 1 to 4).
func (r *schedulerRepository) LoadSnapshot(ctx context.Context, partitionID int16, namespaces []Namespace, waitsUntil time.Time) (*PartitionSnapshot, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})

	if err != nil {
		return nil, err
	}

	defer tx.Rollback(ctx) // nolint:errcheck

	snap := &PartitionSnapshot{Starts: make(map[int64]int64, len(namespaces)), Namespaces: make(map[int64]*NamespaceSnapshot, len(namespaces))}

	if snap.Horizon, err = readHorizon(ctx, tx, partitionID); err != nil {
		return nil, err
	}

	starts, err := r.queries.ListNamespaceStarts(ctx, tx, partitionID)

	if err != nil {
		return nil, fmt.Errorf("could not read the checkpoints of partition %d: %w", partitionID, err)
	}

	for _, row := range starts {
		snap.Starts[row.TenantNamespaceID] = row.AppliedEventID
	}

	for _, ns := range namespaces {
		state, err := r.loadNamespace(ctx, tx, ns, waitsUntil)

		if err != nil {
			return nil, fmt.Errorf("could not load namespace %s/%s: %w", ns.TenantID, ns.Namespace, err)
		}

		snap.Namespaces[ns.ID] = state
	}

	return snap, tx.Commit(ctx)
}

// readHorizon reads the partition sequence's last_value inside tx: every committed event of the
// partition with a greater id was in flight at the snapshot.
func readHorizon(ctx context.Context, tx pgx.Tx, partitionID int16) (int64, error) {
	var horizon int64

	// the sequence name is derived from the partition id, never from input
	if err := tx.QueryRow(ctx, fmt.Sprintf("SELECT last_value FROM %s", sqlcv2.EventSequenceName(partitionID))).Scan(&horizon); err != nil {
		return 0, fmt.Errorf("could not read event sequence of partition %d: %w", partitionID, err)
	}

	return horizon, nil
}

// LoadFollowerStart is LoadSnapshot for an OLAP writer: the horizon and the position the
// namespaces' OLAP rows hold on the partition, no views (the writer has no memory to rebuild).
func (r *schedulerRepository) LoadFollowerStart(ctx context.Context, partitionID int16) (*PartitionSnapshot, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})

	if err != nil {
		return nil, err
	}

	defer tx.Rollback(ctx) // nolint:errcheck

	snap := &PartitionSnapshot{Starts: make(map[int64]int64)}

	if snap.Horizon, err = readHorizon(ctx, tx, partitionID); err != nil {
		return nil, err
	}

	starts, err := r.queries.ListOLAPNamespaceStarts(ctx, tx, partitionID)

	if err != nil {
		return nil, fmt.Errorf("could not read the OLAP checkpoints of partition %d: %w", partitionID, err)
	}

	for _, row := range starts {
		snap.Starts[row.TenantNamespaceID] = row.AppliedEventID
	}

	if snap.Oldest, err = r.queries.OldestRetainedEventID(ctx, tx, partitionID); err != nil {
		return nil, fmt.Errorf("could not read the oldest retained position of partition %d: %w", partitionID, err)
	}

	return snap, tx.Commit(ctx)
}

func (r *schedulerRepository) ListRetainedChunks(ctx context.Context, partitionID int16, afterID int64) ([]int64, error) {
	return r.queries.ListRetainedChunksFrom(ctx, r.pool, sqlcv2.ListRetainedChunksFromParams{PartitionID: partitionID, AfterID: afterID})
}

func (r *schedulerRepository) loadNamespace(ctx context.Context, tx pgx.Tx, ns Namespace, waitsUntil time.Time) (*NamespaceSnapshot, error) {
	runs, err := r.queries.ListActiveRunsByNamespace(ctx, tx, sqlcv2.ListActiveRunsByNamespaceParams{TenantID: ns.TenantID, TenantNamespaceID: ns.ID})

	if err != nil {
		return nil, fmt.Errorf("could not list active runs: %w", err)
	}

	concurrency, err := r.queries.ListActiveRunConcurrency(ctx, tx, sqlcv2.ListActiveRunConcurrencyParams{TenantID: ns.TenantID, TenantNamespaceID: ns.ID, Namespace: ns.Namespace})

	if err != nil {
		return nil, fmt.Errorf("could not list concurrency keys: %w", err)
	}

	limits, err := r.queries.ListRateLimitsByNamespace(ctx, tx, sqlcv2.ListRateLimitsByNamespaceParams{TenantID: ns.TenantID, Namespace: ns.Namespace})

	if err != nil {
		return nil, fmt.Errorf("could not list rate limits: %w", err)
	}

	waits, err := r.queries.ListWaitConditionsByNamespace(ctx, tx, sqlcv2.ListWaitConditionsByNamespaceParams{TenantID: ns.TenantID, TenantNamespaceID: ns.ID, LoadUntil: pgtype.Timestamptz{Time: waitsUntil, Valid: true}})

	if err != nil {
		return nil, fmt.Errorf("could not list wait conditions: %w", err)
	}

	workerRows, err := r.queries.ListActiveWorkersByNamespace(ctx, tx, sqlcv2.ListActiveWorkersByNamespaceParams{TenantID: ns.TenantID, Namespace: ns.Namespace})

	if err != nil {
		return nil, fmt.Errorf("could not list workers: %w", err)
	}

	workers := make(map[uuid.UUID]*NamespaceWorker, len(workerRows))
	ids := make([]uuid.UUID, 0, len(workerRows))
	paused := make(map[uuid.UUID]bool)

	for _, row := range workerRows {
		paused[row.ID] = row.IsPaused

		w := &NamespaceWorker{ID: row.ID, TopicID: row.TopicID, DurableProcessID: row.DurableProcessID, Slots: make(map[string]int32), LastEventID: row.LastEventID, ProcessLive: row.ProcessLive}

		if row.ProcessID != nil {
			w.ProcessID = *row.ProcessID
		}

		workers[row.ID] = w
		ids = append(ids, row.ID)
	}

	if len(ids) > 0 {
		actions, err := r.queries.ListWorkerActions(ctx, tx, sqlcv2.ListWorkerActionsParams{TenantID: ns.TenantID, Namespace: ns.Namespace, WorkerIds: ids})

		if err != nil {
			return nil, err
		}

		for _, a := range actions {
			// a paused operator worker keeps what it runs and is assigned nothing more
			if !paused[a.WorkerID] {
				workers[a.WorkerID].Actions = append(workers[a.WorkerID].Actions, a.ActionID)
			}
		}

		slots, err := r.queries.ListWorkerSlotConfigs(ctx, tx, sqlcv2.ListWorkerSlotConfigsParams{TenantID: ns.TenantID, Namespace: ns.Namespace, WorkerIds: ids})

		if err != nil {
			return nil, err
		}

		for _, s := range slots {
			workers[s.WorkerID].Slots[s.SlotType] = s.MaxUnits
		}

		labels, err := r.queries.ListWorkerLabels(ctx, tx, sqlcv2.ListWorkerLabelsParams{TenantID: ns.TenantID, Namespace: ns.Namespace, WorkerIds: ids})

		if err != nil {
			return nil, err
		}

		for _, l := range labels {
			workers[l.WorkerID].Labels = append(workers[l.WorkerID].Labels, WorkerLabel{Key: l.Key, StrValue: textPtr(l.StrValue), IntValue: int4Ptr(l.IntValue)})
		}
	}

	pausedRows, err := r.queries.ListPausedTaskVersions(ctx, tx, sqlcv2.ListPausedTaskVersionsParams{TenantID: ns.TenantID, Namespace: ns.Namespace})

	if err != nil {
		return nil, fmt.Errorf("could not list paused definitions: %w", err)
	}

	state := &NamespaceSnapshot{Runs: runs, Waits: waits, WaitsUntil: waitsUntil, Concurrency: concurrency, RateLimits: limits, PausedVersions: pausedTaskVersions(pausedRows)}

	for _, id := range ids {
		state.Workers = append(state.Workers, workers[id])
	}

	return state, nil
}

// NamespaceCursor is one namespace's positions going into a poll: Applied and ReadPos bound the
// window (Applied, ReadPos] that is re-read when it is not empty; the new-row read starts at ReadPos.
type NamespaceCursor struct {
	TenantNamespaceID int64
	Applied, ReadPos  int64
}

// NamespaceRows is what one poll returned for one namespace: Range is the re-read of its window,
// as ids (the reader fetches the ones it has not seen, FetchNamespaceEvents), New the rows above
// its read position, one page at most; each merged by id over the chunks read.
type NamespaceRows struct {
	Range []EventPos
	New   []EventRow
}

// EventPos names a row of the log by position: its id and the chunk it is in.
type EventPos struct {
	ID, ChunkID int64
}

// PollResult is what one poll returned, in the order the statements ran.
type PollResult struct {
	// Xmin of the clearing snapshot, taken before any read
	Xmin uint64
	// Rows by namespace; a namespace that returned nothing has no entry
	Rows map[int64]*NamespaceRows
	// Bound is the reader's own xid, taken after the reads
	Bound uint64
	// Chunks is the list for the next poll
	Chunks []int64
}

// PollNamespaces runs one poll of a partition owner's reader as one batch (design 3.3, rev 6; the
// tail POC's cmd/nskey, nsReader.Poll): the clearing snapshot, then per namespace the re-read of
// its window and the read of its new rows on every tail chunk, then the xid bound, then the chunk
// list for the next poll. The order is the correctness argument of the POC (A, B3): a snapshot taken
// after the re-read lost events, and so did a bound read from the snapshot instead of the reader's
// own xid. Every read is per namespace through (tenant_namespace_id, id); the batch is an implicit
// transaction that writes nothing: one xid and one small commit record.
func (r *schedulerRepository) PollNamespaces(ctx context.Context, partitionID int16, chunks []int64, cursors []NamespaceCursor, page int32) (*PollResult, error) {
	p := NewPipeline()
	snapshot := queueText(ctx, p, "SELECT pg_current_snapshot()::text")

	type read struct {
		tenantNamespaceID int64
		chunkID           int64
		rng               *sqlcv2.ReadNamespaceEventRangeBatchResults
		fresh             *sqlcv2.ReadNewNamespaceEventsBatchResults
	}

	reads := make([]read, 0, 2*len(cursors)*len(chunks))

	for _, c := range cursors {
		for _, chunkID := range chunks {
			rd := read{tenantNamespaceID: c.TenantNamespaceID, chunkID: chunkID}

			if c.Applied < c.ReadPos {
				rd.rng = r.queries.ReadNamespaceEventRange(ctx, p.Chunk(chunkID), []sqlcv2.ReadNamespaceEventRangeParams{{TenantNamespaceID: c.TenantNamespaceID, AfterID: c.Applied, ThroughID: c.ReadPos}})
			}

			rd.fresh = r.queries.ReadNewNamespaceEvents(ctx, p.Chunk(chunkID), []sqlcv2.ReadNewNamespaceEventsParams{{TenantNamespaceID: c.TenantNamespaceID, AfterID: c.ReadPos, Page: page}})
			reads = append(reads, rd)
		}
	}

	bound := queueText(ctx, p, "SELECT pg_current_xact_id()::text")
	tailChunks := r.queries.ListTailChunks(ctx, p.DB(), []int16{partitionID})

	if err := p.Send(ctx, r.tail()); err != nil {
		return nil, err
	}

	res := &PollResult{Rows: make(map[int64]*NamespaceRows)}

	var readErr error

	snapshotText, err := snapshot()

	if err != nil {
		readErr = fmt.Errorf("clearing snapshot: %w", err)
	} else if res.Xmin, err = snapshotXmin(snapshotText); err != nil {
		readErr = err
	}

	rowsOf := func(tenantNamespaceID int64) *NamespaceRows {
		nr, ok := res.Rows[tenantNamespaceID]

		if !ok {
			nr = &NamespaceRows{}
			res.Rows[tenantNamespaceID] = nr
		}

		return nr
	}

	for _, rd := range reads {
		if rd.rng != nil {
			rd.rng.Query(func(_ int, ids []int64, err error) {
				if err != nil && readErr == nil {
					readErr = fmt.Errorf("namespace %d re-read: %w", rd.tenantNamespaceID, err)
				}

				if len(ids) > 0 {
					nr := rowsOf(rd.tenantNamespaceID)

					for _, id := range ids {
						nr.Range = append(nr.Range, EventPos{ID: id, ChunkID: rd.chunkID})
					}
				}
			})
		}

		rd.fresh.Query(func(_ int, rows []*sqlcv2.ReadNewNamespaceEventsRow, err error) {
			if err != nil && readErr == nil {
				readErr = fmt.Errorf("namespace %d new rows: %w", rd.tenantNamespaceID, err)
			}

			if len(rows) > 0 {
				nr := rowsOf(rd.tenantNamespaceID)

				for _, row := range rows {
					nr.New = append(nr.New, eventRowOf(row.ID, row.TenantNamespaceID, row.TopicID, row.Kind, row.InsertedAt.Time, row.Header, rd.chunkID))
				}
			}
		})
	}

	boundText, err := bound()

	if err != nil && readErr == nil {
		readErr = fmt.Errorf("xid bound: %w", err)
	} else if err == nil {
		if res.Bound, err = strconv.ParseUint(boundText, 10, 64); err != nil && readErr == nil {
			readErr = err
		}
	}

	tailChunks.Query(func(_ int, ids []int64, err error) {
		if err != nil && readErr == nil {
			readErr = fmt.Errorf("tail chunks: %w", err)
		}

		res.Chunks = ids
	})

	if err := p.Close(); err != nil {
		return nil, chunkGone(err)
	}

	if readErr != nil {
		return nil, chunkGone(readErr)
	}

	// the chunks' ids interleave: per namespace, one page in id order over all of them
	for _, nr := range res.Rows {
		slices.SortFunc(nr.Range, func(a, b EventPos) int { return cmp.Compare(a.ID, b.ID) })
		slices.SortFunc(nr.New, byEventID)

		if len(nr.New) > int(page) {
			nr.New = nr.New[:page]
		}
	}

	return res, nil
}

func byEventID(a, b EventRow) int { return cmp.Compare(a.ID, b.ID) }

// FetchNamespaceEvents reads the rows named by want (by namespace), one statement per namespace and
// chunk, in one batch: the rows of a poll's window that the wake-ups did not deliver. A read of a
// dropped chunk is ErrChunkGone, as in PollNamespaces.
func (r *schedulerRepository) FetchNamespaceEvents(ctx context.Context, want map[int64][]EventPos) (map[int64][]EventRow, error) {
	p := NewPipeline()

	type fetch struct {
		tenantNamespaceID int64
		chunkID           int64
		res               *sqlcv2.ReadNamespaceEventsByIDBatchResults
	}

	var fetches []fetch

	for tenantNamespaceID, refs := range want {
		byChunk := make(map[int64][]int64)

		for _, ref := range refs {
			byChunk[ref.ChunkID] = append(byChunk[ref.ChunkID], ref.ID)
		}

		for chunkID, ids := range byChunk {
			res := r.queries.ReadNamespaceEventsByID(ctx, p.Chunk(chunkID), []sqlcv2.ReadNamespaceEventsByIDParams{{TenantNamespaceID: tenantNamespaceID, Ids: ids}})
			fetches = append(fetches, fetch{tenantNamespaceID: tenantNamespaceID, chunkID: chunkID, res: res})
		}
	}

	if len(fetches) == 0 {
		return nil, nil
	}

	if err := p.Send(ctx, r.tail()); err != nil {
		return nil, err
	}

	out := make(map[int64][]EventRow, len(want))
	var readErr error

	for _, f := range fetches {
		f.res.Query(func(_ int, rows []*sqlcv2.ReadNamespaceEventsByIDRow, err error) {
			if err != nil && readErr == nil {
				readErr = fmt.Errorf("namespace %d fetch: %w", f.tenantNamespaceID, err)
			}

			for _, row := range rows {
				out[f.tenantNamespaceID] = append(out[f.tenantNamespaceID], eventRowOf(row.ID, row.TenantNamespaceID, row.TopicID, row.Kind, row.InsertedAt.Time, row.Header, f.chunkID))
			}
		})
	}

	if err := p.Close(); err != nil {
		return nil, chunkGone(err)
	}

	if readErr != nil {
		return nil, chunkGone(readErr)
	}

	for _, rows := range out {
		slices.SortFunc(rows, byEventID)
	}

	return out, nil
}

// queueText queues a parameterless statement returning one text column onto the pipeline and
// returns the reader of its result.
func queueText(ctx context.Context, p *Pipeline, sql string) func() (string, error) {
	b := &pgx.Batch{}
	b.Queue(sql)
	res := p.DB().SendBatch(ctx, b)

	return func() (string, error) {
		var s string
		err := res.QueryRow().Scan(&s)
		return s, err
	}
}

// snapshotXmin parses the xmin of a pg_snapshot (xmin:xmax:xip).
func snapshotXmin(s string) (uint64, error) {
	xmin, _, ok := strings.Cut(s, ":")

	if !ok {
		return 0, fmt.Errorf("bad snapshot %q", s)
	}

	return strconv.ParseUint(xmin, 10, 64)
}

// ErrChunkGone: a chunk the poll read was dropped by retention after the reader listed it.
var ErrChunkGone = errors.New("a chunk read was dropped")

// chunkGone marks a read of a dropped chunk's table as ErrChunkGone.
func chunkGone(err error) error {
	var pgErr *pgconn.PgError

	if errors.As(err, &pgErr) && pgErr.Code == pgerrcode.UndefinedTable {
		return fmt.Errorf("%w: %w", ErrChunkGone, err)
	}

	return err
}

func eventRowOf(id int64, tenantNamespaceID int64, topicID uuid.UUID, kind int16, insertedAt time.Time, header []byte, chunkID int64) EventRow {
	return EventRow{ID: id, TenantNamespaceID: tenantNamespaceID, TopicID: topicID, Kind: EventKind(kind), InsertedAt: insertedAt, Header: header, ChunkID: chunkID}
}

func (r *schedulerRepository) ListWaitsDue(ctx context.Context, ns Namespace, from, until time.Time) ([]*sqlcv2.ListWaitsDueRow, error) {
	return r.queries.ListWaitsDue(ctx, r.pool, sqlcv2.ListWaitsDueParams{
		TenantID:          ns.TenantID,
		TenantNamespaceID: ns.ID,
		DueFrom:           pgtype.Timestamptz{Time: from, Valid: true},
		DueUntil:          pgtype.Timestamptz{Time: until, Valid: true},
	})
}

func (r *schedulerRepository) RegisterConsumer(ctx context.Context, ns Namespace, processID uuid.UUID, role sqlcv2.V2ConsumerRole) error {
	var err error

	res := r.queries.UpsertNamespaceConsumer(ctx, r.pool, []sqlcv2.UpsertNamespaceConsumerParams{{TenantID: ns.TenantID, Namespace: ns.Namespace, ProcessID: processID, Role: role}})
	res.Exec(func(_ int, e error) {
		if err == nil {
			err = e
		}
	})

	if closeErr := res.Close(); err == nil {
		err = closeErr
	}

	return err
}

// NamespacePosition is a namespace's applied position, what its consumer row is checkpointed to.
// New: the process has no row for the namespace yet.
type NamespacePosition struct {
	Namespace Namespace
	Applied   int64
	New       bool
}

func (r *schedulerRepository) Checkpoint(ctx context.Context, grant Grant, positions []NamespacePosition, processID uuid.UUID) error {
	var rows []sqlcv2.UpsertNamespaceConsumerParams

	for _, pos := range positions {
		if pos.New {
			rows = append(rows, sqlcv2.UpsertNamespaceConsumerParams{TenantID: pos.Namespace.TenantID, Namespace: pos.Namespace.Namespace, ProcessID: processID, Role: sqlcv2.V2ConsumerRolePRIMARY})
		}
	}

	// the owner's checkpoints ride behind the fence in one batch, like its decisions: a process
	// that lost the partition writes none of them (v2_checkpoint_namespace itself checks no role)
	p := NewPipeline()
	fence := r.queueFence(ctx, p, grant, processID)

	var inserted *sqlcv2.UpsertNamespaceConsumerBatchResults

	if len(rows) > 0 {
		inserted = r.queries.UpsertNamespaceConsumer(ctx, p.DB(), rows)
	}

	res := r.queries.CheckpointNamespace(ctx, p.DB(), checkpointParams(positions, processID))

	if err := p.Send(ctx, r.pool); err != nil {
		return err
	}

	err := fence()

	if inserted != nil {
		inserted.Exec(func(_ int, e error) {
			if err == nil {
				err = e
			}
		})
	}

	res.Exec(func(_ int, e error) {
		if err == nil {
			err = e
		}
	})

	if closeErr := p.Close(); err == nil {
		err = closeErr
	}

	return checkpointErr(err)
}

func (r *schedulerRepository) CheckpointFollower(ctx context.Context, positions []NamespacePosition, processID uuid.UUID) error {
	var err error

	res := r.queries.CheckpointNamespace(ctx, r.pool, checkpointParams(positions, processID))
	res.Exec(func(_ int, e error) {
		if err == nil {
			err = e
		}
	})

	if closeErr := res.Close(); err == nil {
		err = closeErr
	}

	return checkpointErr(err)
}

func checkpointParams(positions []NamespacePosition, processID uuid.UUID) []sqlcv2.CheckpointNamespaceParams {
	params := make([]sqlcv2.CheckpointNamespaceParams, len(positions))

	for i, pos := range positions {
		params[i] = sqlcv2.CheckpointNamespaceParams{TenantID: pos.Namespace.TenantID, Namespace: pos.Namespace.Namespace, ProcessID: processID, EventID: pos.Applied}
	}

	return params
}

func checkpointErr(err error) error {
	if guardCode(err) == codeNotConsumer {
		return fmt.Errorf("%w: checkpoint refused", ErrNotOwner)
	}

	return err
}

// SweepInactiveWorkers deletes, behind the partition's fence, one batch of the partition's worker
// rows that went down before cutoff, and returns how many it deleted: fewer than batch means the
// partition has no more. The batch is one short implicit transaction that never waits on a worker
// row lock (DeleteInactiveWorkers); the fence, taken first while it holds nothing, can.
func (r *schedulerRepository) SweepInactiveWorkers(ctx context.Context, grant Grant, processID uuid.UUID, cutoff time.Time, batch int32) (int, error) {
	p := NewPipeline()
	fence := r.queueFence(ctx, p, grant, processID)
	res := r.queries.DeleteInactiveWorkers(ctx, p.DB(), []sqlcv2.DeleteInactiveWorkersParams{{PartitionID: grant.PartitionID, Cutoff: pgtype.Timestamptz{Time: cutoff, Valid: true}, Batch: batch}})

	if err := p.Send(ctx, r.pool); err != nil {
		return 0, err
	}

	err := fence()

	var deleted int32

	res.QueryRow(func(_ int, n int32, e error) {
		deleted = n

		if err == nil {
			err = e
		}
	})

	if closeErr := p.Close(); err == nil {
		err = closeErr
	}

	if err != nil {
		return 0, err
	}

	return int(deleted), nil
}

func (r *schedulerRepository) DeleteDeadConsumers(ctx context.Context, partitionIDs []int16) error {
	return r.queries.DeleteDeadNamespaceConsumers(ctx, r.pool, partitionIDs)
}

func (r *schedulerRepository) DeleteConsumers(ctx context.Context, partitionIDs []int16, processID uuid.UUID) error {
	return r.queries.DeleteNamespaceConsumers(ctx, r.pool, sqlcv2.DeleteNamespaceConsumersParams{PartitionIds: partitionIDs, ProcessID: processID})
}

func (r *schedulerRepository) ListLiveProcesses(ctx context.Context, kind sqlcv2.V2ProcessKind) ([]uuid.UUID, error) {
	return r.queries.ListLiveProcessesOfKind(ctx, r.pool, kind)
}

func (r *schedulerRepository) DeleteDeadOLAPConsumers(ctx context.Context, tenantNamespaceIDs []int64) error {
	return r.queries.DeleteDeadOLAPNamespaceConsumers(ctx, r.pool, tenantNamespaceIDs)
}

// EventRef locates one event: its primary key and the chunk table it is in.
type EventRef struct {
	TenantNamespaceID int64
	TopicID           uuid.UUID
	ID                int64
	ChunkID           int64
}

// ReadEventBodies reads the bodies of the events in one batch, by event id. An event that is not
// found (its chunk is gone) has no entry.
func (r *schedulerRepository) ReadEventBodies(ctx context.Context, refs []EventRef) (map[int64][]byte, error) {
	if len(refs) == 0 {
		return nil, nil
	}

	p := NewPipeline()
	results := make([]*sqlcv2.GetEventPayloadBatchResults, len(refs))

	for i, ref := range refs {
		results[i] = r.queries.GetEventPayload(ctx, p.Chunk(ref.ChunkID), []sqlcv2.GetEventPayloadParams{{TenantNamespaceID: ref.TenantNamespaceID, TopicID: ref.TopicID, ID: ref.ID}})
	}

	if err := p.Send(ctx, r.pool); err != nil {
		return nil, err
	}

	bodies := make(map[int64][]byte, len(refs))

	var readErr error

	for i, res := range results {
		res.QueryRow(func(_ int, row *sqlcv2.GetEventPayloadRow, err error) {
			if err != nil {
				if !errors.Is(err, pgx.ErrNoRows) && readErr == nil {
					readErr = err
				}

				return
			}

			body, err := BodyOf(row.Payload)

			if err != nil && readErr == nil {
				readErr = fmt.Errorf("event %d: %w", refs[i].ID, err)
				return
			}

			bodies[refs[i].ID] = body
		})
	}

	if err := p.Close(); err != nil {
		return nil, err
	}

	if readErr != nil {
		return nil, readErr
	}

	return bodies, nil
}

// Push sends dispatch messages to the process holding the worker streams they are for; the
// events behind them are already committed.
func (r *schedulerRepository) Push(ctx context.Context, processID, tenantID uuid.UUID, msgs []*DispatchMessage) {
	r.push(ctx, processID, tenantID, msgs)
}

// push hands the messages to the process's pusher and returns: the loop that wrote the pass goes
// on to apply it and decide again while the push is on the wire. One pusher per process sends
// its pushes in the order they were handed over, so a worker gets a namespace's assignments in
// pass order. A pusher whose queue is full drops the push, as a lost notification would be lost:
// the acknowledgement timeout covers it.
func (r *schedulerRepository) push(ctx context.Context, processID, tenantID uuid.UUID, msgs []*DispatchMessage) {
	if r.pubsub == nil || len(msgs) == 0 {
		return
	}

	job := pushJob{tenantID: tenantID, msgs: msgs}

	for {
		p, _ := r.pushers.LoadOrStore(processID, newPusher())
		pr := p.(*pusher)

		pr.start(func() { r.pushers.CompareAndDelete(processID, pr) }, func(job pushJob) {
			pushDispatch(context.WithoutCancel(ctx), r.sharedRepository, r.pubsub, processID, job.tenantID, job.msgs)
		})

		switch pr.offer(job) {
		case pushQueued:
			return
		case pushFull:
			r.l.Warn().Str("process_id", processID.String()).Int("messages", len(msgs)).Msg("v2: dispatch pusher is full, dropping a push")
			return
		case pushClosed:
			// the pusher ended just now: the next one takes the push
		}
	}
}

// pusherQueue is how many pushes a process's pusher holds before it drops; a push is a pass's
// messages for one process, so this is seconds of passes.
const pusherQueue = 1024

// pusherIdle is how long a pusher with nothing to send stays up before it ends.
const pusherIdle = time.Minute

type pushJob struct {
	tenantID uuid.UUID
	msgs     []*DispatchMessage
}

type pushVerdict int

const (
	pushQueued pushVerdict = iota
	pushFull
	pushClosed
)

// pusher sends the pushes for one dispatcher process, in order, on its own goroutine.
type pusher struct {
	in   chan pushJob
	once sync.Once
	// mu orders offers against the pusher's end: once closed is set no offer lands in the
	// channel, so what the goroutine drains after closing is everything it was ever handed
	mu     sync.Mutex
	closed bool
}

func newPusher() *pusher {
	return &pusher{in: make(chan pushJob, pusherQueue)}
}

// offer queues the job unless the pusher has ended or is full.
func (p *pusher) offer(job pushJob) pushVerdict {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.closed {
		return pushClosed
	}

	select {
	case p.in <- job:
		return pushQueued
	default:
		return pushFull
	}
}

// start runs the pusher's goroutine once. It ends after pusherIdle without a push: it closes
// to offers, calls gone, and sends what it still holds.
func (p *pusher) start(gone func(), send func(pushJob)) {
	p.once.Do(func() {
		go func() {
			idle := time.NewTimer(pusherIdle)
			defer idle.Stop()

			for {
				select {
				case job := <-p.in:
					send(job)
				case <-idle.C:
					p.mu.Lock()
					p.closed = true
					p.mu.Unlock()

					gone()

					for {
						select {
						case job := <-p.in:
							send(job)
						default:
							return
						}
					}
				}

				if !idle.Stop() {
					select {
					case <-idle.C:
					default:
					}
				}

				idle.Reset(pusherIdle)
			}
		}()
	})
}

func pushDispatch(ctx context.Context, r *sharedRepository, pubsub msgqueue.PubSub, processID, tenantID uuid.UUID, msgs []*DispatchMessage) {
	if pubsub == nil || len(msgs) == 0 {
		return
	}

	packs, err := packDispatch(msgs)

	if err != nil {
		r.l.Error().Err(err).Msg("v2: could not encode dispatch message")
		return
	}

	msg, err := msgqueue.NewTenantMessage(tenantID, msgqueue.MsgIDV2Dispatch, true, false, packs...)

	if err != nil {
		r.l.Error().Err(err).Msg("v2: could not encode dispatch message")
		return
	}

	// best effort: a lost assignment is requeued by the acknowledgement timeout, a lost satisfied
	// entry is replayed when the durable stream reconnects, a lost cancel leaves the worker to
	// finish an attempt whose report is refused
	if err := pubsub.Pub(ctx, msgqueue.V2DispatchTopic(processID), msg); err != nil {
		r.l.Warn().Err(err).Str("process_id", processID.String()).Msg("v2: could not push to the dispatcher")
	}
}

// dispatchPackBytes is how many bytes of dispatch messages one payload of a push carries at most.
// On the Postgres pub/sub every payload is one notification, so a pass's push costs one round trip
// per payload; pg_notify takes 8000 bytes, of which the payload is base64 (4/3 of its size) inside
// the message envelope (the message's id, tenant, flags and publish time, and the pub/sub's own
// wrapper around it, under 400 bytes together), so 5600 bytes of messages stay under the limit. A
// payload over the limit is not lost: it falls to the pub/sub's polled fallback rows, a second late.
const dispatchPackBytes = 5600

// packDispatch encodes the messages of one push into as few payloads as fit under
// dispatchPackBytes, each a JSON array of messages in the push's order (the dispatcher decodes an
// array payload as several messages). A single message over the budget is a payload of its own.
func packDispatch(msgs []*DispatchMessage) ([]json.RawMessage, error) {
	packs := make([]json.RawMessage, 0, 1)
	cur := []byte{'['}

	flush := func() {
		if len(cur) > 1 {
			cur = append(cur, ']')
			packs = append(packs, cur)
		}

		cur = []byte{'['}
	}

	for _, m := range msgs {
		b, err := json.Marshal(m)

		if err != nil {
			return nil, err
		}

		if len(cur) > 1 && len(cur)+len(b)+2 > dispatchPackBytes {
			flush()
		}

		if len(cur) > 1 {
			cur = append(cur, ',')
		}

		cur = append(cur, b...)
	}

	flush()

	return packs, nil
}
