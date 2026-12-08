// Package v2 is the dispatcher of the v2 engine, which serves the workers of tenants with a
// v2_tenant row. In this branch every handler is a stub that returns Unimplemented; the process
// itself takes part in v2 ownership (its heartbeat and its copy of placement).
package v2

import (
	"context"
	"sync"
	"sync/atomic"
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

	// registered is set once the process row exists; only then is there anything to clean up
	registered atomic.Bool
}

func New(repo repov2.Repository, l *zerolog.Logger) *Dispatcher {
	return &Dispatcher{repo: repo, l: l, processID: uuid.New()}
}

// IsV2 reports whether the tenant's calls are served by the v2 engine.
func (d *Dispatcher) IsV2(ctx context.Context, tenantID uuid.UUID) bool {
	return d.repo.Tenants().IsV2(ctx, tenantID)
}

// Start heartbeats the process row and follows partition placement until ctx ends. While no
// tenant is on v2 the ticks do nothing: a v1-only deployment writes no v2 row.
func (d *Dispatcher) Start(ctx context.Context) (func() error, error) {
	ctx, cancel := context.WithCancel(ctx)

	var wg sync.WaitGroup

	wg.Add(2)

	go func() {
		defer wg.Done()
		d.repo.Partitions().Run(ctx, partitionRefreshInterval)
	}()

	go func() {
		defer wg.Done()

		ticker := time.NewTicker(processHeartbeatInterval)
		defer ticker.Stop()

		for {
			if d.repo.Tenants().Any(ctx) {
				d.heartbeat(ctx)
			}

			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	return func() error {
		cancel()
		wg.Wait()

		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()

		// a process that never registered (no v2 tenant) has no row to delete
		if !d.registered.Load() {
			return nil
		}

		return d.repo.Scheduler().DeleteProcess(cleanupCtx, d.processID)
	}, nil
}

func (d *Dispatcher) heartbeat(ctx context.Context) {
	if err := d.repo.Scheduler().HeartbeatProcess(ctx, d.processID, sqlcv2.V2ProcessKindDISPATCHER, processTTL); err != nil {
		if ctx.Err() == nil {
			d.l.Error().Err(err).Msg("v2 dispatcher: heartbeat failed")
		}

		return
	}

	d.registered.Store(true)
}
