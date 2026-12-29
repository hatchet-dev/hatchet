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
	repo    repov2.Repository
	l       *zerolog.Logger
	process *repov2.ProcessRegistration
}

func New(repo repov2.Repository, l *zerolog.Logger) *Dispatcher {
	return &Dispatcher{
		repo:    repo,
		l:       l,
		process: repov2.NewProcessRegistration(repo.Processes(), uuid.New(), sqlcv2.V2ProcessKindDISPATCHER),
	}
}

// Start heartbeats the process row and follows partition placement until the returned function is
// called, not until the engine is interrupted: the process still serves its workers while it shuts
// down. While no tenant is on v2 the loops do nothing: a v1-only deployment writes no v2 row.
func (d *Dispatcher) Start() (func() error, error) {
	ctx, cancel := context.WithCancel(context.Background())

	var wg sync.WaitGroup

	wg.Go(func() {
		d.repo.Partitions().Run(ctx, partitionRefreshInterval)
	})

	wg.Go(func() {
		repov2.TickIfAnyTenant(ctx, d.repo.Tenants(), processHeartbeatInterval, d.heartbeat)
	})

	return func() error {
		cancel()
		wg.Wait()

		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()

		return d.process.Delete(cleanupCtx)
	}, nil
}

func (d *Dispatcher) heartbeat(ctx context.Context) {
	if err := d.process.Heartbeat(ctx, processTTL); err != nil && ctx.Err() == nil {
		d.l.Error().Err(err).Msg("v2 dispatcher: heartbeat failed")
	}
}
