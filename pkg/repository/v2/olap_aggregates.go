package v2

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// The continuous aggregates of the OLAP run table (5c of sql/schema/v2.sql, 05b-olap-core.md): the
// writer's statements append a delta per inserted row and per status change, the compactor below
// folds the deltas into v2_olap_run_minute, and the metrics (StatusCounts, PointMetrics in
// olap_read.go) sum the aggregate and the unfolded deltas of their window in the snapshot that also
// reads the tail. The log aggregate of section 8 (v2_log_line_minute, written by the log writer's inserts,
// read by LogPointMetrics in olap_logs.go) is folded by the same compactor, after the run deltas,
// under the same lock.

// olapCompactionLockKey is the advisory lock one compactor holds while it folds: every OLAP
// controller runs a compactor, one of them folds at a time.
var olapCompactionLockKey = sqlchelpers.AdvisoryLockKey("v2-olap-aggregate-compaction")

// CompactMinuteDeltas folds up to batchSize of the oldest aggregate deltas into v2_olap_run_minute
// and up to batchSize log deltas into v2_log_line_minute, and deletes them, in one transaction
// under the compaction lock; it returns how many it claimed in all (zero when another compactor
// holds the lock or there is nothing to fold; a caller that compares it with batchSize to go
// again does so when either queue filled its batch). Deltas whose day has no
// aggregate partition any more (retention dropped it, MaintainPartitions) are discarded by the fold
// that claims them, so a dropped day never fails the oldest batch. A delta whose day has no
// partition yet (the writer ran ahead of the partition tick) fails the fold: the partitions are
// created, after the failed transaction has released its connection, and the next tick folds.
func (r *olapRepository) CompactMinuteDeltas(ctx context.Context, batchSize int) (int64, error) {
	if batchSize <= 0 || batchSize > math.MaxInt32 {
		return 0, fmt.Errorf("compaction batch size %d is out of range", batchSize)
	}

	n, err := r.compactMinuteDeltas(ctx, batchSize)

	var pgErr *pgconn.PgError

	if errors.As(err, &pgErr) && pgErr.Code == "23514" {
		// no partition of relation found for a row: a bucket ahead of the aggregate's partitions
		if _, ensureErr := r.EnsurePartitions(ctx); ensureErr != nil {
			r.l.Warn().Err(ensureErr).Msg("v2 olap: could not create the OLAP partitions after a delta found none")
		}
	}

	return n, err
}

func (r *olapRepository) compactMinuteDeltas(ctx context.Context, batchSize int) (int64, error) {
	tx, err := r.pool.Begin(ctx)

	if err != nil {
		return 0, err
	}

	defer tx.Rollback(ctx) // nolint:errcheck

	locked, err := r.queries.TryOLAPCompactionLock(ctx, tx, olapCompactionLockKey)

	if err != nil {
		return 0, fmt.Errorf("could not take the OLAP compaction lock: %w", err)
	}

	if !locked {
		return 0, nil
	}

	retainedFrom, err := r.queries.GetOLAPAggregateRetainedFrom(ctx, tx)

	if err != nil {
		return 0, fmt.Errorf("could not read the aggregate's retained day: %w", err)
	}

	if !retainedFrom.Valid {
		// no aggregate partition yet: nothing to fold into
		return 0, nil
	}

	n, err := r.queries.CompactOLAPRunMinuteDeltas(ctx, tx, sqlcv2.CompactOLAPRunMinuteDeltasParams{
		BatchSize:    int32(batchSize), // nolint:gosec // bounded by the caller
		RetainedFrom: retainedFrom,
	})

	if err != nil {
		return 0, fmt.Errorf("could not fold the OLAP aggregate deltas: %w", err)
	}

	logRetainedFrom, err := r.queries.GetLogLineAggregateRetainedFrom(ctx, tx)

	if err != nil {
		return 0, fmt.Errorf("could not read the log aggregate's retained day: %w", err)
	}

	if logRetainedFrom.Valid {
		m, err := r.queries.CompactLogLineMinuteDeltas(ctx, tx, sqlcv2.CompactLogLineMinuteDeltasParams{
			BatchSize:    int32(batchSize), // nolint:gosec // bounded by the caller
			RetainedFrom: logRetainedFrom,
		})

		if err != nil {
			return 0, fmt.Errorf("could not fold the log aggregate deltas: %w", err)
		}

		n += m
	}

	return n, tx.Commit(ctx)
}

// minuteWindow is the metrics' window on whole minutes of creation: since rounded down to the
// minute, until rounded up (v1's roundDownToMinute / roundUpToMinute), until nil being unbounded.
// The aggregate is read over [since, until) on its buckets; the tail's rows are tested against the
// same window on their creation minute.
type minuteWindow struct {
	since time.Time
	until *time.Time
}

func newMinuteWindow(since time.Time, until *time.Time) minuteWindow {
	w := minuteWindow{since: since.UTC().Truncate(time.Minute)}

	if until != nil {
		u := roundUpToMinute(*until)
		w.until = &u
	}

	return w
}

// clampToRetained moves since up to the aggregate's first retained day, read in the reader's
// snapshot: the buckets below it are a dropped day's, whose unfolded deltas (until the fold or the
// maintenance pass discards them) and whose run rows (the aggregate's day is dropped before the run
// table's) would otherwise enter the sums and the tail correction without their aggregate rows.
func (w *minuteWindow) clampToRetained(ctx context.Context, q *sqlcv2.Queries, db sqlcv2.DBTX) error {
	retainedFrom, err := q.GetOLAPAggregateRetainedFrom(ctx, db)

	if err != nil {
		return fmt.Errorf("could not read the aggregate's retained day: %w", err)
	}

	if retainedFrom.Valid && retainedFrom.Time.After(w.since) {
		w.since = retainedFrom.Time.UTC()
	}

	return nil
}

func roundUpToMinute(t time.Time) time.Time {
	u := t.UTC().Truncate(time.Minute)

	if u.Before(t) {
		u = u.Add(time.Minute)
	}

	return u
}

// holds says the run's creation minute is in the window.
func (w minuteWindow) holds(row *RunRow) bool {
	b := row.CreatedAt().UTC().Truncate(time.Minute)

	if b.Before(w.since) {
		return false
	}

	return w.until == nil || b.Before(*w.until)
}

// bounds is the window as the SQL takes it: an unbounded until is infinity.
func (w minuteWindow) bounds() (pgtype.Timestamptz, pgtype.Timestamptz) {
	since := pgtype.Timestamptz{Time: w.since, Valid: true}

	if w.until == nil {
		return since, pgtype.Timestamptz{InfinityModifier: pgtype.Infinity, Valid: true}
	}

	return since, pgtype.Timestamptz{Time: *w.until, Valid: true}
}

var unixEpoch = time.Unix(0, 0).UTC()

// binTime is date_bin(width, t, '1970-01-01'): the bucket grid the point metrics use.
func binTime(t time.Time, width time.Duration) time.Time {
	return unixEpoch.Add(t.Sub(unixEpoch).Truncate(width))
}
