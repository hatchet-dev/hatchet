// Adapted from: https://github.com/hatchet-dev/hatchet-v1-archived/blob/3c2c13168afa1af68d4baaf5ed02c9d49c5f0323/internal/config/loader/loader.go

package loader

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/exaring/otelpgx"
	"github.com/google/uuid"
	"github.com/hatchet-dev/pgoutbox"
	pgxzero "github.com/jackc/pgx-zerolog"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/tracelog"
	"github.com/rs/zerolog"
	"golang.org/x/oauth2"

	"github.com/hatchet-dev/hatchet/internal/integrations/alerting"
	"github.com/hatchet-dev/hatchet/internal/services/ingestor"
	"github.com/hatchet-dev/hatchet/pkg/analytics"
	"github.com/hatchet-dev/hatchet/pkg/analytics/posthog"
	"github.com/hatchet-dev/hatchet/pkg/auth/cookie"
	"github.com/hatchet-dev/hatchet/pkg/auth/exchangetoken"
	"github.com/hatchet-dev/hatchet/pkg/auth/oauth"
	"github.com/hatchet-dev/hatchet/pkg/auth/token"
	"github.com/hatchet-dev/hatchet/pkg/authmode"
	"github.com/hatchet-dev/hatchet/pkg/config/client"
	"github.com/hatchet-dev/hatchet/pkg/config/database"
	"github.com/hatchet-dev/hatchet/pkg/config/loader/loaderutils"
	"github.com/hatchet-dev/hatchet/pkg/config/server"
	"github.com/hatchet-dev/hatchet/pkg/config/shared"
	"github.com/hatchet-dev/hatchet/pkg/encryption"
	"github.com/hatchet-dev/hatchet/pkg/errors"
	"github.com/hatchet-dev/hatchet/pkg/errors/sentry"
	"github.com/hatchet-dev/hatchet/pkg/integrations/email"
	"github.com/hatchet-dev/hatchet/pkg/integrations/email/postmark"
	"github.com/hatchet-dev/hatchet/pkg/integrations/email/smtp"
	"github.com/hatchet-dev/hatchet/pkg/integrations/metrics/prometheus"
	"github.com/hatchet-dev/hatchet/pkg/logger"
	"github.com/hatchet-dev/hatchet/pkg/repository/cache"
	"github.com/hatchet-dev/hatchet/pkg/repository/debugger"
	"github.com/hatchet-dev/hatchet/pkg/repository/fairpool"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	v1 "github.com/hatchet-dev/hatchet/pkg/scheduling/v1"
	"github.com/hatchet-dev/hatchet/pkg/security"
	"github.com/hatchet-dev/hatchet/pkg/serverlessoperator"
	"github.com/hatchet-dev/hatchet/pkg/validator"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	natsmq "github.com/hatchet-dev/hatchet/internal/msgqueue/nats"
	pgmq "github.com/hatchet-dev/hatchet/internal/msgqueue/postgres"
	"github.com/hatchet-dev/hatchet/internal/msgqueue/rabbitmq"
	clientv1 "github.com/hatchet-dev/hatchet/pkg/client/v1"
	repov1 "github.com/hatchet-dev/hatchet/pkg/repository"
)

// LoadDatabaseConfigFile loads the database config file via viper
func LoadDatabaseConfigFile(files ...[]byte) (*database.ConfigFile, error) {
	configFile := &database.ConfigFile{}
	f := database.BindAllEnv

	_, err := loaderutils.LoadConfigFromViper(f, configFile, files...)

	return configFile, err
}

// LoadServerConfigFile loads the server config file via viper
func LoadServerConfigFile(files ...[]byte) (*server.ServerConfigFile, error) {
	configFile := &server.ServerConfigFile{}
	f := server.BindAllEnv

	_, err := loaderutils.LoadConfigFromViper(f, configFile, files...)
	return configFile, err
}

func parseRetentionDuration(name, value string) (time.Duration, error) {
	retentionPeriod, err := time.ParseDuration(value)

	if err != nil {
		return 0, fmt.Errorf("could not parse %s %s: %w", name, value, err)
	}

	return retentionPeriod, nil
}

type ConfigLoader struct {
	directory string

	// logWriter is an optional runtime override for where loggers built by this
	// loader write. Nil means os.Stderr.
	logWriter io.Writer
}

// ConfigLoaderOpt configures a ConfigLoader created by NewConfigLoader.
type ConfigLoaderOpt func(*ConfigLoader)

// WithLogWriter routes the loggers this loader constructs (database, server and
// the additional per-service loggers) to w instead of os.Stderr. This is a
// runtime-only override intended for embedding callers; it cannot be expressed
// in a config file. Explicit writers set by a ServerConfigFileOverride take
// precedence over w.
//
// The loader hands the same writer to several independent loggers that log
// concurrently, so w is wrapped in a mutex-guarded writer here; callers can
// pass writers that are not safe for concurrent use, such as a bytes.Buffer.
func WithLogWriter(w io.Writer) ConfigLoaderOpt {
	return func(c *ConfigLoader) {
		c.logWriter = zerolog.SyncWriter(w)
	}
}

// NewConfigLoader creates a ConfigLoader that reads server and database
// configuration from the given directory, applying any options.
func NewConfigLoader(directory string, opts ...ConfigLoaderOpt) *ConfigLoader {
	c := &ConfigLoader{directory: directory}

	for _, opt := range opts {
		opt(c)
	}

	return c
}

// applyLogWriter sets the loader's log writer on the given logger configs,
// leaving any config that already carries an explicit writer untouched.
func (c *ConfigLoader) applyLogWriter(cfs ...*shared.LoggerConfigFile) {
	if c.logWriter == nil {
		return
	}

	for _, cf := range cfs {
		if cf.Writer == nil {
			cf.Writer = c.logWriter
		}
	}
}

// InitDataLayer initializes the database layer from the configuration
func (c *ConfigLoader) InitDataLayer() (res *database.Layer, err error) {
	sharedFilePath := filepath.Join(c.directory, "database.yaml")
	configFileBytes, err := loaderutils.GetConfigBytes(sharedFilePath)

	if err != nil {
		return nil, err
	}

	cf, err := LoadDatabaseConfigFile(configFileBytes...)

	if err != nil {
		return nil, err
	}

	if cf.FairpoolTenantMaxPercent < 1 || cf.FairpoolTenantMaxPercent > 100 {
		return nil, fmt.Errorf("DATABASE_FAIRPOOL_TENANT_MAX_PERCENT must be from 1 to 100, got %d", cf.FairpoolTenantMaxPercent)
	}

	if cf.FairpoolSharedMaxPercent < 1 || cf.FairpoolSharedMaxPercent > 100 {
		return nil, fmt.Errorf("DATABASE_FAIRPOOL_SHARED_MAX_PERCENT must be from 1 to 100, got %d", cf.FairpoolSharedMaxPercent)
	}

	if cf.AcquireTimeout < 0 {
		return nil, fmt.Errorf("DATABASE_ACQUIRE_TIMEOUT must be 0 or positive, got %s", cf.AcquireTimeout)
	}

	serverSharedFilePath := filepath.Join(c.directory, "server.yaml")
	serverConfigFileBytes, err := loaderutils.GetConfigBytes(serverSharedFilePath)

	if err != nil {
		return nil, err
	}

	scf, err := LoadServerConfigFile(serverConfigFileBytes...)

	if err != nil {
		return nil, err
	}

	c.applyLogWriter(&cf.Logger)

	l := logger.NewStdErr(&cf.Logger, "database")

	databaseUrl := os.Getenv("DATABASE_URL")

	if databaseUrl == "" {
		databaseUrl = fmt.Sprintf(
			"postgresql://%s:%s@%s:%d/%s?sslmode=%s",
			cf.PostgresUsername,
			cf.PostgresPassword,
			cf.PostgresHost,
			cf.PostgresPort,
			cf.PostgresDbName,
			cf.PostgresSSLMode,
		)

		_ = os.Setenv("DATABASE_URL", databaseUrl)
	}

	// Determine which URL the main pool should use:
	// - If DATABASE_PGBOUNCER_URL is set, main pool connects through pgbouncer
	// - Otherwise, main pool connects directly via DATABASE_URL
	mainPoolUrl := databaseUrl
	if cf.PgBouncerURL != "" {
		mainPoolUrl = cf.PgBouncerURL

		l.Info().Msgf("main pool will connect through pgbouncer")
	}

	// application_name shows up in pg_stat_activity, letting us attribute connections
	// and idle transactions to a specific service (and shard namespace) on shared
	// postgres instances.
	appName := scf.OpenTelemetry.ServiceName
	if cf.ApplicationNamePrefix != "" {
		appName = cf.ApplicationNamePrefix + ":" + appName
	}

	config, err := NewPgxPoolConfig(mainPoolUrl, PgxPoolOpts{
		ApplicationName: appName,
		MaxConns:        int32(cf.MaxConns), // nolint: gosec
		MinConns:        int32(cf.MinConns), // nolint: gosec
		MaxConnLifetime: cf.MaxConnLifetime,
		MaxConnIdleTime: cf.MaxConnIdleTime,
		DialTimeout:     cf.DialTimeout,
		ConnectTimeout:  cf.ConnectTimeout,
	})
	if err != nil {
		return nil, err
	}

	if cf.LogQueries {
		config.ConnConfig.Tracer = &tracelog.TraceLog{
			Logger:   pgxzero.NewLogger(l),
			LogLevel: tracelog.LogLevelDebug,
		}
	}

	// Check database instance timezone if enforcement is enabled
	if cf.EnforceUTCTimezone {
		if err := checkDatabaseTimezone(config.ConnConfig, cf.PostgresDbName, "primary database", &l); err != nil {
			return nil, err
		}
	}

	var debug *debugger.Debugger

	if cf.Logger.Level == "debug" {
		debug = debugger.NewDebugger(&l)

		config.BeforeAcquire = debug.BeforeAcquire // nolint: staticcheck
		config.AfterRelease = debug.AfterRelease
	}

	gatedPool, err := fairpool.NewWithConfig(context.Background(), config, fairpool.Options{
		MaxPercent:       cf.FairpoolTenantMaxPercent,
		SharedMaxPercent: cf.FairpoolSharedMaxPercent,
		MaxWait:          cf.FairpoolTenantMaxWait,
		AcquireTimeout:   cf.AcquireTimeout,
		PoolName:         "main",
		L:                &l,
	})

	if err != nil {
		return nil, fmt.Errorf("could not connect to database: %w", err)
	}

	pool := gatedPool.Unwrap()

	if debug != nil {
		// pool needs the debugger hooks (BeforeAcquire/AfterRelease) but debugger needs the pool
		// to track active connections, so we add the pool later
		debug.Setup(pool)
	}

	if cf.PgBouncerURL != "" {
		warnIfPgBouncerTimeoutsDisabled(config.ConnConfig, &l)
	}

	// a pool for read replicas, if enabled
	var readReplicaPool *fairpool.Pool

	if cf.ReadReplicaEnabled {
		if cf.ReadReplicaDatabaseURL == "" {
			return nil, fmt.Errorf("read replica database url is required if read replica is enabled")
		}

		readReplicaConfig, err := NewPgxPoolConfig(cf.ReadReplicaDatabaseURL, PgxPoolOpts{
			ApplicationName: appName + ":read-replica",
			MaxConns:        int32(cf.ReadReplicaMaxConns), // nolint: gosec
			MinConns:        int32(cf.ReadReplicaMinConns), // nolint: gosec
			MaxConnLifetime: cf.MaxConnLifetime,
			MaxConnIdleTime: cf.MaxConnIdleTime,
			DialTimeout:     cf.DialTimeout,
			ConnectTimeout:  cf.ConnectTimeout,
		})

		if err != nil {
			return nil, fmt.Errorf("could not parse read replica database url: %w", err)
		}

		// Check read replica database instance timezone if enforcement is enabled
		if cf.EnforceUTCTimezone {
			if err := checkDatabaseTimezone(readReplicaConfig.ConnConfig, "", "read replica database", &l); err != nil {
				return nil, err
			}
		}

		readReplicaPool, err = fairpool.NewWithConfig(context.Background(), readReplicaConfig, fairpool.Options{
			MaxPercent:       cf.FairpoolTenantMaxPercent,
			SharedMaxPercent: cf.FairpoolSharedMaxPercent,
			MaxWait:          cf.FairpoolTenantMaxWait,
			AcquireTimeout:   cf.AcquireTimeout,
			PoolName:         "read-replica",
			L:                &l,
		})

		if err != nil {
			return nil, fmt.Errorf("could not connect to read replica database: %w", err)
		}
	}

	// Create a separate direct pool using DATABASE_URL for DDL operations. These operations are
	// critical and cannot use the main pool if it's routed through pgbouncer, so a separate pool
	// is justified.
	ddlConfig, err := NewPgxPoolConfig(databaseUrl, PgxPoolOpts{
		ApplicationName: appName + ":ddl",
		MaxConns:        int32(cf.DDLPoolMaxConns), // nolint: gosec
		MinConns:        int32(cf.DDLPoolMinConns), // nolint: gosec
		MaxConnLifetime: cf.MaxConnLifetime,
		MaxConnIdleTime: cf.MaxConnIdleTime,
		DialTimeout:     cf.DialTimeout,
		ConnectTimeout:  cf.ConnectTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("could not parse direct database url: %w", err)
	}

	ddlPool, err := pgxpool.NewWithConfig(context.Background(), ddlConfig)
	if err != nil {
		return nil, fmt.Errorf("could not connect to direct database: %w", err)
	}

	ch := cache.New(cf.CacheDuration)

	_, err = parseRetentionDuration("default tenant retention period", scf.Runtime.Limits.DefaultTenantRetentionPeriod)

	if err != nil {
		return nil, err
	}

	corePartitionRetention, err := parseRetentionDuration("core partition retention", scf.Runtime.Limits.CorePartitionRetentionOrDefault())

	if err != nil {
		return nil, err
	}

	olapPartitionRetention, err := parseRetentionDuration("OLAP partition retention", scf.Runtime.Limits.OLAPPartitionRetentionOrDefault())

	if err != nil {
		return nil, err
	}

	taskLimits := repov1.TaskOperationLimits{
		TimeoutLimit:         scf.Runtime.TaskOperationLimits.TimeoutLimit,
		ReassignLimit:        scf.Runtime.TaskOperationLimits.ReassignLimit,
		RetryQueueLimit:      scf.Runtime.TaskOperationLimits.RetryQueueLimit,
		DurableSleepLimit:    scf.Runtime.TaskOperationLimits.DurableSleepLimit,
		ReassignUnackedTasks: scf.Runtime.TaskOperationLimits.ReassignUnackedTasks,
		ChildRunDirectSpawn:  scf.Runtime.TaskOperationLimits.ChildRunDirectSpawn,
	}

	inlineStoreTTLDays := scf.PayloadStore.InlineStoreTTLDays

	if inlineStoreTTLDays <= 0 {
		return nil, fmt.Errorf("inline store TTL days must be greater than 0")
	}

	inlineStoreTTL := time.Duration(inlineStoreTTLDays) * 24 * time.Hour

	payloadStoreOpts := repov1.PayloadStoreRepositoryOpts{
		ExternalCutoverProcessInterval:       scf.PayloadStore.ExternalCutoverProcessInterval,
		ExternalCutoverBatchSize:             scf.PayloadStore.ExternalCutoverBatchSize,
		ExternalCutoverNumConcurrentOffloads: scf.PayloadStore.ExternalCutoverNumConcurrentOffloads,
		InlineStoreTTL:                       &inlineStoreTTL,
		EnableWindowSizeOptimization:         scf.PayloadStore.EnableWindowSizeOptimization,
		WrapTaskInputInStepRunData:           scf.PayloadStore.WrapTaskInputInStepRunData,
		EnablePayloadConsolidation:           scf.PayloadStore.EnablePayloadConsolidation,
	}

	statusUpdateOpts := repov1.StatusUpdateBatchSizeLimits{
		Task: int32(scf.OLAPStatusUpdates.TaskBatchSizeLimit), // #nosec G115 -- admin-configured server setting, not attacker-controlled
		DAG:  int32(scf.OLAPStatusUpdates.DagBatchSizeLimit),  // #nosec G115 -- admin-configured server setting, not attacker-controlled
	}

	durableEventBufferOpts := repov1.DurableEventBufferOpts{
		FlushInterval:        scf.Runtime.DurableEventBufferFlushInterval,
		MaxBatchSize:         scf.Runtime.DurableEventBufferMaxSize,
		MaxConcurrentFlushes: scf.Runtime.DurableEventBufferMaxConcurrentFlushes,
	}

	v1, cleanupV1 := repov1.NewRepository(
		gatedPool,
		ddlPool,
		&l,
		cf.CacheDuration,
		corePartitionRetention,
		olapPartitionRetention,
		scf.Runtime.MaxInternalRetryCount,
		taskLimits,
		payloadStoreOpts,
		statusUpdateOpts,
		scf.Runtime.Limits,
		scf.Runtime.EnforceLimits,
		durableEventBufferOpts,
	)

	cleanupOLAP := func() error { return nil }

	// a pool for a separate OLAP database, if configured. Reads and writes of the OLAP tables go
	// there; the main database keeps the core tables only.
	if cf.OLAP.DatabaseURL != "" {
		olapConfig, err := NewPgxPoolConfig(cf.OLAP.DatabaseURL, PgxPoolOpts{
			ApplicationName: appName + ":olap",
			MaxConns:        int32(cmp.Or(cf.OLAP.MaxConns, cf.MaxConns)), // nolint: gosec
			MinConns:        int32(cmp.Or(cf.OLAP.MinConns, cf.MinConns)), // nolint: gosec
			MaxConnLifetime: cmp.Or(cf.OLAP.MaxConnLifetime, cf.MaxConnLifetime),
			MaxConnIdleTime: cmp.Or(cf.OLAP.MaxConnIdleTime, cf.MaxConnIdleTime),
			DialTimeout:     cmp.Or(cf.OLAP.DialTimeout, cf.DialTimeout),
			ConnectTimeout:  cmp.Or(cf.OLAP.ConnectTimeout, cf.ConnectTimeout),
		})

		if err != nil {
			return nil, fmt.Errorf("could not parse olap database url: %w", err)
		}

		if cf.LogQueries {
			olapConfig.ConnConfig.Tracer = &tracelog.TraceLog{
				Logger:   pgxzero.NewLogger(l),
				LogLevel: tracelog.LogLevelDebug,
			}
		}

		if cf.EnforceUTCTimezone {
			if err := checkDatabaseTimezone(olapConfig.ConnConfig, "", "olap database", &l); err != nil {
				return nil, err
			}
		}

		olapTenantMaxPercent := cmp.Or(cf.OLAP.FairpoolTenantMaxPercent, cf.FairpoolTenantMaxPercent)
		olapSharedMaxPercent := cmp.Or(cf.OLAP.FairpoolSharedMaxPercent, cf.FairpoolSharedMaxPercent)

		if olapTenantMaxPercent < 1 || olapTenantMaxPercent > 100 {
			return nil, fmt.Errorf("OLAP_DATABASE_FAIRPOOL_TENANT_MAX_PERCENT must be from 1 to 100, got %d", olapTenantMaxPercent)
		}

		if olapSharedMaxPercent < 1 || olapSharedMaxPercent > 100 {
			return nil, fmt.Errorf("OLAP_DATABASE_FAIRPOOL_SHARED_MAX_PERCENT must be from 1 to 100, got %d", olapSharedMaxPercent)
		}

		olapPool, err := fairpool.NewWithConfig(context.Background(), olapConfig, fairpool.Options{
			MaxPercent:       olapTenantMaxPercent,
			SharedMaxPercent: olapSharedMaxPercent,
			MaxWait:          cmp.Or(cf.OLAP.FairpoolTenantMaxWait, cf.FairpoolTenantMaxWait),
			PoolName:         "olap",
			L:                &l,
		})

		if err != nil {
			return nil, fmt.Errorf("could not connect to olap database: %w", err)
		}

		olap, cleanupOLAPRepo := repov1.NewOLAPRepositoryFromFairPool(
			olapPool,
			&l,
			olapPartitionRetention,
			scf.Runtime.Limits,
			scf.Runtime.EnforceLimits,
			payloadStoreOpts,
			statusUpdateOpts,
			cf.CacheDuration,
			true,
		)

		// Shared payloads (referenced payloads, and inputs left out of OLAP under payload
		// consolidation) live in the main database, so the OLAP repository reads them through the
		// core payload store.
		olap.SetPayloadStoreOnSeparateDatabase(v1.Payloads())

		v1.OverwriteOLAPRepository(olap)

		cleanupOLAP = func() error {
			err := cleanupOLAPRepo()

			olapPool.Close()

			return err
		}
	}

	if readReplicaPool != nil {
		v1.OLAP().SetReadReplicaPool(readReplicaPool)
	}

	return &database.Layer{
		Disconnect: func() error {
			ch.Stop()

			olapErr := cleanupOLAP()

			if err := cleanupV1(); err != nil {
				return err
			}

			return olapErr
		},
		Pool:              pool,
		DirectDatabaseURL: databaseUrl,
		DialTimeout:       cf.DialTimeout,
		ConnectTimeout:    cf.ConnectTimeout,
		DDLPool:           ddlPool,
		V1:                v1,
		Seed:              cf.Seed,
		Logger:            &l,
		DefaultTenantEntitlements: repov1.TenantEntitlements{
			AuditLogs:                       scf.Runtime.DefaultTenantEntitlements.AuditLogs,
			PrometheusMetrics:               scf.Runtime.DefaultTenantEntitlements.PrometheusMetrics,
			StrictAdditionalMetadataFilters: scf.Runtime.DefaultTenantEntitlements.StrictAdditionalMetadataFilters,
			DurableStreams:                  scf.Runtime.DefaultTenantEntitlements.DurableStreams,
			ServerlessOperator:              scf.Runtime.DefaultTenantEntitlements.ServerlessOperator,
			SandboxOperator:                 scf.Runtime.DefaultTenantEntitlements.SandboxOperator,
			OperatorStepDirectCompletion:    scf.Runtime.DefaultTenantEntitlements.OperatorStepDirectCompletion,
		},
	}, nil
}

type ServerConfigFileOverride func(*server.ServerConfigFile)

// CreateServerFromConfig loads the server configuration and returns a server
func (c *ConfigLoader) CreateServerFromConfig(version string, overrides ...ServerConfigFileOverride) (cleanup func() error, res *server.ServerConfig, err error) {
	sharedFilePath := filepath.Join(c.directory, "server.yaml")

	configFileBytes, err := loaderutils.GetConfigBytes(sharedFilePath)

	if err != nil {
		return nil, nil, err
	}

	dc, err := c.InitDataLayer()
	if err != nil {
		return nil, nil, err
	}

	cf, err := LoadServerConfigFile(configFileBytes...)
	if err != nil {
		return nil, nil, err
	}

	for _, override := range overrides {
		override(cf)
	}

	c.applyLogWriter(&cf.Logger, &cf.AdditionalLoggers.Queue, &cf.AdditionalLoggers.PgxStats)

	if cf.VersionOverride != "" {
		version = cf.VersionOverride
	}

	return createControllerLayer(dc, cf, version)
}

func createControllerLayer(dc *database.Layer, cf *server.ServerConfigFile, version string) (cleanup func() error, res *server.ServerConfig, err error) {
	// checked before anything connects, so a bad value fails fast with nothing to clean up
	if err := validateDeliveryIntervals(&cf.Runtime); err != nil {
		return nil, nil, err
	}

	l := logger.NewStdErr(&cf.Logger, "server")
	queueLogger := logger.NewStdErr(&cf.AdditionalLoggers.Queue, "queue")

	tls, err := loaderutils.LoadServerTLSConfig(&cf.TLS)

	if err != nil {
		return nil, nil, fmt.Errorf("could not load TLS config: %w", err)
	}

	ss, err := cookie.NewUserSessionStore(
		cookie.WithSessionRepository(dc.V1.UserSession()),
		cookie.WithCookieAllowInsecure(cf.Auth.Cookie.Insecure),
		cookie.WithCookieDomain(cf.Auth.Cookie.Domain),
		cookie.WithCookieName(cf.Auth.Cookie.Name),
		cookie.WithCookieSecrets(getStrArr(cf.Auth.Cookie.Secrets)...),
		cookie.WithLogger(&l),
	)

	if err != nil {
		return nil, nil, fmt.Errorf("could not create session store: %w", err)
	}

	var mqv1 msgqueue.MessageQueue
	var pubsubv1 msgqueue.PubSub
	cleanup1 := func() error {
		return nil
	}
	cleanupPubSub := func() error {
		return nil
	}

	var ing ingestor.Ingestor

	if cf.MessageQueue.Enabled {
		switch strings.ToLower(cf.MessageQueue.Kind) {
		case "postgres":
			var cleanupv1 func() error

			cleanupv1, mqv1, err = pgmq.NewPostgresMQ(
				dc.V1.MessageQueue(),
				pgmq.WithLogger(&l),
				pgmq.WithQos(cf.MessageQueue.Postgres.Qos),
			)

			if err != nil {
				return nil, nil, fmt.Errorf("could not init postgres queue: %w", err)
			}

			cleanup1 = func() error {
				return cleanupv1()
			}
		case "rabbitmq":
			if cf.MessageQueue.RabbitMQ.URL == "" {
				return nil, nil, fmt.Errorf("using RabbitMQ as message queue requires a URL to be set")
			}

			var cleanupv1 func() error

			cleanupv1, mqv1, err = rabbitmq.New(
				rabbitmq.WithURL(cf.MessageQueue.RabbitMQ.URL),
				rabbitmq.WithLogger(&l),
				rabbitmq.WithQos(cf.MessageQueue.RabbitMQ.Qos),
				rabbitmq.WithMaxPubChannels(cf.MessageQueue.RabbitMQ.MaxPubChans),
				rabbitmq.WithMaxSubChannels(cf.MessageQueue.RabbitMQ.MaxSubChans),
				rabbitmq.WithGzipCompression(
					cf.MessageQueue.RabbitMQ.CompressionEnabled,
					cf.MessageQueue.RabbitMQ.CompressionThreshold,
				),
				rabbitmq.WithMessageRejection(cf.MessageQueue.RabbitMQ.EnableMessageRejection, cf.MessageQueue.RabbitMQ.MaxDeathCount),
			)

			if err != nil {
				return nil, nil, fmt.Errorf("could not init rabbitmq: %w", err)
			}

			cleanup1 = func() error {
				return cleanupv1()
			}
		}

		cleanupPubSub, pubsubv1, err = createPubSubV1(dc, cf, &l)

		if err != nil {
			return nil, nil, err
		}

		if cf.Runtime.DispatcherPubSubDeliveryEnabled {
			// the pull that recovers lost pub/sub messages finds assignments by assigned_at, which is
			// only written when unacked tasks are reassigned
			if !cf.Runtime.TaskOperationLimits.ReassignUnackedTasks {
				return nil, nil, fmt.Errorf("SERVER_DISPATCHER_PUBSUB_DELIVERY_ENABLED requires SERVER_REASSIGN_UNACKED_TASKS")
			}

			mqv1 = msgqueue.NewDispatcherPubSubDeliveryQueue(mqv1, pubsubv1)
		}

		ing, err = ingestor.NewIngestor(
			ingestor.WithMessageQueueV1(mqv1),
			ingestor.WithPubSub(pubsubv1),
			ingestor.WithRepositoryV1(dc.V1),
		)

		if err != nil {
			return nil, nil, fmt.Errorf("could not create ingestor: %w", err)
		}
	}

	var alerter errors.Alerter

	if cf.Alerting.Sentry.Enabled {
		alerter, err = sentry.NewSentryAlerter(&sentry.SentryAlerterOpts{
			DSN:         cf.Alerting.Sentry.DSN,
			Environment: cf.Alerting.Sentry.Environment,
			SampleRate:  cf.Alerting.Sentry.SampleRate,
		})

		if err != nil {
			return nil, nil, fmt.Errorf("could not create sentry alerter: %w", err)
		}
	} else {
		alerter = errors.NoOpAlerter{}
	}

	cleanupSecurityCheck := func() {}

	if cf.SecurityCheck.Enabled {
		var oauthProviders []string
		if cf.Auth.Google.Enabled {
			oauthProviders = append(oauthProviders, "google")
		}
		if cf.Auth.Github.Enabled {
			oauthProviders = append(oauthProviders, "github")
		}

		securityCheck := security.NewSecurityCheck(&security.DefaultSecurityCheck{
			Enabled:        cf.SecurityCheck.Enabled,
			Endpoint:       cf.SecurityCheck.Endpoint,
			Logger:         &l,
			Version:        version,
			MQKind:         cf.MessageQueue.Kind,
			OAuthProviders: oauthProviders,
			AuthDisabled:   authmode.IsDisabled,
			Embedded:       cf.Runtime.Embedded,
		}, dc.V1.SecurityCheck())

		securityCheckCtx, cancel := context.WithCancel(context.Background())
		cleanupSecurityCheck = func() {
			cancel()
			securityCheck.Shutdown()
		}

		go securityCheck.Start(securityCheckCtx)
	}

	var analyticsEmitter analytics.Analytics
	var feAnalyticsConfig *server.FePosthogConfig

	if cf.Analytics.Posthog.Enabled {
		flushInterval, _ := time.ParseDuration(cf.Analytics.AggregateFlushInterval)

		phAnalytics, phErr := posthog.NewPosthogAnalytics(&posthog.PosthogAnalyticsOpts{
			ApiKey:           cf.Analytics.Posthog.ApiKey,
			Endpoint:         cf.Analytics.Posthog.Endpoint,
			Logger:           &l,
			AggregateEnabled: cf.Analytics.AggregateEnabled,
			FlushInterval:    flushInterval,
			MaxKeys:          int64(cf.Analytics.AggregateMaxKeys),
			ServerURL:        cf.Runtime.ServerURL,
		})

		if phErr != nil {
			return nil, nil, fmt.Errorf("could not create posthog analytics: %w", phErr)
		}

		phAnalytics.Start()
		defer func() {
			if err != nil {
				if closeErr := phAnalytics.Close(); closeErr != nil {
					l.Error().Err(closeErr).Msg("error closing analytics emitter during cleanup")
				}
			}
		}()
		analyticsEmitter = phAnalytics

		if cf.Analytics.Posthog.FeApiKey != "" && cf.Analytics.Posthog.FeApiHost != "" {
			feAnalyticsConfig = &server.FePosthogConfig{
				ApiKey:  cf.Analytics.Posthog.FeApiKey,
				ApiHost: cf.Analytics.Posthog.FeApiHost,
			}
		}
	} else {
		analyticsEmitter = analytics.NoOpAnalytics{}
	}

	dc.V1.Tenant().RegisterCreateCallback(func(tenant *sqlcv1.Tenant) error {
		tenantId := tenant.ID

		analyticsEmitter.Tenant(tenantId, map[string]interface{}{
			"id":   tenantId.String(),
			"name": tenant.Name,
			"slug": tenant.Slug,
		})

		return nil
	})

	var pylon server.PylonConfig

	if cf.Pylon.Enabled {
		if cf.Pylon.AppID == "" {
			return nil, nil, fmt.Errorf("pylon app id is required")
		}

		pylon.AppID = cf.Pylon.AppID
		pylon.Secret = cf.Pylon.Secret
	}

	auth := server.AuthConfig{
		RestrictedEmailDomains: getStrArr(cf.Auth.RestrictedEmailDomains),
		ConfigFile:             cf.Auth,
	}

	if authmode.IsDisabled {
		l.Warn().Msg("This is an authdisabled build: dashboard/REST authentication is DISABLED and runs as the seed admin user. Never use this in production.")

		applyAuthDisabledOverrides(&cf.Runtime)
	}

	if cf.Auth.Google.Enabled {
		if cf.Auth.Google.ClientID == "" {
			return nil, nil, fmt.Errorf("google client id is required")
		}

		if cf.Auth.Google.ClientSecret == "" {
			return nil, nil, fmt.Errorf("google client secret is required")
		}

		gClient := oauth.NewGoogleClient(&oauth.Config{
			ClientID:     cf.Auth.Google.ClientID,
			ClientSecret: cf.Auth.Google.ClientSecret,
			BaseURL:      cf.Runtime.ServerURL,
			Scopes:       cf.Auth.Google.Scopes,
		})

		auth.GoogleOAuthConfig = gClient
	}

	if cf.Auth.Github.Enabled {
		if cf.Auth.Github.ClientID == "" {
			return nil, nil, fmt.Errorf("github client id is required")
		}

		if cf.Auth.Github.ClientSecret == "" {
			return nil, nil, fmt.Errorf("github client secret is required")
		}

		auth.GithubOAuthConfig = oauth.NewGithubClient(&oauth.Config{
			ClientID:     cf.Auth.Github.ClientID,
			ClientSecret: cf.Auth.Github.ClientSecret,
			BaseURL:      cf.Runtime.ServerURL,
			Scopes:       cf.Auth.Github.Scopes,
		})
	}

	encryptionSvc, err := LoadEncryptionSvc(cf)

	if err != nil {
		return nil, nil, fmt.Errorf("could not load encryption service: %w", err)
	}

	jwtEncryptionSvc := encryptionSvc

	tokenOpts := &token.TokenOpts{
		Issuer:               cf.Runtime.ServerURL,
		Audience:             cf.Runtime.ServerURL,
		GRPCBroadcastAddress: cf.Runtime.GRPCBroadcastAddress,
		ServerURL:            cf.Runtime.ServerURL,
	}

	if authmode.IsDisabled {
		jwtEncryptionSvc, err = encryption.NewInsecureJWTEncryption(authmode.EmbeddedPrivateKeyset(), authmode.EmbeddedPublicKeyset())

		if err != nil {
			return nil, nil, fmt.Errorf("could not load authdisabled keyset: %w", err)
		}

		tokenOpts.Issuer = authmode.EmbeddedTokenIssuer
		tokenOpts.Audience = authmode.EmbeddedTokenAudience
		tokenOpts.ServerURL = authmode.EmbeddedTokenServerURL
		tokenOpts.GRPCBroadcastAddress = authmode.EmbeddedTokenGRPCAddress
	}

	auth.JWTManager, err = token.NewJWTManager(jwtEncryptionSvc, dc.V1.APIToken(), tokenOpts)

	if err != nil {
		return nil, nil, fmt.Errorf("could not create JWT manager: %w", err)
	}

	if cf.Auth.ControlPlaneExchangeTokenConfig.Enabled {
		if cf.Auth.ControlPlaneExchangeTokenConfig.JWTPublicKeyset == "" && cf.Auth.ControlPlaneExchangeTokenConfig.JWTPublicKeysetFile == "" {
			return nil, nil, fmt.Errorf("control plane exchange token JWT public keyset is required when exchange token config is enabled (set jwtPublicKeyset or jwtPublicKeysetFile)")
		}

		publicJwt := cf.Auth.ControlPlaneExchangeTokenConfig.JWTPublicKeyset

		if cf.Auth.ControlPlaneExchangeTokenConfig.JWTPublicKeysetFile != "" {
			keysetBytes, keyErr := os.ReadFile(cf.Auth.ControlPlaneExchangeTokenConfig.JWTPublicKeysetFile)

			if keyErr != nil {
				return nil, nil, fmt.Errorf("could not read control plane exchange token JWT public keyset file: %w", keyErr)
			}

			publicJwt = strings.TrimSpace(string(keysetBytes))
		}

		publicJWTHandle, handleErr := encryption.InsecureHandleFromBytes([]byte(publicJwt))

		if handleErr != nil {
			return nil, nil, fmt.Errorf("could not create keyset handle from control plane exchange token JWT public keyset: %w", handleErr)
		}

		auth.ExchangeTokenClient, err = exchangetoken.NewExchangeTokenClient(publicJWTHandle, &exchangetoken.ExchangeTokenOpts{
			Issuer:   cf.Auth.ControlPlaneExchangeTokenConfig.Issuer,
			Audience: cf.Auth.ControlPlaneExchangeTokenConfig.Audience,
		})

		if err != nil {
			return nil, nil, fmt.Errorf("could not create exchange token client: %w", err)
		}
	}

	var emailSvc email.EmailService = &email.NoOpService{}

	switch strings.ToLower(cf.Email.Kind) {
	case "postmark":
		if !cf.Email.Postmark.Enabled {
			break
		}
		emailSvc = postmark.NewPostmarkClient(
			cf.Email.Postmark.ServerKey,
			cf.Email.Postmark.FromEmail,
			cf.Email.Postmark.FromName,
			cf.Email.Postmark.SupportEmail,
		)

	case "smtp":
		if !cf.Email.SMTP.Enabled {
			break
		}
		emailSvc, err = smtp.NewSMTPService(
			cf.Email.SMTP.ServerAddr,
			cf.Email.SMTP.BasicAuth.Username,
			cf.Email.SMTP.BasicAuth.Password,
			cf.Email.SMTP.FromEmail,
			cf.Email.SMTP.FromName,
			cf.Email.SMTP.SupportEmail,
		)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to create SMTP service: %w", err)
		}
	default:
		return nil, nil, fmt.Errorf("invalid email provider of type %s, must be 'postmark' or 'smtp'", cf.Email.Kind)
	}

	additionalOAuthConfigs := make(map[string]*oauth2.Config)

	if cf.TenantAlerting.Slack.Enabled {
		additionalOAuthConfigs["slack"] = oauth.NewSlackClient(&oauth.Config{
			ClientID:     cf.TenantAlerting.Slack.SlackAppClientID,
			ClientSecret: cf.TenantAlerting.Slack.SlackAppClientSecret,
			BaseURL:      cf.Runtime.ServerURL,
			Scopes:       cf.TenantAlerting.Slack.SlackAppScopes,
		})
	}

	v := validator.NewDefaultValidator()

	promGate := prometheus.NewGate(func(ctx context.Context, tenantId uuid.UUID) (bool, error) {
		return dc.V1.TenantEntitlement().HasEntitlement(ctx, tenantId, repov1.EntitlementPrometheusMetrics)
	}, cf.Prometheus.TenantScoped, &l)

	outbox, cleanupOutbox, err := newOutbox(dc.Pool, l)

	if err != nil {
		return nil, nil, fmt.Errorf("could not create outbox: %w", err)
	}

	ieo := repov1.NewLazyInternalEventOutbox(
		func() (*repov1.InternalEventOutboxBackend, error) { return newInternalEventOutbox(dc.Pool, l) },
		cf.Runtime.InternalEventOutboxEnabled,
		cf.Runtime.InternalEventOutboxPollInterval,
		&l,
	)

	dc.V1.SetInternalEventOutbox(ieo)

	schedulingPoolV1, cleanupSchedulingPoolV1, err := v1.NewSchedulingPool(
		dc.V1.Scheduler(),
		dc.V1.Tasks(),
		outbox,
		&queueLogger,
		cf.Runtime.SingleQueueLimit,
		cf.Runtime.SchedulerConcurrencyRateLimit,
		cf.Runtime.SchedulerConcurrencyPollingMinInterval,
		cf.Runtime.SchedulerConcurrencyPollingMaxInterval,
		cf.Runtime.SchedulerCheckActiveMinInterval,
		cf.Runtime.SchedulerCheckActiveMaxInterval,
		cf.Runtime.SchedulerAdvisoryLockTimeout,
		cf.Runtime.OptimisticSchedulingEnabled,
		cf.Runtime.OptimisticSchedulingSlots,
		cf.Runtime.ConcurrencyInMemoryIndexEnabled,
		promGate,
	)

	if err != nil {
		return nil, nil, fmt.Errorf("could not create scheduling pool (v1): %w", err)
	}

	schedulingPoolV1.AddExtension(v1.NewPrometheusExtension(promGate))

	cleanup = func() error {
		l.Debug().Msg("cleaning up server config")

		cleanupSecurityCheck()

		cleanupOutbox()
		ieo.Close()

		if err := cleanupSchedulingPoolV1(); err != nil {
			return fmt.Errorf("error cleaning up scheduling pool (v1): %w", err)
		}

		if err := cleanup1(); err != nil {
			return fmt.Errorf("error cleaning up rabbitmq: %w", err)
		}

		if err := cleanupPubSub(); err != nil {
			return fmt.Errorf("error cleaning up pubsub: %w", err)
		}

		if closeErr := analyticsEmitter.Close(); closeErr != nil {
			l.Error().Err(closeErr).Msg("error closing analytics emitter")
		}

		return nil
	}

	services := cf.Services

	// edge case to support backwards-compatibility with the services array in the config file
	if cf.ServicesString != "" {
		services = strings.Split(cf.ServicesString, " ")
	}

	pausedControllers := make(map[string]bool)

	if cf.PausedControllers != "" {
		for _, controller := range strings.Split(cf.PausedControllers, " ") {
			pausedControllers[controller] = true
		}
	}

	if cf.Runtime.AllowedOriginsString != "" {
		cf.Runtime.AllowedOrigins = getStrArr(cf.Runtime.AllowedOriginsString)
	}

	if cf.Runtime.OperatorInfraBlockedCIDRsString != "" {
		cf.Runtime.OperatorInfraBlockedCIDRs = getStrArr(cf.Runtime.OperatorInfraBlockedCIDRsString)
	}

	if cf.Runtime.SandboxOperator.BlocklistExceptionsString != "" {
		cf.Runtime.SandboxOperator.BlocklistExceptions = strings.Fields(cf.Runtime.SandboxOperator.BlocklistExceptionsString)
	}

	// The API server creates tenant rows with this value, so it is checked whether or not the
	// in-engine operator is enabled.
	if err := serverlessoperator.ValidateEndpointPartitionCount(cf.Runtime.ServerlessOperator.EndpointPartitionCount); err != nil {
		return nil, nil, err
	}

	if cf.Runtime.Monitoring.TLSRootCAFile == "" {
		cf.Runtime.Monitoring.TLSRootCAFile = cf.TLS.TLSRootCAFile
	}

	internalClientFactory, err := loadInternalClient(&l, &cf.InternalClient, cf.TLS, cf.Runtime.GRPCBroadcastAddress, cf.Runtime.GRPCInsecure)

	if err != nil {
		return nil, nil, fmt.Errorf("could not load internal client: %w", err)
	}

	if cf.Runtime.FrontendURL == "" {
		cf.Runtime.FrontendURL = cf.Runtime.ServerURL
	}

	return cleanup, &server.ServerConfig{
		Alerter:                alerter,
		Analytics:              analyticsEmitter,
		FePosthog:              feAnalyticsConfig,
		Pylon:                  &pylon,
		Runtime:                cf.Runtime,
		PayloadStore:           cf.PayloadStore,
		Auth:                   auth,
		Encryption:             encryptionSvc,
		Layer:                  dc,
		MessageQueueV1:         mqv1,
		PubSubV1:               pubsubv1,
		Services:               services,
		PausedControllers:      pausedControllers,
		InternalClientFactory:  internalClientFactory,
		Logger:                 &l,
		TLSConfig:              tls,
		SessionStore:           ss,
		Validator:              v,
		Ingestor:               ing,
		OpenTelemetry:          cf.OpenTelemetry,
		Prometheus:             cf.Prometheus,
		PrometheusGate:         promGate,
		Observability:          cf.Observability,
		Email:                  emailSvc,
		TenantAlerter:          alerting.New(dc.V1, encryptionSvc, cf.Runtime.FrontendURL, emailSvc),
		AdditionalOAuthConfigs: additionalOAuthConfigs,
		AdditionalLoggers:      cf.AdditionalLoggers,
		EnableDataRetention:    cf.EnableDataRetention,
		EnableWorkerRetention:  cf.EnableWorkerRetention,
		SchedulingPoolV1:       schedulingPoolV1,
		AuditLogOutbox:         repov1.NewAuditLogOutbox(outbox, dc.Pool),
		Version:                version,
		Sampling:               cf.Sampling,
		Operations:             cf.OLAP,
		CronOperations:         cf.CronOperations,
		OLAPStatusUpdates:      cf.OLAPStatusUpdates,
		MQMaxDeathCount:        cf.MessageQueue.RabbitMQ.MaxDeathCount,
	}, nil
}

// createPubSubV1 constructs the best-effort pub/sub with strictly disjoint
// pooled resources: its own AMQP connections/channel pools, or its own small
// pgx pool on the direct database URL. The result is wrapped in the
// DisableTenantPubs gate.
func createPubSubV1(dc *database.Layer, cf *server.ServerConfigFile, l *zerolog.Logger) (cleanup func() error, ps msgqueue.PubSub, err error) {
	pubsubKind, pubsubURL := resolvePubSubKindAndURL(cf)
	kind := strings.ToLower(pubsubKind)

	switch kind {
	case "postgres":
		// never dc.Pool and never the pgbouncer URL: the pub/sub owns its pool,
		// and LISTEN does not survive transaction pooling
		pubsubPoolConfig, err := pgxpool.ParseConfig(dc.DirectDatabaseURL)

		if err != nil {
			return nil, nil, fmt.Errorf("could not parse direct database url for pubsub: %w", err)
		}

		setPgxApplicationName(pubsubPoolConfig, cf.OpenTelemetry.ServiceName+":pubsub")

		pubsubPoolConfig.MaxConns = cf.MessageQueue.PubSub.Postgres.MaxConns
		pubsubPoolConfig.MinConns = cf.MessageQueue.PubSub.Postgres.MinConns
		pubsubPoolConfig.ConnConfig.Tracer = newOTelPgxTracer()

		boundPgxConnect(pubsubPoolConfig.ConnConfig, dc.DialTimeout, dc.ConnectTimeout)

		pubsubPool, err := pgxpool.NewWithConfig(context.Background(), pubsubPoolConfig)

		if err != nil {
			return nil, nil, fmt.Errorf("could not create pubsub pool: %w", err)
		}

		pubsubRepo, cleanupPubSubRepo := repov1.NewMessageQueueRepositoryWithPool(l, pubsubPool)

		cleanupPg, pgps, err := pgmq.NewPubSub(
			pubsubRepo,
			pgmq.WithPubSubLogger(l),
			pgmq.WithPubSubPool(pubsubPool),
		)

		if err != nil {
			pubsubPool.Close()
			return nil, nil, fmt.Errorf("could not init postgres pubsub: %w", err)
		}

		ps = pgps
		cleanup = func() error {
			if err := cleanupPg(); err != nil {
				return err
			}

			if err := cleanupPubSubRepo(); err != nil {
				return err
			}

			pubsubPool.Close()
			return nil
		}
	case "rabbitmq":
		if pubsubURL == "" {
			return nil, nil, fmt.Errorf("using RabbitMQ as pubsub requires a URL to be set")
		}

		cleanupRmq, rmqps, err := rabbitmq.NewPubSub(
			rabbitmq.WithPubSubURL(pubsubURL),
			rabbitmq.WithPubSubLogger(l),
			rabbitmq.WithPubSubMaxPubChannels(cf.MessageQueue.PubSub.RabbitMQ.MaxPubChans),
			rabbitmq.WithPubSubMaxSubChannels(cf.MessageQueue.PubSub.RabbitMQ.MaxSubChans),
			// compression settings inherit from the durable queue: both sides
			// publish to the same tenant exchanges, so they must agree
			rabbitmq.WithPubSubGzip(
				cf.MessageQueue.RabbitMQ.CompressionEnabled,
				cf.MessageQueue.RabbitMQ.CompressionThreshold,
			),
		)

		if err != nil {
			return nil, nil, fmt.Errorf("could not init rabbitmq pubsub: %w", err)
		}

		ps = rmqps
		cleanup = cleanupRmq
	case "nats":
		natsURL := cf.MessageQueue.PubSub.NATS.URL

		if natsURL == "" {
			return nil, nil, fmt.Errorf("using NATS as pubsub requires a URL to be set")
		}

		cleanupNats, natsps, err := natsmq.NewPubSub(
			natsmq.WithPubSubURL(natsURL),
			natsmq.WithPubSubUsername(cf.MessageQueue.PubSub.NATS.Username),
			natsmq.WithPubSubPassword(cf.MessageQueue.PubSub.NATS.Password),
			natsmq.WithPubSubTLSEnabled(cf.MessageQueue.PubSub.NATS.TLSEnabled),
			natsmq.WithPubSubTLSRootCAFile(cf.MessageQueue.PubSub.NATS.TLSRootCAFile),
			natsmq.WithPubSubSubjectPrefix(cf.MessageQueue.PubSub.NATS.SubjectPrefix),
			natsmq.WithPubSubLogger(l),
		)

		if err != nil {
			return nil, nil, fmt.Errorf("could not init nats pubsub: %w", err)
		}

		ps = natsps
		cleanup = cleanupNats
	default:
		return nil, nil, fmt.Errorf("invalid pubsub kind %q, must be 'rabbitmq', 'postgres', or 'nats'", pubsubKind)
	}

	return cleanup, msgqueue.NewGatedPubSub(msgqueue.NewInstrumentedPubSub(ps, kind), cf.Runtime.DisableTenantPubs), nil
}

// resolvePubSubKindAndURL resolves the pub/sub kind and rabbit URL, inheriting
// from the resolved durable msgQueue settings when unset. This is the config
// backwards-compatibility invariant: a deployment configured only with today's
// durable variables (including the legacy SERVER_TASKQUEUE_* aliases) gets a
// fully working pub/sub path with zero new configuration.
func resolvePubSubKindAndURL(cf *server.ServerConfigFile) (kind string, rabbitURL string) {
	kind = cf.MessageQueue.PubSub.Kind

	if kind == "" {
		kind = cf.MessageQueue.Kind
	}

	rabbitURL = cf.MessageQueue.PubSub.RabbitMQ.URL

	if rabbitURL == "" {
		rabbitURL = cf.MessageQueue.RabbitMQ.URL
	}

	return kind, rabbitURL
}

func getStrArr(v string) []string {
	return strings.Split(v, " ")
}

// LoadDataEncryptionSvc builds an encryption service for data at rest only, from the master
// keyset or the CloudKMS settings, without the JWT keysets LoadEncryptionSvc also requires. It
// is for processes that encrypt and decrypt database columns but never mint or verify tokens,
// such as the out-of-process serverless operator; the service's JWT handles are nil.
func LoadDataEncryptionSvc(cf *server.EncryptionConfigFile) (encryption.EncryptionService, error) {
	hasLocalMasterKeyset := cf.MasterKeyset != "" || cf.MasterKeysetFile != ""
	isCloudKMSEnabled := cf.CloudKMS.Enabled

	if !hasLocalMasterKeyset && !isCloudKMSEnabled {
		return nil, fmt.Errorf("encryption is required")
	}

	if hasLocalMasterKeyset && isCloudKMSEnabled {
		return nil, fmt.Errorf("cannot use both encryption and cloud kms")
	}

	if isCloudKMSEnabled {
		encryptionSvc, err := encryption.NewCloudKMSDataEncryption(cf.CloudKMS.KeyURI, []byte(cf.CloudKMS.CredentialsJSON))

		if err != nil {
			return nil, fmt.Errorf("could not create CloudKMS encryption service: %w", err)
		}

		return encryptionSvc, nil
	}

	masterKeyset, err := loadMasterKeyset(cf)

	if err != nil {
		return nil, err
	}

	encryptionSvc, err := encryption.NewLocalDataEncryption(masterKeyset)

	if err != nil {
		return nil, fmt.Errorf("could not create raw keyset encryption service: %w", err)
	}

	return encryptionSvc, nil
}

// loadMasterKeyset returns the local master keyset, reading it from MasterKeysetFile when that
// is set and from MasterKeyset otherwise.
func loadMasterKeyset(cf *server.EncryptionConfigFile) ([]byte, error) {
	if cf.MasterKeysetFile != "" {
		masterKeysetBytes, err := loaderutils.GetFileBytes(cf.MasterKeysetFile)

		if err != nil {
			return nil, fmt.Errorf("could not load master keyset file: %w", err)
		}

		return masterKeysetBytes, nil
	}

	return []byte(cf.MasterKeyset), nil
}

func LoadEncryptionSvc(cf *server.ServerConfigFile) (encryption.EncryptionService, error) {
	var err error

	hasLocalMasterKeyset := cf.Encryption.MasterKeyset != "" || cf.Encryption.MasterKeysetFile != ""
	isCloudKMSEnabled := cf.Encryption.CloudKMS.Enabled

	if !hasLocalMasterKeyset && !isCloudKMSEnabled {
		return nil, fmt.Errorf("encryption is required")
	}

	if hasLocalMasterKeyset && isCloudKMSEnabled {
		return nil, fmt.Errorf("cannot use both encryption and cloud kms")
	}

	hasJWTKeys := (cf.Encryption.JWT.PublicJWTKeyset != "" || cf.Encryption.JWT.PublicJWTKeysetFile != "") &&
		(cf.Encryption.JWT.PrivateJWTKeyset != "" || cf.Encryption.JWT.PrivateJWTKeysetFile != "")

	if !hasJWTKeys {
		return nil, fmt.Errorf("jwt encryption is required")
	}

	privateJWT := cf.Encryption.JWT.PrivateJWTKeyset

	if cf.Encryption.JWT.PrivateJWTKeysetFile != "" {
		privateJWTBytes, err := loaderutils.GetFileBytes(cf.Encryption.JWT.PrivateJWTKeysetFile)

		if err != nil {
			return nil, fmt.Errorf("could not load private jwt keyset file: %w", err)
		}

		privateJWT = string(privateJWTBytes)
	}

	publicJWT := cf.Encryption.JWT.PublicJWTKeyset

	if cf.Encryption.JWT.PublicJWTKeysetFile != "" {
		publicJWTBytes, err := loaderutils.GetFileBytes(cf.Encryption.JWT.PublicJWTKeysetFile)

		if err != nil {
			return nil, fmt.Errorf("could not load public jwt keyset file: %w", err)
		}

		publicJWT = string(publicJWTBytes)
	}

	var encryptionSvc encryption.EncryptionService

	if hasLocalMasterKeyset {
		masterKeyset, err := loadMasterKeyset(&cf.Encryption)

		if err != nil {
			return nil, err
		}

		encryptionSvc, err = encryption.NewLocalEncryption(
			masterKeyset,
			[]byte(privateJWT),
			[]byte(publicJWT),
		)

		if err != nil {
			return nil, fmt.Errorf("could not create raw keyset encryption service: %w", err)
		}
	}

	if isCloudKMSEnabled {
		encryptionSvc, err = encryption.NewCloudKMSEncryption(
			cf.Encryption.CloudKMS.KeyURI,
			[]byte(cf.Encryption.CloudKMS.CredentialsJSON),
			[]byte(privateJWT),
			[]byte(publicJWT),
		)

		if err != nil {
			return nil, fmt.Errorf("could not create CloudKMS encryption service: %w", err)
		}
	}

	return encryptionSvc, nil
}

func applyAuthDisabledOverrides(rt *server.ConfigFileRuntime) {
	rt.AllowCreateTenant = false
	rt.AllowSignup = false
	rt.AllowInvites = false
	rt.AllowChangePassword = false
}

func loadInternalClient(l *zerolog.Logger, conf *server.InternalClientTLSConfigFile, baseServerTLS shared.TLSConfigFile, grpcBroadcastAddress string, grpcInsecure bool) (*clientv1.GRPCClientFactory, error) {
	// get gRPC broadcast address
	broadcastAddress := grpcBroadcastAddress

	if conf.InternalGRPCBroadcastAddress != "" {
		broadcastAddress = conf.InternalGRPCBroadcastAddress
	}

	tlsServerName := conf.TLSServerName

	if tlsServerName == "" {
		// parse host from broadcast address
		host, _, err := net.SplitHostPort(broadcastAddress)

		if err != nil {
			return nil, fmt.Errorf("could not parse host from broadcast address %s: %w", broadcastAddress, err)
		}

		tlsServerName = host
	}

	// construct TLS config
	var base shared.TLSConfigFile

	if conf.InheritBase {
		base = baseServerTLS

		if grpcInsecure {
			base.TLSStrategy = "none"
		}
	} else {
		base = conf.Base
	}

	tlsConfig, err := loaderutils.LoadClientTLSConfig(&client.ClientTLSConfigFile{
		Base:          base,
		TLSServerName: tlsServerName,
	}, tlsServerName)

	if err != nil {
		return nil, fmt.Errorf("could not load client TLS config: %w", err)
	}

	return clientv1.NewGRPCClientFactory(
		clientv1.WithHostPort(broadcastAddress),
		clientv1.WithTLS(tlsConfig),
		clientv1.WithLogger(l),
	), nil
}

// checkDatabaseTimezone validates that the database instance timezone is set to UTC.
// It creates a temporary connection to check the timezone without using the AfterConnect hook.
func checkDatabaseTimezone(connConfig *pgx.ConnConfig, dbName string, dbLabel string, l *zerolog.Logger) error {
	tempConn, err := pgx.ConnectConfig(context.Background(), connConfig)
	if err != nil {
		return fmt.Errorf("could not create temporary connection to %s to check timezone: %w", dbLabel, err)
	}
	defer tempConn.Close(context.Background())

	var dbTimezone string
	if err := tempConn.QueryRow(context.Background(), "SHOW timezone").Scan(&dbTimezone); err != nil {
		return fmt.Errorf("could not query %s timezone: %w", dbLabel, err)
	}

	// Accept both "UTC" and "Etc/UTC" as valid UTC timezones
	if dbTimezone != "UTC" && dbTimezone != "Etc/UTC" {
		if dbName == "" {
			dbName = "<your_database_name>"
		}
		return fmt.Errorf(
			"%s instance timezone is set to '%s' but must be 'UTC' or 'Etc/UTC'\n"+
				"This check ensures time-based operations work correctly across all sessions\n"+
				"To fix this issue, you have two options:\n"+
				"  1. Set your PostgreSQL instance timezone to UTC by running: ALTER DATABASE %s SET TIMEZONE='UTC'\n"+
				"  2. Disable this check by setting the environment variable: DATABASE_ENFORCE_UTC_TIMEZONE=false\n"+
				"Note: Disabling this check is not recommended as it may lead to timezone-related issues",
			dbLabel, dbTimezone, dbName,
		)
	}

	l.Info().Msgf("%s instance timezone verified: %s", dbLabel, dbTimezone)
	return nil
}

// warnIfPgBouncerTimeoutsDisabled logs a warning when server connections behind PgBouncer start
// without a statement or idle-in-transaction timeout. In transaction pooling mode, the AfterConnect
// SETs reach only the server connection that served them, so the other server connections run with
// their defaults. reset_val holds that default, for the role and database PgBouncer logs in with,
// and SETs that other clients left on the server connection don't change it.
func warnIfPgBouncerTimeoutsDisabled(connConfig *pgx.ConnConfig, l *zerolog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	conn, err := pgx.ConnectConfig(ctx, connConfig)
	if err != nil {
		l.Warn().Err(err).Msg("could not check database timeouts")
		return
	}
	defer conn.Close(context.Background())

	rows, err := conn.Query(
		ctx,
		"SELECT name, reset_val FROM pg_settings WHERE name IN ('statement_timeout', 'idle_in_transaction_session_timeout')",
	)
	if err != nil {
		l.Warn().Err(err).Msg("could not check database timeouts")
		return
	}

	var disabled []string

	for rows.Next() {
		var name, resetVal string

		if err := rows.Scan(&name, &resetVal); err != nil {
			l.Warn().Err(err).Msg("could not check database timeouts")
			return
		}

		// PgBouncer applies parameters from the connection string (track_extra_parameters) on top of
		// the server default.
		if _, ok := connConfig.RuntimeParams[name]; ok {
			continue
		}

		if resetVal == "0" {
			disabled = append(disabled, name)
		}
	}

	if err := rows.Err(); err != nil {
		l.Warn().Err(err).Msg("could not check database timeouts")
		return
	}

	if len(disabled) > 0 {
		l.Warn().Strs("settings", disabled).Msg(
			"database connections behind PgBouncer run without these timeouts, " +
				"see https://docs.hatchet.run/self-hosting/using-pgbouncer#statement-timeouts",
		)
	}
}

// setPgxApplicationName sets application_name on the pool config unless the
// connection string already provided one explicitly.
func setPgxApplicationName(config *pgxpool.Config, appName string) {
	if config.ConnConfig.RuntimeParams["application_name"] != "" {
		return
	}

	config.ConnConfig.RuntimeParams["application_name"] = appName
}

func newOTelPgxTracer() *otelpgx.Tracer {
	return otelpgx.NewTracer(
		otelpgx.WithDisableSQLStatementInAttributes(),
		otelpgx.WithTrimSQLInSpanName(),
		otelpgx.WithSpanNameFunc(sqlcSpanName),
	)
}

// sqlcSpanName extracts the query name from sqlc's "-- name: QueryName :verb"
// comment that prefixes every generated SQL constant. For ad-hoc queries without
// the comment, it falls back to the first 6 words of the statement.
func sqlcSpanName(stmt string) string {
	if after, ok := strings.CutPrefix(stmt, "-- name: "); ok {
		if end := strings.IndexAny(after, " \n"); end > 0 {
			return after[:end]
		}
		// Fallback: if there is no space or newline after the query name,
		// use the trimmed remainder as the span name instead of falling
		// back to the entire SQL statement.
		if trimmed := strings.TrimSpace(after); trimmed != "" {
			return trimmed
		}
	}
	return firstNWords(stmt, 6)
}

func firstNWords(s string, n int) string {
	s = strings.TrimSpace(s)
	end := 0
	for i := 0; i < n; i++ {
		next := strings.IndexByte(s[end:], ' ')
		if next < 0 {
			return strings.ToUpper(s)
		}
		end += next + 1
	}
	return strings.ToUpper(strings.TrimSpace(s[:end]))
}

// validateDeliveryIntervals rejects values that would only fail later: the intervals feed
// time.NewTicker in background goroutines, which panics on a non-positive duration. They are checked
// whether or not the features are switched on, since every engine that applies internal events drains
// the outbox and any dispatcher may start the pull once another engine sends it pub/sub messages.
func validateDeliveryIntervals(rt *server.ConfigFileRuntime) error {
	// a floor rather than just > 0: the outbox polls each shard and the pull queries every connected
	// worker's runtimes, so a tiny interval turns either into a busy loop against the database
	const minInterval = 100 * time.Millisecond

	if rt.InternalEventOutboxPollInterval < minInterval {
		return fmt.Errorf("SERVER_INTERNAL_EVENT_OUTBOX_POLL_INTERVAL must be at least %s, got %s", minInterval, rt.InternalEventOutboxPollInterval)
	}

	if rt.DispatcherPullInterval < minInterval {
		return fmt.Errorf("SERVER_DISPATCHER_PULL_INTERVAL must be at least %s, got %s", minInterval, rt.DispatcherPullInterval)
	}

	if rt.DispatcherPullGrace < 0 {
		return fmt.Errorf("SERVER_DISPATCHER_PULL_GRACE must not be negative, got %s", rt.DispatcherPullGrace)
	}

	// ReassignUnackedTasks takes assignments unacked for a minute (tasks.sql ReassignUnackedTasks), so a
	// pull that only looks that late would never recover anything before reassign does, at the cost
	// of a retry
	if rt.TaskOperationLimits.ReassignUnackedTasks && rt.DispatcherPullGrace+rt.DispatcherPullInterval >= time.Minute {
		return fmt.Errorf("SERVER_DISPATCHER_PULL_GRACE plus SERVER_DISPATCHER_PULL_INTERVAL must be under the 1m reassign cutoff, got %s", rt.DispatcherPullGrace+rt.DispatcherPullInterval)
	}

	return nil
}

// newInternalEventOutbox gives the internal event outbox its own small pool. Processing a batch holds a
// transaction (and its topic lock) while the handler opens transactions on the engine's pool; with a
// shared pool, busy drains could hold every connection while waiting for another. Writes are unaffected:
// they go through the completing transaction, which comes from the engine's pool.
func newInternalEventOutbox(enginePool *pgxpool.Pool, l zerolog.Logger) (*repov1.InternalEventOutboxBackend, error) {
	cfg := enginePool.Config().Copy()
	// one connection per shard's held transaction, one for the retry loop, plus headroom for pgoutbox's
	// maintenance
	cfg.MaxConns = int32(repov1.InternalEventOutboxShards + 3) // nolint: gosec
	cfg.MinConns = 0

	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)

	if err != nil {
		return nil, fmt.Errorf("could not create internal event outbox pool: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	// Internal events must never expire: a dropped event is a DAG step that never runs. pgoutbox has no
	// "never" for a topic (zero is stored as unset, which takes the 24h default of the engine's main
	// outbox, sharing the same topics table), so the topics get an explicit expiration nothing reaches.
	const noExpiration = 100 * 365 * 24 * time.Hour

	opts := []pgoutbox.OutboxOpt{pgoutbox.WithAutoMigrate(false), pgoutbox.WithLogger(l)}

	for shard := range repov1.InternalEventOutboxShards {
		opts = append(opts,
			pgoutbox.WithTopicExpiration(repov1.InternalEventOutboxTopic(shard), noExpiration),
			pgoutbox.WithTopicExpiration(repov1.InternalEventRetryTopic(shard), noExpiration),
			pgoutbox.WithTopicExpiration(repov1.InternalEventParkedTopic(shard), noExpiration),
		)
	}

	outbox, err := pgoutbox.NewOutbox(ctx, pool, opts...)

	if err != nil {
		cancel()
		pool.Close()
		return nil, fmt.Errorf("could not create internal event outbox: %w", err)
	}

	return &repov1.InternalEventOutboxBackend{
		Outbox: outbox,
		Pool:   pool,
		Close: func() {
			cancel()
			pool.Close()
		},
	}, nil
}

func newOutbox(pool *pgxpool.Pool, l zerolog.Logger) (pgoutbox.Outbox, func(), error) {
	ctx, cancel := context.WithCancel(context.Background()) // nolint:govet

	// the outbox shares the engine's database connection pool, this means that we need to be
	// careful not to cause deadlocks by opening a tx inside of a tx. The outbox methods all have a tx-scoped
	// method which should be used instead of the non-scoped versions.
	outbox, err := pgoutbox.NewOutbox(
		ctx,
		pool,
		pgoutbox.WithAutoMigrate(false),
		pgoutbox.WithLogger(l),
		pgoutbox.WithDefaultExpiration(24*time.Hour),
	)

	if err != nil {
		return nil, nil, fmt.Errorf("could not create outbox: %w", err) // nolint:govet
	}

	return outbox, cancel, nil
}
