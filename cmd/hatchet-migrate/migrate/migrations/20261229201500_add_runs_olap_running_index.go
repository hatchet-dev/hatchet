package migrations

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"time"

	"github.com/pressly/goose/v3"
)

func init() {
	goose.AddMigrationNoTxContext(upV10227, downV10227)
}

const v10227Definition = "(tenant_id, inserted_at) WHERE readable_status IN ('RUNNING', 'EVICTED')"

func v10227IndexName(table string) string {
	return fmt.Sprintf("ix_%s_tenant_running_inserted_at", table)
}

func upV10227(ctx context.Context, db *sql.DB) error {
	partitions, err := listLeafPartitions(ctx, db, "v1_runs_olap", 1)
	if err != nil {
		return err
	}

	for i, partition := range partitions {
		indexName := v10227IndexName(partition)

		valid, err := indexIsValid(ctx, db, indexName)
		if err != nil {
			return err
		}

		if valid {
			continue
		}

		log.Printf("v1_0_227: building %s (partition %d/%d)", indexName, i+1, len(partitions))
		start := time.Now()

		if _, err := db.ExecContext(ctx, fmt.Sprintf(`DROP INDEX CONCURRENTLY IF EXISTS %s;`, quoteIdent(indexName))); err != nil {
			return fmt.Errorf("failed to drop invalid index %s: %w", indexName, err)
		}

		stmt := fmt.Sprintf(
			`CREATE INDEX CONCURRENTLY %s ON %s %s;`,
			quoteIdent(indexName),
			quoteIdent(partition),
			v10227Definition,
		)

		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("failed to create index concurrently on %s: %w", partition, err)
		}

		log.Printf("v1_0_227: built %s in %s", indexName, time.Since(start).Round(time.Second))
	}

	stmt := fmt.Sprintf(
		`CREATE INDEX IF NOT EXISTS %s ON v1_runs_olap %s;`,
		quoteIdent(v10227IndexName("v1_runs_olap")),
		v10227Definition,
	)

	if _, err := db.ExecContext(ctx, stmt); err != nil {
		return fmt.Errorf("failed to create index on %s: %w", "v1_runs_olap", err)
	}

	return nil
}

func downV10227(ctx context.Context, db *sql.DB) error {
	stmt := fmt.Sprintf(`DROP INDEX IF EXISTS %s;`, quoteIdent(v10227IndexName("v1_runs_olap")))

	if _, err := db.ExecContext(ctx, stmt); err != nil {
		return fmt.Errorf("failed to drop index on %s: %w", "v1_runs_olap", err)
	}

	return nil
}
