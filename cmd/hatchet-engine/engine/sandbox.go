package engine

import (
	"context"
	"fmt"
	"os"

	"github.com/hatchet-dev/hatchet/internal/services/dispatcher"
	"github.com/hatchet-dev/hatchet/pkg/config/server"
	"github.com/hatchet-dev/hatchet/pkg/operator"
	"github.com/hatchet-dev/hatchet/pkg/operator/safeclient"
	"github.com/hatchet-dev/hatchet/pkg/sandboxoperator"

	// each provider package registers itself with the sandbox operator on import
	_ "github.com/hatchet-dev/hatchet/pkg/sandboxoperator/providers/archil"
	_ "github.com/hatchet-dev/hatchet/pkg/sandboxoperator/providers/daytona"
	_ "github.com/hatchet-dev/hatchet/pkg/sandboxoperator/providers/e2b"
	_ "github.com/hatchet-dev/hatchet/pkg/sandboxoperator/providers/freestyle"
	_ "github.com/hatchet-dev/hatchet/pkg/sandboxoperator/providers/modal"
	_ "github.com/hatchet-dev/hatchet/pkg/sandboxoperator/providers/vercel"
)

func startSandboxOperator(sc *server.ServerConfig, d *dispatcher.DispatcherImpl, host operator.Host) (stop func() error, err error) {
	if !sc.Runtime.SandboxOperatorEnabled {
		return func() error { return nil }, nil
	}

	l := sc.Logger.With().Str("service", "sandbox-operator").Logger()
	cf := sc.Runtime.SandboxOperator

	dialer, err := safeclient.New(safeclient.Config{
		InfraBlockedCIDRs:    sc.Runtime.OperatorInfraBlockedCIDRs,
		BlocklistExceptions:  cf.BlocklistExceptions,
		AllowEmptyInfraCIDRs: cf.AllowEmptyInfraCIDRs || cf.InsecureDestinations,
		InsecureDestinations: cf.InsecureDestinations,
	}, &l)

	if err != nil {
		return nil, fmt.Errorf("could not build sandbox operator dialer: %w", err)
	}

	hostname, _ := os.Hostname()

	sup := superviseServerless(context.Background(), &l, func(ctx context.Context) error {
		return sandboxoperator.Run(ctx, sandboxoperator.Deps{
			Repo:       sc.V1.Sandbox(),
			Tokens:     sc.V1.APIToken(),
			JWTManager: sc.Auth.JWTManager,
			Host:       host,
			Dialer:     dialer,
			Encryption: sc.Encryption,
			Analytics:  sc.Analytics,
			Logger:     &l,
			Version:    sc.Version,
			Hostname:   hostname,
			ProcessId:  d.DispatcherId(),
			Config: sandboxoperator.Config{
				OperatorName:              cf.OperatorName,
				WorkerName:                fmt.Sprintf("sandbox-%s", d.DispatcherId()),
				DefaultSlots:              cf.DefaultSlots,
				LeaseTTL:                  cf.LeaseTTL,
				HeartbeatInterval:         cf.HeartbeatInterval,
				RebalanceInterval:         cf.RebalanceInterval,
				ShedHysteresis:            cf.ShedHysteresis,
				LeaseMaxClaimPerTick:      cf.LeaseMaxClaimPerTick,
				DrainTimeout:              cf.DrainTimeout,
				ProviderRefreshInterval:   cf.ProviderRefreshInterval,
				MaxFileBytes:              cf.MaxFileBytes,
				MaxLiveSandboxesPerTenant: cf.MaxLiveSandboxesPerTenant,
			},
		})
	})

	return sup.stop, nil
}
