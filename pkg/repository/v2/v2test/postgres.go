// Package v2test starts a Postgres with the v2 schema for tests of the v2 engine. It imports nothing
// of the engine, so that the engine's own packages can use it.
package v2test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

// Start runs a Postgres container, loads the v2 schema as `go run ./hack/v2-schema` does on an empty
// database, and returns a pool with the engine's v2 pool settings. stop closes the pool and removes
// the container.
//
// With checkTransactionIDs, every event insert fails unless its transaction already has its
// transaction id: the rule the scheduler's tail reader depends on (a writer takes its transaction
// id before its first event id). The check misses an insert now and then: a sequence writes to the
// log once in about 33 values, and that write gives the transaction its id as the insert asks for
// the event's. A writer that breaks the rule on every insert is caught; one insert on its own may
// not be. A benchmark leaves the check off.
func Start(ctx context.Context, checkTransactionIDs bool) (pool *pgxpool.Pool, stop func(), err error) {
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
		return nil, nil, fmt.Errorf("could not start Postgres: %w", err)
	}

	terminate := func() { container.Terminate(context.Background()) } // nolint: errcheck

	url, err := container.ConnectionString(ctx, "sslmode=disable")

	if err != nil {
		terminate()
		return nil, nil, err
	}

	if err := loadSchema(ctx, url, checkTransactionIDs); err != nil {
		terminate()
		return nil, nil, fmt.Errorf("could not load the v2 schema: %w", err)
	}

	config, err := pgxpool.ParseConfig(url)

	if err != nil {
		terminate()
		return nil, nil, err
	}

	config.MaxConns = 64
	// the engine's v2 pool settings (pkg/config/loader: V2StatementTimeout, V2IdleInTransactionTimeout)
	config.ConnConfig.RuntimeParams["statement_timeout"] = "5000"
	config.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = "10000"
	config.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET TIME ZONE 'UTC'")
		return err
	}

	if pool, err = pgxpool.NewWithConfig(ctx, config); err != nil {
		terminate()
		return nil, nil, err
	}

	return pool, func() {
		pool.Close()
		terminate()
	}, nil
}

// A BEFORE INSERT row trigger runs after the row's defaults are computed (the event id is taken)
// and before the row is written (which is what assigns a transaction id to a transaction that has
// none), so it sees exactly the order the rule is about.
const transactionIDCheck = `
CREATE FUNCTION v2test_require_transaction_id() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF pg_current_xact_id_if_assigned() IS NULL THEN
        RAISE EXCEPTION 'event % of topic % took its id before its transaction had a transaction id', NEW.id, NEW.topic_id;
    END IF;

    RETURN NEW;
END;
$$`

func loadSchema(ctx context.Context, url string, checkTransactionIDs bool) error {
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

	if _, err := conn.Exec(ctx, `SELECT v2_create_partition(p::smallint) FROM generate_series(0, 63) p`); err != nil {
		return err
	}

	for d := -1; d <= 2; d++ {
		day := time.Now().UTC().AddDate(0, 0, d).Format("2006-01-02")

		if _, err := conn.Exec(ctx, `SELECT create_v2_uuid7_range_partition('v2_finalized_runs', $1::date)`, day); err != nil {
			return err
		}
	}

	if !checkTransactionIDs {
		return nil
	}

	if _, err := conn.Exec(ctx, transactionIDCheck); err != nil {
		return err
	}

	// the tests never roll a chunk, so the chunk tables that exist now are all there will be
	rows, err := conn.Query(ctx, `SELECT table_name FROM v2_stream_chunk WHERE to_regclass(table_name) IS NOT NULL`)

	if err != nil {
		return err
	}

	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])

	if err != nil {
		return err
	}

	for _, table := range tables {
		stmt := fmt.Sprintf(`CREATE TRIGGER require_transaction_id BEFORE INSERT ON %s FOR EACH ROW EXECUTE FUNCTION v2test_require_transaction_id()`, pgx.Identifier{table}.Sanitize())

		if _, err := conn.Exec(ctx, stmt); err != nil {
			return err
		}
	}

	return nil
}

// Assign does to a QUEUED task's row what the scheduler's assignment does (status, worker,
// assigned_at), without the scheduler's TASK_ASSIGNED event: the scheduler is not part of the
// ingestion layer, and a worker's report needs an assigned task.
func Assign(ctx context.Context, pool *pgxpool.Pool, tenantID, taskID, workerID uuid.UUID) error {
	tag, err := pool.Exec(ctx, `
		UPDATE v2_active_runs
		SET status = 'ASSIGNED', worker_id = $3, assigned_at = now()
		WHERE id = $1 AND tenant_id = $2 AND status = 'QUEUED'`, taskID, tenantID, workerID)

	if err != nil {
		return err
	}

	if tag.RowsAffected() != 1 {
		return fmt.Errorf("task %s is not QUEUED", taskID)
	}

	return nil
}
