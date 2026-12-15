package sandboxoperator

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"golang.org/x/sync/errgroup"

	"github.com/hatchet-dev/hatchet/pkg/analytics"
	"github.com/hatchet-dev/hatchet/pkg/auth/token"
	"github.com/hatchet-dev/hatchet/pkg/encryption"
	"github.com/hatchet-dev/hatchet/pkg/operator"
	"github.com/hatchet-dev/hatchet/pkg/operator/safeclient"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/serverlessoperator/lease"
)

const ApiKeyEncryptionDataID = repository.SandboxApiKeyEncryptionDataID

type Config struct {
	OperatorName string
	WorkerName   string
	DefaultSlots int32

	LeaseTTL             time.Duration
	HeartbeatInterval    time.Duration
	RebalanceInterval    time.Duration
	ShedHysteresis       float64
	LeaseMaxClaimPerTick int32
	DrainTimeout         time.Duration

	ProviderRefreshInterval   time.Duration
	MaxFileBytes              int64
	TurnTimeout               time.Duration
	MaxLiveSandboxesPerTenant int64
}

type Deps struct {
	Repo       repository.SandboxRepository
	Tokens     repository.APITokenRepository
	JWTManager token.JWTManager
	Host       operator.Host
	Dialer     safeclient.Dialer
	Encryption encryption.EncryptionService
	Analytics  analytics.Analytics
	Logger     *zerolog.Logger
	Version    string
	Hostname   string
	ProcessId  uuid.UUID
	Config     Config
}

func (d Deps) validate() error {
	switch {
	case d.Repo == nil:
		return errors.New("sandbox operator: repository is required")
	case d.Host == nil:
		return errors.New("sandbox operator: operator host is required")
	case d.Dialer == nil:
		return errors.New("sandbox operator: outbound dialer is required")
	case d.Encryption == nil:
		return errors.New("sandbox operator: encryption service is required")
	case d.Logger == nil:
		return errors.New("sandbox operator: logger is required")
	case d.ProcessId == uuid.Nil:
		return errors.New("sandbox operator: process id is required")
	}
	return nil
}

func (c Config) withDefaults() Config {
	if c.OperatorName == "" {
		c.OperatorName = "sandbox"
	}
	if c.DefaultSlots <= 0 {
		c.DefaultSlots = 1000
	}
	if c.DrainTimeout <= 0 {
		c.DrainTimeout = time.Minute
	}
	if c.ProviderRefreshInterval <= 0 {
		c.ProviderRefreshInterval = 30 * time.Second
	}
	if c.MaxFileBytes <= 0 {
		c.MaxFileBytes = 2 << 20
	}
	if c.TurnTimeout <= 0 {
		c.TurnTimeout = 24 * time.Hour
	}
	if c.MaxLiveSandboxesPerTenant <= 0 {
		c.MaxLiveSandboxesPerTenant = 1000
	}
	return c
}

const (
	turnRetention = 24 * time.Hour
	pruneInterval = 10 * time.Minute
)

func Run(ctx context.Context, deps Deps) error {
	if err := deps.validate(); err != nil {
		return err
	}
	deps.Config = deps.Config.withDefaults()
	if deps.Analytics == nil {
		deps.Analytics = analytics.NoOpAnalytics{}
	}
	l := deps.Logger.With().Str("process_id", deps.ProcessId.String()).Logger()
	deps.Logger = &l

	r := newRunner(deps)
	leaser := lease.New(deps.Repo.LeaseRepo(), r, lease.Config{
		ProcessId:         deps.ProcessId,
		Hostname:          deps.Hostname,
		Version:           deps.Version,
		TTL:               deps.Config.LeaseTTL,
		HeartbeatInterval: deps.Config.HeartbeatInterval,
		RebalanceInterval: deps.Config.RebalanceInterval,
		ShedHysteresis:    deps.Config.ShedHysteresis,
		MaxClaimPerTick:   deps.Config.LeaseMaxClaimPerTick,
	}, &l, lease.Hooks{})

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return leaser.Run(gctx) })
	g.Go(func() error {
		ticker := time.NewTicker(pruneInterval)
		defer ticker.Stop()
		for {
			select {
			case <-gctx.Done():
				return nil
			case <-ticker.C:
				if _, err := deps.Repo.PruneTurns(gctx, time.Now().Add(-turnRetention)); err != nil && gctx.Err() == nil {
					l.Warn().Err(err).Msg("could not prune sandbox turns")
				}
				if deps.Tokens != nil {
					if _, err := deps.Tokens.PruneRunTokens(gctx, time.Now().Add(-turnRetention)); err != nil && gctx.Err() == nil {
						l.Warn().Err(err).Msg("could not prune run tokens")
					}
				}
			}
		}
	})

	l.Info().Str("version", deps.Version).Msg("sandbox operator started")
	<-gctx.Done()
	runErr := context.Cause(gctx)
	if errors.Is(runErr, context.Canceled) {
		runErr = nil
	}
	l.Info().Msg("sandbox operator shutting down")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), deps.Config.DrainTimeout+15*time.Second)
	defer cancel()
	_ = g.Wait()
	if _, err := leaser.Release(shutdownCtx); err != nil {
		l.Error().Err(err).Msg("could not release sandbox leases")
	}
	r.Shutdown()
	if err := leaser.DeleteProcess(shutdownCtx); err != nil {
		l.Error().Err(err).Msg("could not delete sandbox process row")
	}
	l.Info().Msg("sandbox operator stopped")
	if runErr != nil {
		return fmt.Errorf("sandbox operator: %w", runErr)
	}
	return nil
}
