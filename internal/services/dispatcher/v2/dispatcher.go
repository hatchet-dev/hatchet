package v2

import (
	"context"
	"sync"
	"time"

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
		process: repov2.NewProcessRegistration(repo.Processes(), sqlcv2.V2ProcessKindDISPATCHER),
	}
}

// Start runs the process heartbeat and partition cache refresh until the returned cleanup function is
// called. It uses its own context so callers can keep it running while workers drain on shutdown.
func (d *Dispatcher) Start() (func() error, error) {
	ctx, cancel := context.WithCancel(context.Background())

	var wg sync.WaitGroup

	wg.Go(func() {
		d.repo.Partitions().Run(ctx, partitionRefreshInterval)
	})

	wg.Go(func() {
		repov2.Tick(ctx, processHeartbeatInterval, d.heartbeat)
	})

	return func() error {
		cancel()
		wg.Wait()

		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()

		// not returned, as an error stops the rest of the engine's shutdown; the lease expires on its own
		if err := d.process.Delete(cleanupCtx); err != nil {
			d.l.Warn().Err(err).Msg("v2 dispatcher: could not delete the process row on shutdown")
		}

		return nil
	}, nil
}

func (d *Dispatcher) heartbeat(ctx context.Context) {
	if err := d.process.Heartbeat(ctx, processTTL); err != nil && ctx.Err() == nil {
		d.l.Error().Err(err).Msg("v2 dispatcher: heartbeat failed")
	}
}
