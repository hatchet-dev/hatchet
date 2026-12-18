package api

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hatchet-dev/hatchet/api/v1/server/run"
	"github.com/hatchet-dev/hatchet/pkg/authmode"
	"github.com/hatchet-dev/hatchet/pkg/config/loader"
	"github.com/hatchet-dev/hatchet/pkg/config/server"
	"github.com/hatchet-dev/hatchet/pkg/shardenrollment"
	"github.com/hatchet-dev/hatchet/pkg/shardstream/dialer"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

func init() {
	svcName := os.Getenv("SERVER_OTEL_SERVICE_NAME")
	collectorURL := os.Getenv("SERVER_OTEL_COLLECTOR_URL")
	insecure := os.Getenv("SERVER_OTEL_INSECURE")
	traceIDRatio := os.Getenv("SERVER_OTEL_TRACE_ID_RATIO")
	collectorAuth := os.Getenv("SERVER_OTEL_COLLECTOR_AUTH")

	var insecureBool bool

	if insecureStr := strings.ToLower(strings.TrimSpace(insecure)); insecureStr == "t" || insecureStr == "true" {
		insecureBool = true
	}

	// we do this to we get the tracer set globally, which is needed by some of the otel
	// integrations for the database before start
	_, err := telemetry.InitTracer(&telemetry.TracerOpts{
		ServiceName:   svcName,
		CollectorURL:  collectorURL,
		TraceIdRatio:  traceIDRatio,
		Insecure:      insecureBool,
		CollectorAuth: collectorAuth,
	})

	if err != nil {
		panic(fmt.Errorf("could not initialize tracer: %w", err))
	}

	_, err = telemetry.InitMeter(&telemetry.TracerOpts{
		ServiceName:   svcName,
		CollectorURL:  collectorURL,
		Insecure:      insecureBool,
		CollectorAuth: collectorAuth,
	})

	if err != nil {
		panic(fmt.Errorf("could not initialize meter: %w", err))
	}
}

// Start runs the standalone or Lite API until interrupted.
func Start(
	cf *loader.ConfigLoader,
	interruptCh <-chan interface{},
	version string,
	overrides ...loader.ServerConfigFileOverride,
) (err error) {
	// init the repository
	configCleanup, server, err := cf.CreateServerFromConfig(version, overrides...)
	if err != nil {
		return fmt.Errorf("error loading server config: %w", err)
	}

	defer func() { err = errors.Join(err, configCleanup()) }()

	repo := server.V1.Sync()
	startupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	if authmode.IsDisabled || server.Auth.ConfigFile.DirectUserLoginDisabled() || server.ShardStream.Enabled {
		// A pending import can resume without the token. Never let a different
		// authentication mode or fleet stream take over during that recovery.
		locked, err := repo.ShardIdentityWritesLocked(startupCtx, repo.Pool())
		cancel()
		if err != nil {
			return fmt.Errorf("checking Cloud enrollment: %w", err)
		}
		if locked || os.Getenv("HATCHET_CLOUD_ENROLLMENT_TOKEN") != "" {
			return errors.New("Cloud enrollment requires authentication and cannot be combined with static exchange tokens or a fleet shard stream")
		}
	} else {
		server.Auth.CloudEnrollment = managedExchange(func(ctx context.Context) (*shardenrollment.ExchangeConfig, error) {
			return shardenrollment.ManagedConfig(ctx, repo)
		})
		_, err = server.Auth.CloudEnrollment(startupCtx)
		cancel()
		if err != nil {
			return fmt.Errorf("loading Cloud enrollment: %w", err)
		}
	}

	apiCleanup, err := run.NewAPIServer(server).Run()
	if err != nil {
		return fmt.Errorf("error starting API server: %w", err)
	}

	ctx, stop := context.WithCancel(context.Background())
	var workers sync.WaitGroup
	if server.Auth.CloudEnrollment != nil {
		workers.Go(func() {
			if shardenrollment.Bind(ctx, repo, server.Encryption, server.Logger) {
				dialer.RunEnrolled(ctx, server)
			}
		})
	}

	server.Logger.Debug().Msg("api started successfully")

	<-interruptCh

	server.Logger.Debug().Msg("api is shutting down...")
	stop()
	defer workers.Wait()
	return apiCleanup()
}

// Only a committed binding is permanent. Until then, every replica must notice a
// bind on another replica before accepting another local session.
func managedExchange(load func(context.Context) (*shardenrollment.ExchangeConfig, error)) func(context.Context) (*server.CloudBinding, error) {
	var bound atomic.Pointer[server.CloudBinding]
	return func(ctx context.Context) (*server.CloudBinding, error) {
		if client := bound.Load(); client != nil {
			return client, nil
		}

		cfg, err := load(ctx)
		// A concurrent request may have published a binding while this
		// query was still returning its earlier standalone snapshot.
		if client := bound.Load(); client != nil {
			return client, nil
		}
		if err != nil || cfg == nil {
			return nil, err
		}

		client, err := cfg.Verifier()
		if err != nil {
			return nil, err
		}
		bound.CompareAndSwap(nil, &server.CloudBinding{ExchangeTokenClient: client, FrontendURL: cfg.FrontendURL})
		return bound.Load(), nil
	}
}
