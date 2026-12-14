// Package v2 is the OLAP writer of the v2 engine (docs/plans/v2-phase1/05b-olap-core.md). It is the
// v2 counterpart of internal/services/controllers/olap: where v1's controller consumes the OLAP
// message queue, this one follows every v2 namespace's event log (pkg/scheduling/v2.Follower, the
// scheduler's reader with decide off) and projects each batch into v2_olap_run through the v2 OLAP
// repository, which the API's run LIST endpoints read for v2 tenants (user events are read from the
// log itself).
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

type OLAPControllerOpt func(*OLAPControllerOpts)

type OLAPControllerOpts struct {
	v2     repov2.Repository
	pubsub msgqueue.PubSub
	l      *zerolog.Logger
	opts   schedulingv2.FollowerOpts
}

func defaultOLAPControllerOpts() *OLAPControllerOpts {
	l := logger.NewDefaultLogger("olap-controller-v2")

	return &OLAPControllerOpts{l: &l}
}

func WithRepositoryV2(r repov2.Repository) OLAPControllerOpt {
	return func(opts *OLAPControllerOpts) {
		opts.v2 = r
	}
}

// WithPubSub sets the pub/sub the partitions' wake-ups arrive on.
func WithPubSub(ps msgqueue.PubSub) OLAPControllerOpt {
	return func(opts *OLAPControllerOpts) {
		opts.pubsub = ps
	}
}

func WithLogger(l *zerolog.Logger) OLAPControllerOpt {
	return func(opts *OLAPControllerOpts) {
		opts.l = l
	}
}

// WithFollowerOpts sets the follower's intervals and page; Apply and Hold are the repository's.
func WithFollowerOpts(fo schedulingv2.FollowerOpts) OLAPControllerOpt {
	return func(opts *OLAPControllerOpts) {
		opts.opts = fo
	}
}

type OLAPController struct {
	follower *schedulingv2.Follower
	repo     repov2.Repository
	l        *zerolog.Logger
}

func New(fs ...OLAPControllerOpt) (*OLAPController, error) {
	opts := defaultOLAPControllerOpts()

	for _, f := range fs {
		f(opts)
	}

	if opts.v2 == nil {
		return nil, fmt.Errorf("v2 repository is required. use WithRepositoryV2")
	}

	if opts.pubsub == nil {
		return nil, fmt.Errorf("pub/sub is required. use WithPubSub")
	}

	if opts.opts.Interval <= 0 || opts.opts.TailInterval <= 0 || opts.opts.TailPage <= 0 {
		return nil, fmt.Errorf("the v2 OLAP interval, tail interval and tail page must be positive")
	}

	newLogger := opts.l.With().Str("service", "olap-controller-v2").Logger()
	opts.l = &newLogger

	fo := opts.opts
	fo.Apply, fo.Hold = opts.v2.OLAP().Apply, opts.v2.OLAP().Hold

	return &OLAPController{
		follower: schedulingv2.NewFollower(opts.v2, opts.pubsub, opts.l, fo),
		repo:     opts.v2,
		l:        opts.l,
	}, nil
}

// Start runs the follower; the returned function stops it and deletes its process row.
func (c *OLAPController) Start() (func() error, error) {
	ctx, cancel := context.WithCancel(context.Background())

	// the day partitions, in case this process runs ahead of the scheduler pool's tick
	if c.repo.Tenants().Any(ctx) {
		if err := c.repo.OLAP().EnsurePartitions(ctx); err != nil {
			c.l.Warn().Err(err).Msg("v2 olap: could not create the OLAP partitions (the scheduler pool's tick will)")
		}
	}

	cleanup, err := c.follower.Start(ctx)

	if err != nil {
		cancel()
		return nil, fmt.Errorf("could not start v2 OLAP follower: %w", err)
	}

	c.l.Info().Str("process_id", c.follower.ProcessID().String()).Msg("v2 olap controller started")

	return func() error {
		defer cancel()
		return cleanup()
	}, nil
}
