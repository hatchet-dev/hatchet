// Package v2 is the dispatcher of the v2 engine, which serves the workers of tenants with a
// v2_tenant row. In this branch every handler is a stub that returns Unimplemented; the process
// itself takes part in v2 ownership (its heartbeat and its copy of placement).
package v2

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

const (
	processHeartbeatInterval = 2 * time.Second
	processTTL               = 3 * processHeartbeatInterval
	partitionRefreshInterval = time.Second
)

type Dispatcher struct {
	repo      repov2.Repository
	l         *zerolog.Logger
	processID uuid.UUID
}

func New(repo repov2.Repository, l *zerolog.Logger) *Dispatcher {
	return &Dispatcher{repo: repo, l: l, processID: uuid.New()}
}

// IsV2 reports whether the tenant's calls are served by the v2 engine.
func (d *Dispatcher) IsV2(ctx context.Context, tenantID uuid.UUID) bool {
	return d.repo.Tenants().IsV2(ctx, tenantID)
}

// Start heartbeats the process row and follows partition placement until ctx ends.
func (d *Dispatcher) Start(ctx context.Context) (func() error, error) {
	ctx, cancel := context.WithCancel(ctx)

	var wg sync.WaitGroup

	wg.Add(2)

	go func() {
		defer wg.Done()

		d.loop(ctx, partitionRefreshInterval, func(ctx context.Context) {
			if err := d.repo.Partitions().Refresh(ctx); err != nil && ctx.Err() == nil {
				d.l.Error().Err(err).Msg("v2 dispatcher: could not refresh partition cache")
			}
		})
	}()

	go func() {
		defer wg.Done()

		d.loop(ctx, processHeartbeatInterval, func(ctx context.Context) {
			if err := d.repo.Scheduler().HeartbeatProcess(ctx, d.processID, sqlcv2.V2ProcessKindDISPATCHER, processTTL); err != nil && ctx.Err() == nil {
				d.l.Error().Err(err).Msg("v2 dispatcher: heartbeat failed")
			}
		})
	}()

	return func() error {
		cancel()
		wg.Wait()

		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()

		// a process that never took part (no v2 tenant) has no row to delete
		if !d.repo.Tenants().Any(cleanupCtx) {
			return nil
		}

		return d.repo.Scheduler().DeleteProcess(cleanupCtx, d.processID)
	}, nil
}

// loop runs f now and then every interval until ctx ends. While no tenant is on v2 the ticks do
// nothing, so a v1-only deployment, with or without the v2 schema, never touches the v2 tables.
func (d *Dispatcher) loop(ctx context.Context, interval time.Duration, f func(context.Context)) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		if d.repo.Tenants().Any(ctx) {
			f(ctx)
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
