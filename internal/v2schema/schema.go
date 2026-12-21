// Package v2schema bootstraps the dynamic objects of the v2 schema for development and tests.
package v2schema

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// DefaultPath locates the schema relative to this source file, independent of the working directory.
func DefaultPath() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "sql", "schema", "v2.sql")
}

// Bootstrap creates what a loaded schema still needs before it can take writes: the 64 partitions,
// and the day partitions of the finalized runs and the OLAP tables from yesterday to the day after
// tomorrow.
func Bootstrap(ctx context.Context, conn *pgx.Conn) error {
	if _, err := conn.Exec(ctx, "SELECT v2_create_partition(p::smallint) FROM generate_series(0, 63) p"); err != nil {
		return fmt.Errorf("could not create partitions: %w", err)
	}

	q := sqlcv2.New()
	today := time.Now().UTC().Truncate(24 * time.Hour)

	for d := -1; d <= 2; d++ {
		day := pgtype.Date{Time: today.AddDate(0, 0, d), Valid: true}

		if _, err := q.CreateFinalizedPartition(ctx, conn, day); err != nil {
			return fmt.Errorf("could not create the finalized view partition for %s: %w", day.Time.Format(time.DateOnly), err)
		}

		if _, err := q.CreateOLAPPartitions(ctx, conn, day); err != nil {
			return fmt.Errorf("could not create the OLAP partitions for %s: %w", day.Time.Format(time.DateOnly), err)
		}
	}

	return nil
}
