package v2

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

var finalizedRunPartitionLockKey = sqlchelpers.AdvisoryLockKey("v2-finalized-run-partitions")

func (r *schedulerRepository) MaintainFinalizedRunPartitions(ctx context.Context) error {
	today := time.Now().UTC().Truncate(24 * time.Hour)

	for d := -1; d <= 2; d++ {
		day := today.AddDate(0, 0, d)

		if _, err := r.queries.CreateFinalizedRunPartition(ctx, r.ddlPool, pgtype.Date{Time: day, Valid: true}); err != nil {
			return fmt.Errorf("could not create v2_finalized_runs partition for %s: %w", day.Format(time.DateOnly), err)
		}
	}

	// Clamp to 24h so we never drop yesterday's partition, which was just ensured above.
	retention := max(r.finalizedRunRetention, 24*time.Hour)

	return r.dropFinalizedRunPartitions(ctx, time.Now().UTC().Add(-retention))
}

// dropFinalizedRunPartitions drops day partitions strictly before the UTC date of before.
// Work is resumable: if interrupted mid-detach or before drop, the next call picks up from pg_class.
func (r *schedulerRepository) dropFinalizedRunPartitions(ctx context.Context, before time.Time) error {
	pooled, err := r.ddlPool.Acquire(ctx)

	if err != nil {
		return fmt.Errorf("could not acquire a DDL connection: %w", err)
	}

	// Hijack and close on exit so the session advisory lock and timeout settings never leak back into ddlPool.
	conn := pooled.Hijack()

	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		conn.Close(closeCtx) // nolint: errcheck
	}()

	locked, err := r.queries.TryFinalizedRunPartitionLock(ctx, conn, finalizedRunPartitionLockKey)

	if err != nil {
		return fmt.Errorf("could not take the v2_finalized_runs partition lock: %w", err)
	}

	// Another scheduler holds the lock.
	if !locked {
		return nil
	}

	if _, err := conn.Exec(ctx, "SET statement_timeout = '30min'; SET lock_timeout = '1min'"); err != nil {
		return fmt.Errorf("could not set the partition drop timeouts: %w", err)
	}

	partitions, err := r.queries.ListFinalizedRunPartitionsBefore(ctx, conn, pgtype.Date{Time: before, Valid: true})

	if err != nil {
		return fmt.Errorf("could not list v2_finalized_runs partitions before %s: %w", before.Format(time.DateOnly), err)
	}

	for _, p := range partitions {
		if err := dropFinalizedRunPartition(ctx, conn, p); err != nil {
			return fmt.Errorf("could not drop %s: %w", p.Name, err)
		}

		r.l.Info().Str("partition", p.Name).Msg("dropped v2_finalized_runs partition")
	}

	return nil
}

// dropFinalizedRunPartition detaches concurrently before dropping so queries on v2_finalized_runs are not blocked.
func dropFinalizedRunPartition(ctx context.Context, conn *pgx.Conn, p *sqlcv2.ListFinalizedRunPartitionsBeforeRow) error {
	table := pgx.Identifier{p.Name}.Sanitize()

	if p.Attached {
		mode := "CONCURRENTLY"

		if p.DetachPending {
			mode = "FINALIZE"
		}

		if _, err := conn.Exec(ctx, fmt.Sprintf("ALTER TABLE v2_finalized_runs DETACH PARTITION %s %s", table, mode)); err != nil {
			return err
		}
	}

	_, err := conn.Exec(ctx, "DROP TABLE "+table)

	return err
}
