// Package v2test gives tests of the v2 engine a Postgres database with the v2 schema. It does not
// import the repository, so that the repository's own tests can use it.
package v2test

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/hatchet-dev/hatchet/internal/v2schema"
)

// New gives the test a database of its own with the v2 schema bootstrapped, so that what one test
// does to database-wide state (partition owners, chunks) cannot reach another. The database is
// dropped when the test ends.
func New(t testing.TB) *pgxpool.Pool {
	t.Helper()
	return clone(t, false)
}

// NewAsyncCommit is New with commits that do not wait for the disk. With every commit waiting for
// its flush, the flush is most of a write and hides what the write itself costs in a benchmark.
func NewAsyncCommit(b *testing.B) *pgxpool.Pool {
	b.Helper()
	return clone(b, true)
}

func clone(t testing.TB, asyncCommit bool) *pgxpool.Pool {
	t.Helper()
	admin, err := postgresAdmin()
	require.NoError(t, err)

	name := uuid.NewString()
	db := pgx.Identifier{name}.Sanitize()
	_, err = admin.Exec(t.Context(), "CREATE DATABASE "+db+" TEMPLATE hatchet")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.Exec(context.Background(), "DROP DATABASE "+db)
		require.NoError(t, err)
	})

	config := admin.Config()
	config.ConnConfig.Database = name
	config.MaxConns = 64
	config.ConnConfig.RuntimeParams["statement_timeout"] = "5000"
	config.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = "10000"
	config.ConnConfig.RuntimeParams["timezone"] = "UTC"

	if asyncCommit {
		config.ConnConfig.RuntimeParams["synchronous_commit"] = "off"
	}

	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	return pool
}

// The container lives for the test binary's lifetime. Testcontainers' reaper removes it on exit.
// Postgres requires the template to have no open sessions, so clones run from the postgres database.
var postgresAdmin = sync.OnceValues(func() (*pgxpool.Pool, error) {
	ctx := context.Background()
	container, err := postgres.Run(ctx,
		"postgres:15.6",
		postgres.WithDatabase("hatchet"),
		postgres.WithUsername("hatchet"),
		postgres.WithPassword("hatchet"),
		// Five parallel scheduler tests each have a 64-connection pool, one with a second role.
		testcontainers.WithCmdArgs("-c", "max_connections=400"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(60*time.Second),
		),
	)

	if err != nil {
		return nil, fmt.Errorf("could not start Postgres: %w", err)
	}

	url, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return nil, err
	}

	config, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}

	schema, err := os.ReadFile(v2schema.DefaultPath())
	if err != nil {
		return nil, err
	}

	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		return nil, err
	}
	defer conn.Close(ctx)

	if _, err := conn.Exec(ctx, string(schema)); err != nil {
		return nil, err
	}

	if err := v2schema.Bootstrap(ctx, conn); err != nil {
		return nil, err
	}

	config.ConnConfig.Database = "postgres"
	return pgxpool.NewWithConfig(ctx, config)
})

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

// RequireTransactionIDs installs a trigger that fails an event insert when its transaction has no
// transaction id yet. The scheduler's tail reader needs every writer to take a transaction id
// before its first event id, and the trigger catches a writer that does not. It is installed on
// the chunk tables that exist when it is called.
//
// The trigger misses about 1 insert in 33: drawing an event id from the sequence sometimes writes
// to the WAL, which gives the transaction an id just before the trigger looks. A writer that
// always skips the step still fails on its other inserts.
func RequireTransactionIDs(t testing.TB, pool *pgxpool.Pool) {
	t.Helper()
	ctx := t.Context()
	_, err := pool.Exec(ctx, transactionIDCheck)
	require.NoError(t, err)

	rows, err := pool.Query(ctx, `SELECT table_name FROM v2_stream_chunk WHERE to_regclass(table_name) IS NOT NULL`)
	require.NoError(t, err)

	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)

	for _, table := range tables {
		stmt := fmt.Sprintf(`CREATE TRIGGER require_transaction_id BEFORE INSERT ON %s FOR EACH ROW EXECUTE FUNCTION v2test_require_transaction_id()`, pgx.Identifier{table}.Sanitize())
		_, err := pool.Exec(ctx, stmt)
		require.NoError(t, err)
	}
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
