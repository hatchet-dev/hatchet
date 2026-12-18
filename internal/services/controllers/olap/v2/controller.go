// Package v2 is the OLAP writer of the v2 engine (docs/plans/v2-phase1/05b-olap-core.md). It is the
// v2 counterpart of internal/services/controllers/olap: where v1's controller consumes the OLAP
// message queue, this one follows every v2 namespace's event log (pkg/scheduling/v2.Follower, the
// scheduler's reader with decide off) and projects each batch into v2_olap_run and v2_olap_event
// through the v2 OLAP repository, which the API's LIST endpoints read for v2 tenants. It also runs
// the compactor of the OLAP continuous aggregates (section 7 of sql/schema/v2.sql): the writer's statements
// append deltas, the compactor folds them into the minute aggregates. And it maintains the OLAP
// tables' day partitions as v1's controller does (runOLAPTablePartition): a pass at start and
// every maintenanceInterval creates the upcoming days and drops the days older than the retention.
package v2

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"time"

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
	// compactBatch is how many aggregate deltas one fold claims; compactInterval is how long the
	// compactor waits after a fold that found fewer than a batch (under load it folds back to back)
	compactBatch    int
	compactInterval time.Duration
	// retention is how long the OLAP tables keep a day of runs, events and counts; the partition
	// maintenance runs at start and every maintenanceInterval (v1's 15 minutes), from a random
	// phase so the controllers of a deployment do not all run it at once
	retention           time.Duration
	maintenanceInterval time.Duration
}

func defaultOLAPControllerOpts() *OLAPControllerOpts {
	l := logger.NewDefaultLogger("olap-controller-v2")

	return &OLAPControllerOpts{l: &l, compactBatch: 10_000, compactInterval: time.Second, retention: 30 * 24 * time.Hour, maintenanceInterval: 15 * time.Minute}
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

// WithCompactor sets the aggregate compactor's batch size and idle interval.
func WithCompactor(batch int, interval time.Duration) OLAPControllerOpt {
	return func(opts *OLAPControllerOpts) {
		opts.compactBatch, opts.compactInterval = batch, interval
	}
}

// WithRetention sets how long the OLAP tables keep a day (SERVER_V2_OLAP_RETENTION) and how often
// the partition maintenance runs.
func WithRetention(retention, interval time.Duration) OLAPControllerOpt {
	return func(opts *OLAPControllerOpts) {
		opts.retention, opts.maintenanceInterval = retention, interval
	}
}

type OLAPController struct {
	follower *schedulingv2.Follower
	repo     repov2.Repository
	l        *zerolog.Logger

	compactBatch    int
	compactInterval time.Duration

	retention           time.Duration
	maintenanceInterval time.Duration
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

	if opts.compactBatch <= 0 || opts.compactInterval <= 0 {
		return nil, fmt.Errorf("the v2 OLAP compactor's batch and interval must be positive")
	}

	if opts.retention < repov2.MinOLAPRetention || opts.maintenanceInterval <= 0 {
		return nil, fmt.Errorf("the v2 OLAP retention must be at least %s and the maintenance interval positive", repov2.MinOLAPRetention)
	}

	newLogger := opts.l.With().Str("service", "olap-controller-v2").Logger()
	opts.l = &newLogger

	fo := opts.opts
	fo.Apply, fo.Hold = opts.v2.OLAP().Apply, opts.v2.OLAP().Hold

	return &OLAPController{
		follower:            schedulingv2.NewFollower(opts.v2, opts.pubsub, opts.l, fo),
		repo:                opts.v2,
		l:                   opts.l,
		compactBatch:        opts.compactBatch,
		compactInterval:     opts.compactInterval,
		retention:           opts.retention,
		maintenanceInterval: opts.maintenanceInterval,
	}, nil
}

// Start runs the follower; the returned function stops it and deletes its process row.
func (c *OLAPController) Start() (func() error, error) {
	ctx, cancel := context.WithCancel(context.Background())

	// the day partitions, in case this process runs ahead of the scheduler pool's tick; the first
	// retention pass runs in the maintenance goroutine, so that a detach waiting on a lock does not
	// hold the follower's start
	if c.repo.Tenants().Any(ctx) {
		if created, err := c.repo.OLAP().EnsurePartitions(ctx); err != nil {
			c.l.Warn().Err(err).Msg("v2 olap: could not create the OLAP partitions (the scheduler pool's tick will)")
		} else if len(created) > 0 {
			c.l.Info().Strs("partitions", created).Msg("v2 olap: created OLAP partitions")
		}
	}

	cleanup, err := c.follower.Start(ctx)

	if err != nil {
		cancel()
		return nil, fmt.Errorf("could not start v2 OLAP follower: %w", err)
	}

	var wg sync.WaitGroup

	wg.Add(2)

	go func() {
		defer wg.Done()
		c.compact(ctx)
	}()

	go func() {
		defer wg.Done()
		c.maintain(ctx)
	}()

	c.l.Info().Str("process_id", c.follower.ProcessID().String()).Msg("v2 olap controller started")

	return func() error {
		err := cleanup()
		cancel()
		wg.Wait()

		return err
	}, nil
}

// maintain runs the partition maintenance until ctx ends: a pass at start (v1's startup pass), then
// one every maintenanceInterval from a random phase of the interval (v1's jittered job). Every OLAP
// controller runs it, the repository's lock lets one pass run at a time, the others find nothing to
// do. Like the compactor it touches no v2 object until a tenant is on v2.
func (c *OLAPController) maintain(ctx context.Context) {
	if c.repo.Tenants().Any(ctx) {
		c.maintainPartitions(ctx)
	}

	phase := time.Duration(rand.Int63n(int64(c.maintenanceInterval))) // nolint:gosec // a phase, not a secret

	select {
	case <-ctx.Done():
		return
	case <-time.After(phase):
	}

	ticker := time.NewTicker(c.maintenanceInterval)
	defer ticker.Stop()

	for {
		if c.repo.Tenants().Any(ctx) {
			c.maintainPartitions(ctx)
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// maintainPartitions is one pass: the upcoming day partitions created, the days older than the
// retention dropped, both logged. A pass that could not get a lock within the timeout stands as far
// as it got; the next one continues.
func (c *OLAPController) maintainPartitions(ctx context.Context) {
	passCtx, cancel := context.WithTimeout(ctx, c.maintenanceInterval)
	defer cancel()

	created, dropped, err := c.repo.OLAP().MaintainPartitions(passCtx, c.retention)

	if len(created) > 0 {
		c.l.Info().Strs("partitions", created).Msg("v2 olap: created OLAP partitions")
	}

	if len(dropped) > 0 {
		c.l.Warn().Strs("partitions", dropped).Str("retention", c.retention.String()).Msg("v2 olap: dropped OLAP partitions older than the retention")
	}

	if err != nil && ctx.Err() == nil {
		if errors.Is(err, repov2.ErrOLAPPartitionLockConflict) {
			c.l.Warn().Err(err).Msg("v2 olap: partition maintenance gave up on a lock, continuing at the next pass")
			return
		}

		c.l.Error().Err(err).Msg("v2 olap: partition maintenance failed")
	}
}

// compact folds the aggregate deltas until ctx ends: back to back while a fold claims a whole batch,
// else after compactInterval. Every OLAP controller runs one; the repository's advisory lock lets one
// of them fold at a time, the others find nothing to do. Like the follower, it touches no v2 object
// until a tenant is on v2 (a deployment without the v2 schema runs this controller too).
func (c *OLAPController) compact(ctx context.Context) {
	for {
		if c.repo.Tenants().Any(ctx) {
			n, err := c.repo.OLAP().CompactMinuteDeltas(ctx, c.compactBatch)

			if ctx.Err() != nil {
				return
			}

			if err != nil {
				c.l.Error().Err(err).Msg("v2 olap: could not compact the aggregate deltas")
			}

			if err == nil && n >= int64(c.compactBatch) {
				continue
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(c.compactInterval):
		}
	}
}
