// Package v2test starts a Postgres container loaded with the v2 schema for tests.
// It avoids importing engine packages so any engine package can depend on it without cycles.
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

// Start launches a Postgres container loaded with the v2 schema and 64 partitions, and returns a
// pool and cleanup function.
//
// When requireTransactionIDs is true, a BEFORE INSERT trigger on each chunk table rejects event
// inserts whose transaction has no xid yet (writers must acquire an xid before drawing an event ID).
// Because sequence WAL logging assigns an xid roughly once every 32 nextval calls, the trigger
// misses about 1 in 33 inserts; a writer that skips xid assignment still fails on other inserts.
func Start(ctx context.Context, requireTransactionIDs bool) (pool *pgxpool.Pool, stop func(), err error) {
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

	if err := loadSchema(ctx, url, requireTransactionIDs); err != nil {
		terminate()
		return nil, nil, fmt.Errorf("could not load the v2 schema: %w", err)
	}

	config, err := pgxpool.ParseConfig(url)

	if err != nil {
		terminate()
		return nil, nil, err
	}

	config.MaxConns = 64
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

// BEFORE INSERT runs after column defaults (nextval) and before heap insertion (which assigns an xid).
const transactionIDCheck = `
CREATE FUNCTION v2test_require_transaction_id() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF pg_current_xact_id_if_assigned() IS NULL THEN
        RAISE EXCEPTION 'event % of topic % took its id before its transaction had a transaction id', NEW.id, NEW.topic_id;
    END IF;

    RETURN NEW;
END;
$$`

func loadSchema(ctx context.Context, url string, requireTransactionIDs bool) error {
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

		if _, err := conn.Exec(ctx, `SELECT create_v2_range_partition('v2_finalized_runs', $1::date)`, day); err != nil {
			return err
		}
	}

	if !requireTransactionIDs {
		return nil
	}

	if _, err := conn.Exec(ctx, transactionIDCheck); err != nil {
		return err
	}

	// Only pre-existing chunk tables get the trigger; chunks created later by v2_precreate_chunk do not.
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

// Assign marks a QUEUED task ASSIGNED to workerID without writing a TASK_ASSIGNED event, for tests
// that run without a scheduler.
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

// CreateTenant inserts a v2_tenant row. Session replication role replica skips the trigger that
// refuses direct writes: the v1 table that is copied into v2_tenant is not in this schema.
func CreateTenant(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}

		_, err := tx.Exec(ctx, `
			INSERT INTO v2_tenant (id, name, slug)
			VALUES ($1, 'tenant', $2)
			ON CONFLICT DO NOTHING`, tenantID, tenantID.String())

		return err
	})
}
