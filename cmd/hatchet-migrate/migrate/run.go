package migrate

import (
	"cmp"
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hatchet-dev/pgoutbox"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
	"github.com/rs/zerolog"
	"github.com/sethvargo/go-retry"

	_ "github.com/hatchet-dev/hatchet/cmd/hatchet-migrate/migrate/migrations" // register go migrations
	"github.com/hatchet-dev/hatchet/pkg/config/database"
	"github.com/hatchet-dev/hatchet/pkg/config/loader/loaderutils"
	"github.com/hatchet-dev/hatchet/pkg/config/shared"
	"github.com/hatchet-dev/hatchet/pkg/logger"
	"github.com/hatchet-dev/hatchet/pkg/migratediag"
)

//go:embed migrations/*.sql
var embedMigrations embed.FS

type runMigrationsOpt struct {
	upToPenultimate bool
	upToVersion     int64
	databaseURL     string
	databaseEnvVar  string
	l               *zerolog.Logger
}

// resolveLogger returns the caller-supplied logger, or the package default.
//
// The default writes to stderr at info level so that in-process consumers
// (e.g. embedded mode, the test harness) do not get migration diagnostics on
// their output unless something goes wrong. The standalone hatchet-migrate
// command wires a console logger at debug level, which keeps every line it
// printed before visible.
func (o *runMigrationsOpt) resolveLogger() *zerolog.Logger {
	if o.l != nil {
		return o.l
	}

	l := logger.NewStdErr(&shared.LoggerConfigFile{Level: "info", Format: "json"}, "migrate")

	return &l
}

type RunMigrationsOpt func(*runMigrationsOpt)

func WithUpToPenultimate() RunMigrationsOpt {
	return func(o *runMigrationsOpt) {
		o.upToPenultimate = true
	}
}

func WithUpToVersion(version int64) RunMigrationsOpt {
	return func(o *runMigrationsOpt) {
		o.upToVersion = version
	}
}

// WithDatabaseURL runs the migrations against the given database URL instead of
// the DATABASE_URL environment variable. This is used by downstream consumers
// (e.g. Hatchet Cloud) to apply the OSS schema to a separate database, such as a
// dedicated OLAP database.
func WithDatabaseURL(url string) RunMigrationsOpt {
	return func(o *runMigrationsOpt) {
		o.databaseURL = url
	}
}

// WithDatabaseEnvVar reads the database URL from the given environment variable instead of
// DATABASE_URL, and names it in diagnostics.
func WithDatabaseEnvVar(envVar string) RunMigrationsOpt {
	return func(o *runMigrationsOpt) {
		o.databaseEnvVar = envVar
	}
}

// WithLogger routes migration output through the given logger. Callers that
// embed the engine in their own process should pass their configured logger so
// that migrations do not write to stdout/stderr on their own terms.
func WithLogger(l *zerolog.Logger) RunMigrationsOpt {
	return func(o *runMigrationsOpt) {
		o.l = l
	}
}

func postgresURLFromDatabaseConfigEnv() (string, error) {
	databaseConfig := &database.ConfigFile{}

	if _, err := loaderutils.LoadConfigFromViper(database.BindAllEnv, databaseConfig); err != nil {
		return "", err
	}

	return databaseConfig.PostgresURL(), nil
}

func RunMigrations(ctx context.Context, opts ...RunMigrationsOpt) error {
	// Set default options
	options := &runMigrationsOpt{}

	for _, opt := range opts {
		opt(options)
	}

	l := options.resolveLogger()

	const phaseName = "oss"

	databaseEnvVar := cmp.Or(options.databaseEnvVar, "DATABASE_URL")

	rawURL := options.databaseURL
	if rawURL == "" {
		rawURL = os.Getenv(databaseEnvVar)
	}
	if rawURL == "" && databaseEnvVar == "DATABASE_URL" {
		postgresURL, err := postgresURLFromDatabaseConfigEnv()
		if err != nil {
			return fmt.Errorf("hatchet-migrate[%s %s]: could not load DATABASE_POSTGRES_* settings: %w", databaseEnvVar, phaseName, err)
		}
		rawURL = postgresURL
	}
	if rawURL == "" {
		return migratediag.MissingEnvError(databaseEnvVar, phaseName)
	}

	dsn := migratediag.SummarizePostgresDSN(rawURL)

	var db *sql.DB
	var conn *sql.Conn

	retryCtx, cancel := context.WithTimeout(ctx, 30*time.Second)

	err := retry.Do(retryCtx, retry.NewConstant(1*time.Second), func(ctx context.Context) error {
		var err error
		if db == nil {
			db, err = openMigrationDB(rawURL)

			if err != nil {
				return retry.RetryableError(fmt.Errorf("failed to open DB: %w", err))
			}
		}

		conn, err = db.Conn(ctx)

		if err != nil {
			return retry.RetryableError(fmt.Errorf("failed to open DB connection: %w", err))
		}

		return nil
	})

	cancel()

	if err != nil {
		stage := "connect"
		if db == nil {
			stage = "open"
		}
		return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, stage, err)
	}

	defer func() {
		if err := conn.Close(); err != nil {
			l.Error().Err(migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "close DB connection", err)).Msg("close DB connection failed")
		}

		if err := db.Close(); err != nil {
			l.Error().Err(migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "close DB", err)).Msg("close DB failed")
		}
	}()

	locker, err := lock.NewPostgresSessionLocker()

	if err != nil {
		return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "create session locker", err)
	}

	err = locker.SessionLock(ctx, conn)

	if err != nil {
		return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "session lock", err)
	}

	// Check whether the goose migrations table exists.
	var gooseExists bool
	{
		query := TableExists("goose_db_version")
		err = conn.QueryRowContext(ctx, query).Scan(&gooseExists)
		if err != nil {
			return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "check goose_db_version existence", err)
		}
	}

	// If the goose migrations table doesn't exist, create it and set a baseline.
	if !gooseExists {
		// Create goose migrations table.
		createTableSQL := CreateTable("goose_db_version")
		_, err = conn.ExecContext(ctx, createTableSQL)
		if err != nil {
			return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "create goose_db_version table", err)
		}

		// Insert a 0 version.
		insertQuery := InsertVersion("goose_db_version")
		_, err = conn.ExecContext(ctx, insertQuery, 0, true)

		if err != nil {
			return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "insert baseline version 0", err)
		}

		// Determine baseline version from atlas or prisma migrations.
		var baseline string

		// 1. Check that the atlas_schema_revisions.atlas_schema_revisions table exists.
		var atlasExists bool
		atlasExistQuery := "SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema = 'atlas_schema_revisions' AND table_name = 'atlas_schema_revisions')"
		err = conn.QueryRowContext(ctx, atlasExistQuery).Scan(&atlasExists)
		if err != nil {
			return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "check atlas_schema_revisions existence", err)
		}

		l.Debug().Msgf("Does existing atlas schema exist? %v", atlasExists)

		// 2. If it does, check for the latest migration in the atlas schema.
		if atlasExists {
			var version string
			atlasLatestQuery := "SELECT version FROM atlas_schema_revisions.atlas_schema_revisions ORDER BY version DESC LIMIT 1"
			err = conn.QueryRowContext(ctx, atlasLatestQuery).Scan(&version)
			if err == nil {
				baseline = version
				l.Debug().Msgf("Baseline version from atlas: %s", baseline)
			}
		}

		// 3. If not found, check whether the _prisma_migrations table exists.
		if baseline == "" {
			var prismaExists bool
			prismaExistQuery := "SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_name = '_prisma_migrations')"
			err = conn.QueryRowContext(ctx, prismaExistQuery).Scan(&prismaExists)
			if err != nil {
				return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "check _prisma_migrations existence", err)
			}

			l.Debug().Msgf("Does existing prisma schema exist? %v", prismaExists)

			// 4. If it does, check for the latest migration in the prisma schema.
			if prismaExists {
				var migrationName string
				prismaLatestQuery := "SELECT migration_name FROM _prisma_migrations ORDER BY started_at DESC LIMIT 1"
				err = conn.QueryRowContext(ctx, prismaLatestQuery).Scan(&migrationName)
				if err == nil {
					baseline = migrationName
					l.Debug().Msgf("Baseline version from prisma: %s", baseline)
				}
			}
		}

		// If a baseline version was found, check for a match in the ./migrations directory.
		if baseline != "" {
			fsys, err := fs.Sub(embedMigrations, "migrations")
			if err != nil {
				return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "create migrations sub filesystem", err)
			}
			entries, err := fs.ReadDir(fsys, ".")
			if err != nil {
				return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "read migrations directory", err)
			}

			type migration struct {
				version  string
				filename string
			}
			var migrations []migration
			for _, entry := range entries {
				if entry.IsDir() {
					continue
				}
				name := entry.Name()
				parts := strings.SplitN(name, "_", 2)
				if len(parts) < 2 {
					continue
				}
				version := parts[0]
				if version <= baseline {
					l.Debug().Msgf("Including version %s from %s", version, name)
					migrations = append(migrations, migration{version: version, filename: name})
				}
			}

			sort.Slice(migrations, func(i, j int) bool {
				return migrations[i].version < migrations[j].version
			})

			for _, m := range migrations {
				insertQuery := InsertVersion("goose_db_version")
				v, err := strconv.ParseInt(m.version, 10, 64)
				if err != nil {
					return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "parse baseline migration version", fmt.Errorf("invalid migration version %s: %w", m.version, err))
				}
				_, err = conn.ExecContext(ctx, insertQuery, v, true)
				if err != nil {
					return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "insert baseline migration", fmt.Errorf("%s: %w", m.filename, err))
				}
			}
		}
	}

	if err := rewriteV1_0_153GooseVersion(ctx, conn); err != nil {
		return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "rewrite v1_0_153 goose version", err)
	}

	if err := rewriteV1_0_160GooseVersion(ctx, conn); err != nil {
		return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "rewrite v1_0_160 goose version", err)
	}

	err = locker.SessionUnlock(ctx, conn)

	if err != nil {
		return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "session unlock", err)
	}

	// decouple from existing structure
	fsys, err := fs.Sub(embedMigrations, "migrations")
	if err != nil {
		return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "create migrations sub filesystem", err)
	}
	goose.SetBaseFS(fsys)

	// Run the pgoutbox migrations before applying the full migration set.
	if outboxErr := runOutboxMigration(ctx, rawURL); outboxErr != nil {
		return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "apply pgoutbox migrations", outboxErr)
	}

	switch {
	case options.upToVersion != 0:
		err = goose.UpTo(db, ".", options.upToVersion)
		if err != nil {
			return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "apply migrations up to version", err)
		}
	case options.upToPenultimate:
		migrations, err := listMigrations()

		if err != nil {
			return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "list migrations", err)
		}

		if len(migrations) < 2 {
			return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "select penultimate migration", fmt.Errorf("not enough migrations to roll back to penultimate version"))
		}

		err = goose.UpTo(db, ".", migrations[len(migrations)-2].Version)

		if err != nil {
			return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "apply migrations up to penultimate version", err)
		}
	default:
		err = goose.Up(db, ".")
		if err != nil {
			return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "apply migrations", err)
		}
	}

	return nil
}

// runOutboxMigration runs the embedded pgoutbox migrations against the database
// at rawURL before the goose migrations are applied.
func runOutboxMigration(ctx context.Context, rawURL string) error {
	config, err := pgxpool.ParseConfig(rawURL)
	if err != nil {
		return fmt.Errorf("failed to parse pgoutbox pool config: %w", err)
	}

	// NOTE: set on the pgconn config rather than the pool, because pgoutbox opens its own
	// connections from a copy of the pool's connection config.
	config.ConnConfig.AfterConnect = disableTimeouts

	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return fmt.Errorf("failed to open pgoutbox pool: %w", err)
	}
	defer pool.Close()

	if err := pgoutbox.Migrate(ctx, pool); err != nil {
		return fmt.Errorf("failed to run pgoutbox migrations: %w", err)
	}

	return nil
}

// openMigrationDB opens a goose database handle whose connections run without statement or
// idle-in-transaction timeouts, so role or database defaults don't cut long migrations short.
func openMigrationDB(rawURL string) (*sql.DB, error) {
	config, err := pgx.ParseConfig(rawURL)
	if err != nil {
		return nil, err
	}

	if err := goose.SetDialect("postgres"); err != nil {
		return nil, err
	}

	config.AfterConnect = disableTimeouts

	return stdlib.OpenDB(*config), nil
}

func disableTimeouts(ctx context.Context, conn *pgconn.PgConn) error {
	return conn.Exec(ctx, "SET statement_timeout = 0; SET idle_in_transaction_session_timeout = 0").Close()
}

// Copied from https://github.com/pressly/goose/blob/6a70e744c8eb2dc4bb90ba641cb03b42d8eef6cd/internal/dialect/dialectquery/postgres.go
func CreateTable(tableName string) string {
	q := `CREATE TABLE %s (
		id integer PRIMARY KEY GENERATED BY DEFAULT AS IDENTITY,
		version_id bigint NOT NULL,
		is_applied boolean NOT NULL,
		tstamp timestamp NOT NULL DEFAULT now()
	)`
	return fmt.Sprintf(q, tableName)
}

// rewriteV1_0_153GooseVersion remaps the 15-digit version 153 originally
// shipped under so goose matches 20260910122311.sql and does not
// treat that file as missing before the current max version.
func rewriteV1_0_153GooseVersion(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, `
UPDATE goose_db_version
SET version_id = 20260910122311
WHERE version_id = 202609101223115
  AND NOT EXISTS (
      SELECT 1 FROM goose_db_version g2 WHERE g2.version_id = 20260910122311
  )
`)
	return err
}

// rewriteV1_0_160GooseVersion remaps the future-dated version 160 originally
// shipped under so later migrations are not treated as missing before it.
func rewriteV1_0_160GooseVersion(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, `
UPDATE goose_db_version
SET version_id = 20261002182802
WHERE version_id = 20261031153238
  AND NOT EXISTS (
      SELECT 1 FROM goose_db_version g2 WHERE g2.version_id = 20261002182802
  )
`)
	return err
}

func InsertVersion(tableName string) string {
	q := `INSERT INTO %s (version_id, is_applied) VALUES ($1, $2)`
	return fmt.Sprintf(q, tableName)
}

func DeleteVersion(tableName string) string {
	q := `DELETE FROM %s WHERE version_id=$1`
	return fmt.Sprintf(q, tableName)
}

func GetMigrationByVersion(tableName string) string {
	q := `SELECT tstamp, is_applied FROM %s WHERE version_id=$1 ORDER BY tstamp DESC LIMIT 1`
	return fmt.Sprintf(q, tableName)
}

func ListMigrations(tableName string) string {
	q := `SELECT version_id, is_applied from %s ORDER BY id DESC`
	return fmt.Sprintf(q, tableName)
}

func GetLatestVersion(tableName string) string {
	q := `SELECT max(version_id) FROM %s`
	return fmt.Sprintf(q, tableName)
}

func TableExists(tableName string) string {
	schemaName, table := parseTableIdentifier(tableName)
	if schemaName != "" {
		q := `SELECT EXISTS ( SELECT 1 FROM pg_tables WHERE schemaname = '%s' AND tablename = '%s' )`
		return fmt.Sprintf(q, schemaName, table)
	}
	q := `SELECT EXISTS ( SELECT 1 FROM pg_tables WHERE (current_schema() IS NULL OR schemaname = current_schema()) AND tablename = '%s' )`
	return fmt.Sprintf(q, table)
}

func parseTableIdentifier(name string) (schema, table string) {
	schema, table, found := strings.Cut(name, ".")
	if !found {
		return "", name
	}
	return schema, table
}

// listAllDBVersions returns a list of all migrations, ordered ascending.
func listMigrations() (goose.Migrations, error) {
	var (
		minVersion = int64(0)
		maxVersion = int64((1 << 63) - 1)
	)

	return goose.CollectMigrations(".", minVersion, maxVersion)
}

// RunDownMigration runs down migrations to a specific version.
func RunDownMigration(ctx context.Context, targetVersion string, opts ...RunMigrationsOpt) {
	options := &runMigrationsOpt{}

	for _, opt := range opts {
		opt(options)
	}

	l := options.resolveLogger()

	if err := runDownMigrationImpl(ctx, targetVersion, options, l); err != nil {
		l.Fatal().Err(err).Msg("down migration failed")
	}
}

func runDownMigrationImpl(ctx context.Context, targetVersion string, options *runMigrationsOpt, l *zerolog.Logger) error {
	const phaseName = "oss-down"

	databaseEnvVar := cmp.Or(options.databaseEnvVar, "DATABASE_URL")

	rawURL := options.databaseURL
	if rawURL == "" {
		rawURL = os.Getenv(databaseEnvVar)
	}
	if rawURL == "" && databaseEnvVar == "DATABASE_URL" {
		postgresURL, err := postgresURLFromDatabaseConfigEnv()
		if err != nil {
			return fmt.Errorf("hatchet-migrate[%s %s]: could not load DATABASE_POSTGRES_* settings: %w", databaseEnvVar, phaseName, err)
		}
		rawURL = postgresURL
	}
	if rawURL == "" {
		return migratediag.MissingEnvError(databaseEnvVar, phaseName)
	}

	dsn := migratediag.SummarizePostgresDSN(rawURL)

	var db *sql.DB
	var conn *sql.Conn

	retryCtx, cancel := context.WithTimeout(ctx, 30*time.Second)

	err := retry.Do(retryCtx, retry.NewConstant(1*time.Second), func(ctx context.Context) error {
		var err error
		if db == nil {
			db, err = openMigrationDB(rawURL)

			if err != nil {
				return retry.RetryableError(fmt.Errorf("failed to open DB: %w", err))
			}
		}

		conn, err = db.Conn(ctx)

		if err != nil {
			return retry.RetryableError(fmt.Errorf("failed to open DB connection: %w", err))
		}

		return nil
	})

	cancel()

	if err != nil {
		stage := "connect"
		if db == nil {
			stage = "open"
		}
		return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, stage, err)
	}

	defer func() {
		if conn != nil {
			if err := conn.Close(); err != nil {
				l.Error().Err(migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "close DB connection", err)).Msg("close DB connection failed")
			}
		}

		if db != nil {
			if err := db.Close(); err != nil {
				l.Error().Err(migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "close DB", err)).Msg("close DB failed")
			}
		}
	}()

	locker, err := lock.NewPostgresSessionLocker()

	if err != nil {
		return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "create session locker", err)
	}

	err = locker.SessionLock(ctx, conn)

	if err != nil {
		return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "session lock", err)
	}

	defer func() {
		if err := locker.SessionUnlock(ctx, conn); err != nil {
			l.Error().Err(migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "session unlock", err)).Msg("session unlock failed")
		}
	}()

	if err := rewriteV1_0_153GooseVersion(ctx, conn); err != nil {
		return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "rewrite v1_0_153 goose version", err)
	}

	if err := rewriteV1_0_160GooseVersion(ctx, conn); err != nil {
		return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "rewrite v1_0_160 goose version", err)
	}

	fsys, err := fs.Sub(embedMigrations, "migrations")
	if err != nil {
		return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "create migrations sub filesystem", err)
	}
	goose.SetBaseFS(fsys)

	targetVersionInt, err := strconv.ParseInt(targetVersion, 10, 64)
	if err != nil {
		return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "parse target version", fmt.Errorf("invalid target version %s: %w", targetVersion, err))
	}

	currentVersion, err := goose.GetDBVersion(db)
	if err != nil {
		return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "get current database version", err)
	}

	if currentVersion < targetVersionInt {
		return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "validate target version", fmt.Errorf("target version %d is higher than current version %d. Use standard migration (without --down flag) to upgrade", targetVersionInt, currentVersion))
	}

	if currentVersion == targetVersionInt {
		l.Info().Msgf("Database is already at version %d. No migration needed.", targetVersionInt)
		return nil
	}

	l.Info().Msgf("Migrating down from version %d to version %d", currentVersion, targetVersionInt)

	err = goose.DownTo(db, ".", targetVersionInt)
	if err != nil {
		return migratediag.PhaseError(databaseEnvVar, phaseName, dsn, "apply down migration", fmt.Errorf("target version %d: %w", targetVersionInt, err))
	}

	l.Info().Msgf("Successfully migrated down to version %d", targetVersionInt)
	return nil
}
