// Package v2 is the scheduler service of the v2 engine. It is a thin service wrapper, as
// internal/services/scheduler/v1 is for v1: the scheduling itself (partition ownership, chunk
// upkeep, the per-namespace reads of the event log and the in-memory loops) lives in
// pkg/scheduling/v2.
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

// WithPubSub sets the pub/sub the partitions' wake-ups arrive on and the dispatchers are pushed to.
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

	if opts.pool.OwnershipInterval <= 0 || opts.pool.ChunkCheckInterval <= 0 || opts.pool.AckTimeout <= 0 || opts.pool.HeartbeatTimeout <= 0 || opts.pool.TailInterval <= 0 || opts.pool.TailPage <= 0 {
		return nil, fmt.Errorf("v2 ownership, chunk check and tail intervals, the ack and heartbeat timeouts and the tail page must be positive")
	}

	return &Scheduler{
		pool: schedulingv2.NewSchedulingPool(opts.repo, opts.pubsub, opts.l, opts.pool),
		l:    opts.l,
	}, nil
}

// Start claims partitions and runs their readers and namespace loops; the returned function releases them.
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
		return cleanupPool()
	}, nil
}
