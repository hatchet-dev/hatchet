// Command v2-schema loads sql/schema/v2.sql into a database and bootstraps the dynamic objects the
// schema's functions create (the 64 log partitions with their first chunk tables, and the daily
// partitions of the finalized view around today). It is the local-development stand-in for the v2
// migrations, which do not exist yet: the schema is under review and nothing deployed depends on it.
//
//	DATABASE_URL=postgresql://hatchet:hatchet@127.0.0.1:5431/hatchet go run ./hack/v2-schema
//	go run ./hack/v2-schema --reset        # drop every v2_* object (and the hatchet_* domains) first, then load again
//	go run ./hack/v2-schema --no-bootstrap # load the file only
//
// The database must be reachable with DATABASE_URL. Nothing outside objects named v2_* is touched.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const partitionCount = 64

func main() {
	reset := flag.Bool("reset", false, "drop every object named v2_* and the hatchet_* domains before loading the schema")
	bootstrap := flag.Bool("bootstrap", true, "create the 64 partitions and the finalized view's daily partitions after loading")
	schemaPath := flag.String("schema", defaultSchemaPath(), "path to v2.sql")
	flag.Parse()

	if err := run(*reset, *bootstrap, *schemaPath); err != nil {
		fmt.Fprintln(os.Stderr, "v2-schema:", err)
		os.Exit(1)
	}
}

// defaultSchemaPath resolves sql/schema/v2.sql relative to this file, so the command works from any
// working directory inside the repository.
func defaultSchemaPath() string {
	_, file, _, ok := runtime.Caller(0)

	if !ok {
		return "sql/schema/v2.sql"
	}

	return filepath.Join(filepath.Dir(file), "..", "..", "sql", "schema", "v2.sql")
}

func run(reset, bootstrap bool, schemaPath string) error {
	url := os.Getenv("DATABASE_URL")

	if url == "" {
		return fmt.Errorf("DATABASE_URL is not set")
	}

	schema, err := os.ReadFile(schemaPath)

	if err != nil {
		return fmt.Errorf("could not read the schema: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	conn, err := pgx.Connect(ctx, url)

	if err != nil {
		return fmt.Errorf("could not connect: %w", err)
	}

	defer conn.Close(ctx)

	if reset {
		dropped, err := dropV2Objects(ctx, conn)

		if err != nil {
			return err
		}

		fmt.Printf("dropped %d v2_* objects\n", dropped)
	}

	var exists bool

	if err := conn.QueryRow(ctx, `SELECT to_regclass('v2_partition') IS NOT NULL`).Scan(&exists); err != nil {
		return err
	}

	if exists {
		return fmt.Errorf("the v2 schema is already loaded in this database (v2_partition exists); use --reset to drop it first")
	}

	// the whole file in one simple-protocol Exec: multiple statements, $$ bodies and all, one
	// implicit transaction, so a failure anywhere leaves nothing behind
	if _, err := conn.Exec(ctx, string(schema)); err != nil {
		return fmt.Errorf("could not load %s: %w", schemaPath, err)
	}

	fmt.Printf("loaded %s\n", schemaPath)

	if !bootstrap {
		return nil
	}

	if _, err := conn.Exec(ctx, `SELECT v2_create_partition(p::smallint) FROM generate_series(0, $1) p`, partitionCount-1); err != nil {
		return fmt.Errorf("could not create partitions: %w", err)
	}

	for d := -1; d <= 2; d++ {
		day := time.Now().UTC().AddDate(0, 0, d).Format("2006-01-02")

		if _, err := conn.Exec(ctx, `SELECT create_v2_uuid7_range_partition('v2_finalized_runs', $1::date)`, day); err != nil {
			return fmt.Errorf("could not create the finalized view partition for %s: %w", day, err)
		}

		if _, err := conn.Exec(ctx, `SELECT create_v2_uuid7_range_partition('v2_olap_run', $1::date, 70), create_v2_uuid7_range_partition('v2_olap_event', $1::date), create_v2_range_partition('v2_olap_run_minute', $1::date, 70), create_v2_range_partition('v2_olap_run_event_minute', $1::date, 70), create_v2_range_partition('v2_olap_event_minute', $1::date, 70), create_v2_range_partition('v2_olap_stream_bytes_minute', $1::date, 70), create_v2_uuid7_range_partition('v2_log_line', $1::date), create_v2_range_partition('v2_log_line_minute', $1::date, 70), create_v2_range_partition('v2_otel_span', $1::date), create_v2_uuid7_range_partition('v2_otel_trace_lookup', $1::date)`, day); err != nil {
			return fmt.Errorf("could not create the OLAP partitions for %s: %w", day, err)
		}
	}

	fmt.Printf("bootstrapped %d partitions and the finalized view and event list partitions for yesterday through the day after tomorrow\n", partitionCount)

	return nil
}

// dropV2Objects drops everything the schema creates, by name prefix, in dependency order: tables
// (which takes their indexes, triggers and partitions), then functions, types and sequences.
func dropV2Objects(ctx context.Context, conn *pgx.Conn) (int, error) {
	dropped := 0

	steps := []struct {
		list string
		drop string
	}{
		{`SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = current_schema() AND c.relkind IN ('r', 'p') AND c.relname LIKE 'v2\_%' AND NOT EXISTS (SELECT 1 FROM pg_inherits i WHERE i.inhrelid = c.oid)`, `DROP TABLE IF EXISTS %s CASCADE`},
		{`SELECT p.oid::regprocedure::text FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = current_schema() AND (p.proname LIKE 'v2\_%' OR p.proname LIKE '%\_v2\_%')`, `DROP FUNCTION IF EXISTS %s CASCADE`},
		{`SELECT t.typname FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace WHERE n.nspname = current_schema() AND t.typtype = 'e' AND t.typname LIKE 'v2\_%'`, `DROP TYPE IF EXISTS %s CASCADE`},
		{`SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = current_schema() AND c.relkind = 'S' AND c.relname LIKE 'v2\_%'`, `DROP SEQUENCE IF EXISTS %s CASCADE`},
		// the domains the schema declares for its identifiers (hatchet_resource_id, hatchet_key); without
		// this step a reset fails at their unconditional CREATE DOMAIN with the tables already gone
		{`SELECT t.typname FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace WHERE n.nspname = current_schema() AND t.typtype = 'd' AND t.typname LIKE 'hatchet\_%'`, `DROP DOMAIN IF EXISTS %s CASCADE`},
	}

	for _, step := range steps {
		rows, err := conn.Query(ctx, step.list)

		if err != nil {
			return dropped, err
		}

		names, err := pgx.CollectRows(rows, pgx.RowTo[string])

		if err != nil {
			return dropped, err
		}

		for _, name := range names {
			if !strings.Contains(name, "(") {
				name = pgx.Identifier{name}.Sanitize()
			}

			if _, err := conn.Exec(ctx, fmt.Sprintf(step.drop, name)); err != nil {
				return dropped, fmt.Errorf("could not drop %s: %w", name, err)
			}

			dropped++
		}
	}

	return dropped, nil
}
