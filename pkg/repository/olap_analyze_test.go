//go:build !e2e && !load && !rampup && !integration

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAnalyzeOLAPTablesExcludesOtelTraceTables(t *testing.T) {
	pool, cleanup := setupPostgresWithMigration(t)
	defer cleanup()

	ctx := context.Background()
	repo := createOLAPRepository(pool)
	require.NoError(t, repo.UpdateTablePartitions(ctx))

	partitionCounts := func(parent string) (total, analyzed int, err error) {
		err = pool.QueryRow(ctx, `
			SELECT count(*), count(s.last_analyze)
			FROM pg_inherits i
			JOIN pg_class c ON c.oid = i.inhrelid
			JOIN pg_stat_user_tables s ON s.relid = c.oid
			WHERE i.inhparent = $1::regclass AND c.relkind = 'r'
		`, parent).Scan(&total, &analyzed)
		return
	}

	// PostgreSQL flushes per-table statistics asynchronously.
	requireAllAnalyzed := func(parent string) {
		t.Helper()
		require.Eventually(t, func() bool {
			total, analyzed, err := partitionCounts(parent)
			return err == nil && total > 0 && analyzed == total
		}, 10*time.Second, 100*time.Millisecond, "expected every partition of %s to be analyzed", parent)
	}

	require.NoError(t, repo.AnalyzeOLAPTables(ctx))
	requireAllAnalyzed("v1_runs_olap")

	traceTables := []string{"v1_otel_trace_olap", "v1_otel_trace_lookup_olap"}
	for _, parent := range traceTables {
		total, analyzed, err := partitionCounts(parent)
		require.NoError(t, err)
		require.Positive(t, total, "expected partitions of %s", parent)
		require.Zero(t, analyzed, "general pass analyzed partitions of %s", parent)
	}

	require.NoError(t, repo.AnalyzeOLAPTraceTables(ctx))
	for _, parent := range traceTables {
		requireAllAnalyzed(parent)
	}
}
