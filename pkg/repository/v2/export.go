package v2

import (
	"context"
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
	// ExportChunk reads the chunk table in primary-key order, a page per statement, into the object
	// format, uploads it under the chunk's key and marks the row uploaded in a statement of its own.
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

// exportPage is how many rows one page of the export reads at most, and exportPageBytes how many
// payload bytes a page should stay under: the page after one that went over asks for half the
// rows, the page after one well under asks for twice (v1's cutover sizes its window by bytes the
// same way, OptimizePayloadWindowSize). Each page is its own statement under the v2 pool's
// statement timeout, read whole into memory before its rows go to the upload, so a slow upload
// never holds a statement open: no transaction and no snapshot span the export, and a long export
// holds back neither vacuum nor the tails' safe rule (rule 11), the same keyset walk as v1's payload
// cutover (ProcessPayloadCutoverBatch, by the last external id).
const (
	exportPage      = 10000
	exportPageBytes = 32 << 20
)

// exportSelectFirst and exportSelectAfter read the chunk table in primary-key order, a page at a
// time: an index scan, never a sort (the template name is rewritten to the chunk's table). The
// second continues after the last row of the previous page.
const (
	exportSelectFirst = `SELECT tenant_namespace_id, topic_id, id, kind, inserted_at, payload FROM v2_stream_event ORDER BY tenant_namespace_id, topic_id, id LIMIT $1`
	exportSelectAfter = `SELECT tenant_namespace_id, topic_id, id, kind, inserted_at, payload FROM v2_stream_event WHERE (tenant_namespace_id, topic_id, id) > ($2, $3, $4) ORDER BY tenant_namespace_id, topic_id, id LIMIT $1`
)

func (r *offloadRepository) ExportChunk(ctx context.Context, chunkID int64, blockSize int) (*ExportResult, error) {
	store := r.objectStore()

	if store == nil {
		return nil, ErrNoObjectStore
	}

	// no transaction spans the export: a SEALED chunk is immutable (its table refuses inserts), so
	// the pages need no common snapshot, and the mark is a short statement of its own at the end.
	// Two processes exporting one chunk during a JOBS membership change write the same object
	// twice (the key and the content are determined by the chunk and the block size) and both
	// marks are accepted; nothing is corrupted.
	var state sqlcv2.V2ChunkState

	if err := r.pool.QueryRow(ctx, "SELECT state FROM v2_stream_chunk WHERE id = $1", chunkID).Scan(&state); err != nil {
		return nil, fmt.Errorf("could not read chunk %d: %w", chunkID, err)
	}

	if state != sqlcv2.V2ChunkStateSEALED {
		return nil, fmt.Errorf("chunk %d is %s, not SEALED", chunkID, state)
	}

	key := ChunkObjectKey(chunkID, blockSize)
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
		minID     int64
		maxID     int64
		lastNS    int64
		lastTopic uuid.UUID
		lastID    int64
	)

	// one page per statement, in primary-key order, each from after the last row of the one
	// before; a page is read whole and its statement is over before its rows go to the upload
	writeErr := func() error {
		limit := exportPage

		for {
			page, pageBytes, err := r.readExportPage(ctx, chunkID, limit, res.Events > 0, lastNS, lastTopic, lastID)

			if err != nil {
				return err
			}

			for _, ev := range page {
				if err := cw.add(ev); err != nil {
					return err
				}

				if res.Events == 0 || ev.ID < minID {
					minID = ev.ID
				}

				if ev.ID > maxID {
					maxID = ev.ID
				}

				if res.Events == 0 || ev.TenantNamespaceID != lastNS || ev.TopicID != lastTopic {
					res.Topics++
				}

				lastNS, lastTopic, lastID = ev.TenantNamespaceID, ev.TopicID, ev.ID
				res.Events++
				res.RawBytes += int64(len(ev.Payload))
			}

			if len(page) < limit {
				return nil
			}

			if pageBytes > exportPageBytes && limit > 1 {
				limit /= 2
			} else if pageBytes < exportPageBytes/4 && limit < exportPage {
				limit = min(limit*2, exportPage)
			}
		}
	}()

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

	// the mark is one short statement (uploaded_at is its now()), accepted on SEALED and UPLOADED
	err := r.queries.MarkChunkUploaded(ctx, r.pool, sqlcv2.MarkChunkUploadedParams{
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

	return res, nil
}

// readExportPage reads one page of the chunk table, after the given row when after is set, and
// returns it with its payload bytes. The statement is over when it returns.
func (r *offloadRepository) readExportPage(ctx context.Context, chunkID int64, limit int, after bool, afterNS int64, afterTopic uuid.UUID, afterID int64) ([]StoredEvent, int64, error) {
	var (
		rows pgx.Rows
		err  error
	)

	if after {
		rows, err = r.pool.Query(ctx, sqlcv2.RewriteForChunk(exportSelectAfter, chunkID), limit, afterNS, afterTopic, afterID)
	} else {
		rows, err = r.pool.Query(ctx, sqlcv2.RewriteForChunk(exportSelectFirst, chunkID), limit)
	}

	if err != nil {
		return nil, 0, fmt.Errorf("could not read chunk %d: %w", chunkID, err)
	}

	defer rows.Close()

	page := make([]StoredEvent, 0, limit)

	var bytes int64

	for rows.Next() {
		var (
			ev       StoredEvent
			inserted pgtype.Timestamptz
			kind     int16
		)

		if err := rows.Scan(&ev.TenantNamespaceID, &ev.TopicID, &ev.ID, &kind, &inserted, &ev.Payload); err != nil {
			return nil, 0, fmt.Errorf("could not scan chunk %d: %w", chunkID, err)
		}

		ev.Kind, ev.InsertedAt = EventKind(kind), inserted.Time
		page = append(page, ev)
		bytes += int64(len(ev.Payload))
	}

	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("could not read chunk %d: %w", chunkID, err)
	}

	return page, bytes, nil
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
