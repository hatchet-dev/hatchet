package v2

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// The day partitions of the OLAP tables (sections 6 and 7 of sql/schema/v2.sql): v2_olap_run and
// v2_olap_event by the UUIDv7 day of their id, the four minute aggregates by the day of their
// bucket, which for the run and event aggregates is the day of the row's id; and of the log tables
// (section 8): v2_log_line by the day of its id, v2_log_line_minute by the day of its bucket. They
// are created ahead of time by EnsurePartitions (the OLAP controller at start, its maintenance
// pass, the scheduler pool's daily tick, the compactor's, the log writer's and the stream usage
// flush's repair) and dropped by MaintainPartitions once their day is older than the retention,
// the tables' partitions of one day together: a day of counts kept past its rows would keep
// counting them, and a day of rows kept past its counts would go uncounted. The writer skips the
// events of runs created before the run table's first retained day (olapRepository.retained), so a
// log that reaches back past the retention (a long outage, a retention cut) does not fail its
// batches on a missing partition.
//
// A drop is v1's (OLAPRepositoryImpl.UpdateTablePartitions): DETACH PARTITION CONCURRENTLY, then
// DROP TABLE of the detached table. A plain DROP of an attached partition takes an ACCESS EXCLUSIVE
// lock on the parent, and waits for every reader and writer of the parent while every new one
// queues behind it; the concurrent detach takes SHARE UPDATE EXCLUSIVE, which the writer's inserts
// and updates and the lists' reads do not conflict with, in two short transactions of its own (so it
// cannot run inside one: the pass runs on a plain connection, which the v2 pool gives, as it never
// goes through pgbouncer). A detach interrupted between its two transactions leaves the partition
// pending detach; the next pass finds it so and finalizes it.

// olapMaintenanceLockKey is the session advisory lock one maintenance pass holds (one OLAP
// controller's pass at a time; the compactor's lock is another key).
var olapMaintenanceLockKey = sqlchelpers.AdvisoryLockKey("v2-olap-partition-maintenance")

// MinOLAPRetention is the shortest retention a pass accepts: EnsurePartitions creates yesterday's
// partitions, and a retention under a day would drop them in the same pass (and the creation paths
// would bring the day back, moving the aggregate's first retained day behind the deltas).
const MinOLAPRetention = 24 * time.Hour

// olapMaintenanceStatementTimeout bounds each DDL statement of a pass; the v2 pool's connections
// otherwise carry the engine's statement_timeout, which is seconds, and a detach may wait on a
// long read. olapMaintenanceLockTimeout bounds the wait for each lock: a pass that cannot get
// one gives up (ErrOLAPPartitionLockConflict) and the next pass tries again, rather than queuing
// the parent's traffic behind it.
const (
	olapMaintenanceStatementTimeout = "30min"
	olapMaintenanceLockTimeout      = "1min"
)

// ErrOLAPPartitionLockConflict says a maintenance pass gave up waiting for a lock (a concurrent
// ANALYZE or another DDL on the table); what it did before stands and the next pass continues.
var ErrOLAPPartitionLockConflict = errors.New("v2 olap: partition maintenance could not acquire a lock within the timeout")

func (r *olapRepository) EnsurePartitions(ctx context.Context) ([]string, error) {
	return r.ensurePartitions(ctx, r.pool)
}

func (r *olapRepository) ensurePartitions(ctx context.Context, db sqlcv2.DBTX) ([]string, error) {
	today := time.Now().UTC().Truncate(24 * time.Hour)

	var created []string

	for d := -1; d <= 2; d++ {
		day := today.AddDate(0, 0, d)

		res, err := r.queries.CreateOLAPPartitions(ctx, db, pgtype.Date{Time: day, Valid: true})

		if err != nil {
			return created, fmt.Errorf("could not create the OLAP partitions for %s: %w", day.Format(time.DateOnly), err)
		}

		suffix := day.Format("20060102")

		if res.RunCreated > 0 {
			created = append(created, "v2_olap_run_"+suffix)
		}

		if res.EventCreated > 0 {
			created = append(created, "v2_olap_event_"+suffix)
		}

		if res.MinuteCreated > 0 {
			created = append(created, "v2_olap_run_minute_"+suffix)
		}

		if res.RunEventMinuteCreated > 0 {
			created = append(created, "v2_olap_run_event_minute_"+suffix)
		}

		if res.EventMinuteCreated > 0 {
			created = append(created, "v2_olap_event_minute_"+suffix)
		}

		if res.StreamBytesMinuteCreated > 0 {
			created = append(created, "v2_olap_stream_bytes_minute_"+suffix)
		}

		if res.LogCreated > 0 {
			created = append(created, "v2_log_line_"+suffix)
		}

		if res.LogMinuteCreated > 0 {
			created = append(created, "v2_log_line_minute_"+suffix)
		}

		if res.SpanCreated > 0 {
			created = append(created, "v2_otel_span_"+suffix)
		}

		if res.TraceLookupCreated > 0 {
			created = append(created, "v2_otel_trace_lookup_"+suffix)
		}
	}

	return created, nil
}

func (r *olapRepository) MaintainPartitions(ctx context.Context, retention time.Duration) (created, dropped []string, err error) {
	if retention < MinOLAPRetention {
		return nil, nil, fmt.Errorf("the OLAP retention must be at least %s, got %s", MinOLAPRetention, retention)
	}

	conn, err := r.pool.Acquire(ctx)

	if err != nil {
		return nil, nil, err
	}

	// the connection goes back to the pool only as it came: no session lock, the pool's timeouts.
	// Whatever leaves that in doubt (a failed lock call, which may have taken the lock before the
	// context ended; a failed unlock or reset) closes it instead.
	closeConn := false

	defer func() {
		if closeConn {
			closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			conn.Conn().Close(closeCtx) // nolint:errcheck
		}

		conn.Release()
	}()

	locked, err := r.queries.TryOLAPMaintenanceLock(ctx, conn, olapMaintenanceLockKey)

	if err != nil {
		closeConn = true
		return nil, nil, fmt.Errorf("could not take the OLAP maintenance lock: %w", err)
	}

	if !locked {
		return nil, nil, nil
	}

	defer func() {
		// the session lock outlives the context that ends a pass; the unlock gets its own
		releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		if unlockErr := r.queries.ReleaseOLAPMaintenanceLock(releaseCtx, conn, olapMaintenanceLockKey); unlockErr != nil {
			r.l.Warn().Err(unlockErr).Msg("v2 olap: could not release the partition maintenance lock; closing the connection")
			closeConn = true
		}
	}()

	// the timeouts of this connection for the pass; RESET below returns them to the pool's
	if _, err := conn.Exec(ctx, fmt.Sprintf("SET statement_timeout = '%s'; SET lock_timeout = '%s'", olapMaintenanceStatementTimeout, olapMaintenanceLockTimeout)); err != nil {
		closeConn = true
		return nil, nil, fmt.Errorf("could not set the maintenance timeouts: %w", err)
	}

	defer func() {
		resetCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		if _, resetErr := conn.Exec(resetCtx, "RESET statement_timeout; RESET lock_timeout"); resetErr != nil {
			r.l.Warn().Err(resetErr).Msg("v2 olap: could not reset the maintenance timeouts; closing the connection")
			closeConn = true
		}
	}()

	created, err = r.ensurePartitions(ctx, conn)

	if err != nil {
		return created, nil, lockConflictOr(err)
	}

	// the day partitions whose day ended at or before now minus the retention (a partition is
	// listed by its name's day, get_v2_partitions_before_date), by day, the aggregates' first;
	// then the tables a previous pass detached and did not get to drop
	before := time.Now().UTC().Add(-retention)

	partitions, err := r.queries.ListOLAPPartitionsBefore(ctx, conn, pgtype.Date{Time: before, Valid: true})

	if err != nil {
		return created, nil, fmt.Errorf("could not list the OLAP partitions before %s: %w", before.Format(time.DateOnly), err)
	}

	for _, p := range partitions {
		if err := dropPartition(ctx, conn, p.ParentTable, p.PartitionName, p.Detached); err != nil {
			return created, dropped, lockConflictOr(err)
		}

		dropped = append(dropped, p.PartitionName)
	}

	// the unfolded deltas of the dropped days (this pass's, or a previous pass's that did not get
	// here), in the three delta tables: the fold would discard them, this does it now so they do
	// not sit in a reader's sums
	retainedFrom, err := r.queries.GetOLAPAggregateRetainedFrom(ctx, conn)

	if err != nil {
		return created, dropped, fmt.Errorf("could not read the aggregates' first retained day: %w", err)
	}

	if retainedFrom.Valid {
		if err := r.queries.DeleteOLAPMinuteDeltasBefore(ctx, conn, retainedFrom); err != nil {
			return created, dropped, fmt.Errorf("could not delete the deltas of the dropped days: %w", err)
		}
	}

	logRetainedFrom, err := r.queries.GetLogLineAggregateRetainedFrom(ctx, conn)

	if err != nil {
		return created, dropped, fmt.Errorf("could not read the log aggregate's first retained day: %w", err)
	}

	if logRetainedFrom.Valid {
		if _, err := r.queries.DeleteLogLineMinuteDeltasBefore(ctx, conn, logRetainedFrom); err != nil {
			return created, dropped, fmt.Errorf("could not delete the log deltas of the dropped days: %w", err)
		}
	}

	return created, dropped, nil
}

// dropPartition detaches the partition concurrently (finalizing a detach an earlier pass left
// pending) and drops the detached table; a table found detached already is only dropped. The names
// come from the catalog, never from input.
func dropPartition(ctx context.Context, conn sqlcv2.DBTX, parent, partition string, detached bool) error {
	if !detached {
		_, err := conn.Exec(ctx, fmt.Sprintf("ALTER TABLE %s DETACH PARTITION %s CONCURRENTLY", parent, partition))

		if err != nil && isPendingDetach(err) {
			_, err = conn.Exec(ctx, fmt.Sprintf("ALTER TABLE %s DETACH PARTITION %s FINALIZE", parent, partition))
		}

		if err != nil {
			return fmt.Errorf("could not detach %s from %s: %w", partition, parent, err)
		}
	}

	if _, err := conn.Exec(ctx, fmt.Sprintf("DROP TABLE %s", partition)); err != nil {
		return fmt.Errorf("could not drop the detached partition %s: %w", partition, err)
	}

	return nil
}

func lockConflictOr(err error) error {
	var pgErr *pgconn.PgError

	if errors.As(err, &pgErr) && (pgErr.Code == pgerrcode.LockNotAvailable || pgErr.Code == pgerrcode.DeadlockDetected) {
		return fmt.Errorf("%w: %v", ErrOLAPPartitionLockConflict, err)
	}

	return err
}

func isPendingDetach(err error) bool {
	var pgErr *pgconn.PgError

	return errors.As(err, &pgErr) && pgErr.Code == pgerrcode.ObjectNotInPrerequisiteState && strings.Contains(pgErr.Message, "already pending detach")
}
