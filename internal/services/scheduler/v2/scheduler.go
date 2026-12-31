// Package v2 wraps pkg/scheduling/v2 as an engine service.
package v2

import (
	"context"
	"fmt"

	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/pkg/logger"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	schedulingv2 "github.com/hatchet-dev/hatchet/pkg/scheduling/v2"
)

type SchedulerOpt func(*SchedulerOpts)

type SchedulerOpts struct {
	repo   repov2.Repository
	pubsub msgqueue.PubSub
	l      *zerolog.Logger
	pool   schedulingv2.PoolOpts
}

func defaultSchedulerOpts() *SchedulerOpts {
	l := logger.NewDefaultLogger("scheduler-v2")

	return &SchedulerOpts{
		l:    &l,
		pool: schedulingv2.DefaultPoolOpts(),
	}
}

func WithRepository(r repov2.Repository) SchedulerOpt {
	return func(opts *SchedulerOpts) {
		opts.repo = r
	}
}

func WithPubSub(ps msgqueue.PubSub) SchedulerOpt {
	return func(opts *SchedulerOpts) {
		opts.pubsub = ps
	}
}

func WithLogger(l *zerolog.Logger) SchedulerOpt {
	return func(opts *SchedulerOpts) {
		opts.l = l
	}
}

func WithPoolOpts(pool schedulingv2.PoolOpts) SchedulerOpt {
	return func(opts *SchedulerOpts) {
		opts.pool = pool
	}
}

type Scheduler struct {
	pool *schedulingv2.SchedulingPool
	l    *zerolog.Logger
}

func New(fs ...SchedulerOpt) (*Scheduler, error) {
	opts := defaultSchedulerOpts()

	for _, f := range fs {
		f(opts)
	}

	if opts.repo == nil {
		return nil, fmt.Errorf("repository is required. use WithRepository")
	}

	if opts.pubsub == nil {
		return nil, fmt.Errorf("pub/sub is required. use WithPubSub")
	}

	if opts.pool.OwnershipInterval <= 0 || opts.pool.ChunkCheckInterval <= 0 {
		return nil, fmt.Errorf("v2 ownership and chunk check intervals must be positive")
	}

	return &Scheduler{
		pool: schedulingv2.NewSchedulingPool(opts.repo, opts.pubsub, opts.l, opts.pool),
		l:    opts.l,
	}, nil
}

// Start starts the scheduling pool. The returned cleanup function stops its loops, releases its
// partitions, and deletes its process row.
func (s *Scheduler) Start() (func() error, error) {
	ctx, cancel := context.WithCancel(context.Background())

	cleanupPool, err := s.pool.Start(ctx)

	if err != nil {
		cancel()
		return nil, fmt.Errorf("could not start v2 scheduling pool: %w", err)
	}

	s.l.Info().Str("process_id", s.pool.ProcessID().String()).Msg("v2 scheduler started")

	return func() error {
		defer cancel()

		// not returned, as an error stops the rest of the engine's shutdown; the lease expires on its own
		if err := cleanupPool(); err != nil {
			s.l.Warn().Err(err).Msg("v2 scheduler: could not release partitions on shutdown")
		}

		return nil
	}, nil
}
