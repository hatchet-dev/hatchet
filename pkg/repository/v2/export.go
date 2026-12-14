package v2

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// OffloadRepository is the chunk exporter's side of the log (06-offload.md): sealed chunks go to
// the object store, uploaded chunks lose their Postgres copy after the hot retention, dropped
// chunks lose their object after the total retention, and old rows lose their block index copy.
type OffloadRepository interface {
	// Enabled says whether an object store is configured; without one nothing here runs.
	Enabled() bool
	ListSealedChunks(ctx context.Context, partitionIDs []int16) ([]int64, error)
	// ExportChunk streams the chunk table in primary-key order into the object format, uploads it
	// under the chunk's key and marks the row uploaded.
	ExportChunk(ctx context.Context, chunkID int64, blockSize int) (*ExportResult, error)
	// DropChunkTables drops the Postgres copy of the partitions' uploaded chunks past the hot
	// retention; it returns the chunks dropped.
	DropChunkTables(ctx context.Context, partitionIDs []int16, retention time.Duration) ([]int64, error)
	// ExpireChunks deletes the objects of the partitions' dropped chunks past the total retention
	// and marks them expired; it returns the chunks expired.
	ExpireChunks(ctx context.Context, partitionIDs []int16, retention time.Duration) ([]int64, error)
	// AgeBlockIndexes nulls the block index copy of chunks uploaded before the cutoff.
	AgeBlockIndexes(ctx context.Context, uploadedBefore time.Time) (int, error)
}

// ErrChunkBusy: another process is exporting the chunk right now.
var ErrChunkBusy = errors.New("chunk is being exported by another process")

// ExportResult is what one export wrote.
type ExportResult struct {
	ChunkID     int64
	ObjectKey   string
	ObjectBytes int64
	RawBytes    int64
	Events      int64
	Topics      int64
	Blocks      int
}

type offloadRepository struct {
	*sharedRepository
}

func newOffloadRepository(shared *sharedRepository) OffloadRepository {
	return &offloadRepository{sharedRepository: shared}
}

func (r *offloadRepository) Enabled() bool {
	return r.objectStore() != nil
}

func (r *offloadRepository) ListSealedChunks(ctx context.Context, partitionIDs []int16) ([]int64, error) {
	rows, err := r.queries.ListSealedChunks(ctx, r.pool, partitionIDs)

	if err != nil {
		return nil, fmt.Errorf("could not list sealed chunks: %w", err)
	}

	ids := make([]int64, 0, len(rows))

	for _, row := range rows {
		ids = append(ids, row.ID)
	}

	return ids, nil
}

// exportSelect reads the chunk table in primary-key order: an index scan, never a sort (the
// template name is rewritten to the chunk's table).
const exportSelect = `SELECT tenant_namespace_id, topic_id, id, kind, inserted_at, payload FROM v2_stream_event ORDER BY tenant_namespace_id, topic_id, id`

func (r *offloadRepository) ExportChunk(ctx context.Context, chunkID int64, blockSize int) (*ExportResult, error) {
	store := r.objectStore()

	if store == nil {
		return nil, ErrNoObjectStore
	}

	// one transaction for the read, the upload and the mark: the mark rides on the same connection
	// (no second one is acquired while this one is held), and an advisory lock on the chunk id
	// serializes two processes exporting the same chunk during a membership change, so the object
	// and the block index that is marked always come from one export. READ COMMITTED, so the state
	// check after the lock sees the export that held it before (a sealed table is immutable, the
	// one streaming statement has one snapshot anyway). The transaction writes nothing until the
	// mark, so it holds no xid while it streams (rule 11: a long write transaction stalls the
	// tails); uploaded_at is the transaction's now(), the export's start.
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{})

	if err != nil {
		return nil, err
	}

	defer tx.Rollback(context.Background()) // nolint:errcheck

	// a whole chunk takes longer than the v2 pool's statement timeout; the read streams, so the
	// session is never idle in transaction while it runs
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = 0"); err != nil {
		return nil, err
	}

	if _, err := tx.Exec(ctx, "SET LOCAL idle_in_transaction_session_timeout = 0"); err != nil {
		return nil, err
	}

	var locked bool

	if err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock($1)", chunkID).Scan(&locked); err != nil {
		return nil, err
	}

	if !locked {
		return nil, ErrChunkBusy
	}

	var state sqlcv2.V2ChunkState

	if err := tx.QueryRow(ctx, "SELECT state FROM v2_stream_chunk WHERE id = $1", chunkID).Scan(&state); err != nil {
		return nil, fmt.Errorf("could not read chunk %d: %w", chunkID, err)
	}

	if state != sqlcv2.V2ChunkStateSEALED {
		return nil, fmt.Errorf("chunk %d is %s, not SEALED", chunkID, state)
	}

	rows, err := tx.Query(ctx, sqlcv2.RewriteForChunk(exportSelect, chunkID))

	if err != nil {
		return nil, fmt.Errorf("could not read chunk %d: %w", chunkID, err)
	}

	defer rows.Close()

	key := ChunkObjectKey(chunkID)
	pr, pw := io.Pipe()
	uploaded := make(chan struct {
		n   int64
		err error
	}, 1)

	go func() {
		n, err := store.Put(ctx, key, pr)

		// a failed upload stops the producer at its next write
		pr.CloseWithError(err)
		uploaded <- struct {
			n   int64
			err error
		}{n, err}
	}()

	cw := newChunkWriter(pw, blockSize)
	res := &ExportResult{ChunkID: chunkID, ObjectKey: key}

	var (
		ev        StoredEvent
		inserted  pgtype.Timestamptz
		kind      int16
		minID     int64
		maxID     int64
		lastNS    int64
		lastTopic uuid.UUID
		writeErr  error
	)

	for rows.Next() {
		if err := rows.Scan(&ev.TenantNamespaceID, &ev.TopicID, &ev.ID, &kind, &inserted, &ev.Payload); err != nil {
			writeErr = fmt.Errorf("could not scan chunk %d: %w", chunkID, err)
			break
		}

		ev.Kind, ev.InsertedAt = EventKind(kind), inserted.Time

		if err := cw.add(ev); err != nil {
			writeErr = err
			break
		}

		if res.Events == 0 || ev.ID < minID {
			minID = ev.ID
		}

		if ev.ID > maxID {
			maxID = ev.ID
		}

		if res.Events == 0 || ev.TenantNamespaceID != lastNS || ev.TopicID != lastTopic {
			res.Topics++
			lastNS, lastTopic = ev.TenantNamespaceID, ev.TopicID
		}

		res.Events++
		res.RawBytes += int64(len(ev.Payload))
	}

	if writeErr == nil {
		writeErr = rows.Err()
	}

	rows.Close()

	var footer []byte

	if writeErr == nil {
		footer, _, writeErr = cw.finish()
	}

	// the producer is done: the consumer sees EOF (or the error) and the upload completes or aborts
	pw.CloseWithError(writeErr)
	up := <-uploaded

	if writeErr != nil {
		return nil, writeErr
	}

	if up.err != nil {
		return nil, fmt.Errorf("could not upload chunk %d: %w", chunkID, up.err)
	}

	res.ObjectBytes, res.Blocks = up.n, len(cw.entries)

	err = r.queries.MarkChunkUploaded(ctx, tx, sqlcv2.MarkChunkUploadedParams{
		ChunkID:     chunkID,
		ObjectKey:   key,
		ObjectBytes: res.ObjectBytes,
		BlockSize:   int32(blockSize), // nolint:gosec
		BlockIndex:  footer,
		MinEventID:  minID,
		MaxEventID:  maxID,
		EventCount:  int32(res.Events), // nolint:gosec
		TopicCount:  int32(res.Topics), // nolint:gosec
		RawBytes:    res.RawBytes,
	})

	if err != nil {
		return nil, fmt.Errorf("could not mark chunk %d uploaded: %w", chunkID, err)
	}

	return res, tx.Commit(ctx)
}

func (r *offloadRepository) DropChunkTables(ctx context.Context, partitionIDs []int16, retention time.Duration) ([]int64, error) {
	ids, err := r.queries.ListDroppableChunks(ctx, r.pool, sqlcv2.ListDroppableChunksParams{PartitionIds: partitionIDs, Retention: interval(retention)})

	if err != nil {
		return nil, fmt.Errorf("could not list droppable chunks: %w", err)
	}

	var dropped []int64

	for _, id := range ids {
		n, err := r.queries.DropChunkTable(ctx, r.pool, id)

		if err != nil {
			return dropped, fmt.Errorf("could not drop chunk %d: %w", id, err)
		}

		if n > 0 {
			dropped = append(dropped, id)
		}
	}

	return dropped, nil
}

// expireBatch bounds one tick's object deletes.
const expireBatch = 100

func (r *offloadRepository) ExpireChunks(ctx context.Context, partitionIDs []int16, retention time.Duration) ([]int64, error) {
	store := r.objectStore()

	if store == nil {
		return nil, ErrNoObjectStore
	}

	rows, err := r.queries.ListExpirableChunks(ctx, r.pool, sqlcv2.ListExpirableChunksParams{PartitionIds: partitionIDs, Retention: interval(retention), RowLimit: expireBatch})

	if err != nil {
		return nil, fmt.Errorf("could not list expirable chunks: %w", err)
	}

	var ids []int64

	for _, row := range rows {
		if err := store.Delete(ctx, row.ObjectKey.String); err != nil {
			return nil, fmt.Errorf("could not delete the object of chunk %d: %w", row.ID, err)
		}

		ids = append(ids, row.ID)
	}

	if len(ids) == 0 {
		return nil, nil
	}

	if _, err := r.queries.ExpireChunks(ctx, r.pool, ids); err != nil {
		return nil, fmt.Errorf("could not expire chunks: %w", err)
	}

	return ids, nil
}

// ageBatch bounds one call of the aging function (its p_limit).
const ageBatch = 1000

func (r *offloadRepository) AgeBlockIndexes(ctx context.Context, uploadedBefore time.Time) (int, error) {
	n, err := r.queries.AgeChunkBlockIndexes(ctx, r.pool, sqlcv2.AgeChunkBlockIndexesParams{UploadedBefore: pgtype.Timestamptz{Time: uploadedBefore, Valid: true}, RowLimit: ageBatch})

	return int(n), err
}
