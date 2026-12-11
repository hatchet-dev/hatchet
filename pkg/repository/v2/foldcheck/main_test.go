//go:build !e2e && !load && !rampup && !integration

package foldcheck

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

var pool *pgxpool.Pool

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	ctx := context.Background()

	container, err := postgres.Run(ctx,
		"postgres:15.6",
		postgres.WithDatabase("hatchet"),
		postgres.WithUsername("hatchet"),
		postgres.WithPassword("hatchet"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(60*time.Second),
		),
	)

	if err != nil {
		log.Printf("could not start Postgres: %v", err)
		return 1
	}

	defer container.Terminate(ctx) // nolint: errcheck

	url, err := container.ConnectionString(ctx, "sslmode=disable")

	if err != nil {
		log.Print(err)
		return 1
	}

	if err := loadSchema(ctx, url); err != nil {
		log.Printf("could not load the v2 schema: %v", err)
		return 1
	}

	if pool, err = pgxpool.New(ctx, url); err != nil {
		log.Print(err)
		return 1
	}

	defer pool.Close()

	return m.Run()
}

// loadSchema does what `task v2-schema-apply` does on an empty database: sql/schema/v2.sql, the log
// partitions, and the finalized view's day partitions around today.
func loadSchema(ctx context.Context, url string) error {
	_, file, _, _ := runtime.Caller(0)

	schema, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "..", "..", "sql", "schema", "v2.sql"))

	if err != nil {
		return err
	}

	conn, err := pgx.Connect(ctx, url)

	if err != nil {
		return err
	}

	defer conn.Close(ctx)

	if _, err := conn.Exec(ctx, string(schema)); err != nil {
		return err
	}

	if _, err := conn.Exec(ctx, `SELECT v2_create_partition(p::smallint) FROM generate_series(0, 3) p`); err != nil {
		return err
	}

	for d := -1; d <= 1; d++ {
		day := time.Now().UTC().AddDate(0, 0, d).Format("2006-01-02")

		if _, err := conn.Exec(ctx, `SELECT create_v2_uuid7_range_partition('v2_finalized_runs', $1::date)`, day); err != nil {
			return err
		}
	}

	return nil
}
