//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMaintainFinalizedRunPartitions_DropsExpiredDaysInEveryState(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pool := startPostgres(t)
	scheduler := newTestRepository(t, pool).Scheduler()

	createDay := func(daysAgo int) string {
		day := time.Now().UTC().AddDate(0, 0, -daysAgo)
		mustExec(t, pool, `SELECT create_v2_range_partition('v2_finalized_runs', $1::date)`, day)

		return "v2_finalized_runs_" + day.Format("20060102")
	}

	kept, attached, detached, pending := createDay(30), createDay(31), createDay(32), createDay(33)

	mustExec(t, pool, "ALTER TABLE v2_finalized_runs DETACH PARTITION "+detached)

	// Hold a read transaction so DETACH CONCURRENTLY commits inhdetachpending=true and then hits lock_timeout.
	reader, err := pool.Begin(ctx)
	require.NoError(t, err)

	defer reader.Rollback(ctx) // nolint: errcheck

	mustExec(t, reader, "SELECT 1 FROM v2_finalized_runs")

	conn, err := pool.Acquire(ctx)
	require.NoError(t, err)

	mustExec(t, conn, "SET lock_timeout = '200ms'")
	_, err = conn.Exec(ctx, "ALTER TABLE v2_finalized_runs DETACH PARTITION "+pending+" CONCURRENTLY")
	require.Error(t, err)
	mustExec(t, conn, "RESET lock_timeout")
	require.NoError(t, reader.Rollback(ctx))

	require.True(t, queryOne[bool](t, pool, `SELECT inhdetachpending FROM pg_inherits WHERE inhrelid = $1::text::regclass`, pending),
		"precondition: the interrupted detach is pending")

	remaining := func() []string {
		rows, err := pool.Query(ctx, `SELECT name FROM unnest($1::text[]) AS name WHERE to_regclass(name) IS NOT NULL`,
			[]string{kept, attached, detached, pending})
		require.NoError(t, err)

		names, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)

		return names
	}

	mustExec(t, conn, `SELECT pg_advisory_lock($1)`, finalizedRunPartitionLockKey)
	require.NoError(t, scheduler.MaintainFinalizedRunPartitions(ctx))
	assert.ElementsMatch(t, []string{kept, attached, detached, pending}, remaining(), "invariant: one scheduler drops partitions at a time")
	mustExec(t, conn, `SELECT pg_advisory_unlock($1)`, finalizedRunPartitionLockKey)
	conn.Release()

	require.NoError(t, scheduler.MaintainFinalizedRunPartitions(ctx))
	assert.Equal(t, []string{kept}, remaining(), "invariant: only days past the retention period are dropped")
}
