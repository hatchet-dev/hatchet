// Package v2 is the scheduling layer of the v2 engine. In this branch it is the ownership side
// only: which partitions this process owns and which chunk of each is open.
package v2

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

type PoolOpts struct {
	// OwnershipInterval is how often the process heartbeats and claims partitions. The process
	// TTL is three intervals.
	OwnershipInterval time.Duration
	// RollInterval is how often the roller looks at the owned partitions.
	RollInterval time.Duration
	Roll         repov2.RollPolicy
}

func DefaultPoolOpts() PoolOpts {
	return PoolOpts{
		OwnershipInterval: 2 * time.Second,
		RollInterval:      5 * time.Second,
		Roll: repov2.RollPolicy{
			MaxRows:   1 << 22,
			SealGrace: 30 * time.Second,
		},
	}
}

// SchedulingPool owns this process's share of the v2 partitions. It is the v2 counterpart of v1's
// SchedulingPool; the per-namespace scheduling loops that follow ownership are not in this branch.
type SchedulingPool struct {
	repo      repov2.Repository
	l         *zerolog.Logger
	opts      PoolOpts
	processID uuid.UUID

	mu       sync.Mutex
	owned    []int16
	onChange func(owned []int16)

	// registered is set once the process row exists; only then is there anything to clean up
	registered atomic.Bool

	// finalizedDay is the UTC day the finalized view's partitions were last ensured for
	finalizedDay time.Time
}

func NewSchedulingPool(repo repov2.Repository, l *zerolog.Logger, opts PoolOpts) *SchedulingPool {
	return &SchedulingPool{
		repo:      repo,
		l:         l,
		opts:      opts,
		processID: uuid.New(),
	}
}

func (p *SchedulingPool) ProcessID() uuid.UUID {
	return p.processID
}

// Owned returns the partitions this process owns as of its last ownership tick.
func (p *SchedulingPool) Owned() []int16 {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.owned
}

// OnOwnershipChange registers f, called from the ownership tick with the partitions this process
// owns whenever that set changes. A partition this process gives up is reported gone before it
// changes hands, so a namespace loop on it can be stopped first. Set before Start.
func (p *SchedulingPool) OnOwnershipChange(f func(owned []int16)) {
	p.onChange = f
}

// Start runs the pool until ctx ends. The returned function hands the partitions back so another
// scheduler can take them without waiting out the heartbeat.
func (p *SchedulingPool) Start(ctx context.Context) (func() error, error) {
	ctx, cancel := context.WithCancel(ctx)

	var wg sync.WaitGroup

	wg.Add(3)

	go func() {
		defer wg.Done()
		p.repo.Partitions().Run(ctx, time.Second)
	}()

	go func() {
		defer wg.Done()
		p.loop(ctx, p.opts.OwnershipInterval, p.reconcile)
	}()

	go func() {
		defer wg.Done()
		p.loop(ctx, p.opts.RollInterval, p.roll)
	}()

	return func() error {
		cancel()
		wg.Wait()

		releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer releaseCancel()

		// a process that never registered (no v2 tenant) has nothing to release
		if !p.registered.Load() {
			return nil
		}

		p.setOwned(nil)

		if err := p.repo.Scheduler().ReleasePartitions(releaseCtx, p.processID); err != nil {
			return err
		}

		return p.repo.Scheduler().DeleteProcess(releaseCtx, p.processID)
	}, nil
}

// loop runs f now and then every interval until ctx ends. While no tenant is on v2 the ticks do
// nothing: a v1-only deployment, with or without the v2 schema, writes no v2 row.
func (p *SchedulingPool) loop(ctx context.Context, interval time.Duration, f func(context.Context)) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		if p.repo.Tenants().Any(ctx) {
			f(ctx)
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// reconcile is the ownership tick: stay alive, place new tenants, claim a fair share of
// partitions and record what this process owns.
func (p *SchedulingPool) reconcile(ctx context.Context) {
	ctx, span := telemetry.NewSpan(ctx, "v2-scheduler-reconcile-ownership")
	defer span.End()

	sched := p.repo.Scheduler()

	if err := sched.HeartbeatProcess(ctx, p.processID, sqlcv2.V2ProcessKindSCHEDULER, 3*p.opts.OwnershipInterval); err != nil {
		p.l.Error().Err(err).Msg("v2 scheduler: heartbeat failed")
		return
	}

	p.registered.Store(true)

	if err := sched.PlaceTenants(ctx); err != nil {
		p.l.Error().Err(err).Msg("v2 scheduler: could not place tenants")
	}

	owned, err := sched.ClaimPartitions(ctx, p.processID)

	if err != nil {
		p.l.Error().Err(err).Msg("v2 scheduler: could not claim partitions")
		return
	}

	p.setOwned(p.releaseExcess(ctx, owned))
}

// setOwned records the owned partitions and reports a change to the ownership callback.
func (p *SchedulingPool) setOwned(owned []int16) {
	p.mu.Lock()
	changed := !slices.Equal(p.owned, owned)
	p.owned = owned
	p.mu.Unlock()

	if changed && p.onChange != nil {
		p.onChange(owned)
	}
}

// partitionCount is the install-time number of partitions (see v2_partition).
const partitionCount = 64

// releaseExcess is the cooperative half of rebalancing: v2_claim_partitions never takes a
// partition from a live owner, so a scheduler that owns more than its fair share (it started
// first, or a peer just joined) hands the excess back for the peer to claim. Returns what this
// process still owns.
func (p *SchedulingPool) releaseExcess(ctx context.Context, owned []int16) []int16 {
	fair, err := p.repo.Scheduler().FairShare(ctx, partitionCount)

	if err != nil || len(owned) <= fair {
		return owned
	}

	keep, release := owned[:fair], owned[fair:]

	// whatever follows ownership lets go of the excess before it changes hands
	p.setOwned(keep)

	// on a failed release the database decides: the next tick lists what this process still owns,
	// and until then it acts only for the partitions it meant to keep
	if err := p.repo.Scheduler().ReleaseSomePartitions(ctx, p.processID, release); err != nil {
		p.l.Error().Err(err).Msg("v2 scheduler: could not release excess partitions")
		return keep
	}

	p.l.Info().Int("released", len(release)).Int("kept", len(keep)).Msg("v2 scheduler: released partitions above fair share")

	return keep
}

// roll is the roller tick for the partitions this process owns.
func (p *SchedulingPool) roll(ctx context.Context) {
	owned := p.Owned()

	if len(owned) == 0 {
		return
	}

	ctx, span := telemetry.NewSpan(ctx, "v2-scheduler-roll-chunks")
	defer span.End()

	rolled, err := p.repo.Scheduler().RollChunks(ctx, p.processID, owned, p.opts.Roll)

	if err != nil {
		p.l.Error().Err(err).Msg("v2 scheduler: roller failed")
		return
	}

	if rolled > 0 {
		p.l.Info().Int("chunks", rolled).Msg("v2 scheduler: rolled chunks")
	}

	// the finalized view's daily partitions, once a day
	if today := time.Now().UTC().Truncate(24 * time.Hour); !today.Equal(p.finalizedDay) {
		if err := p.repo.Scheduler().EnsureFinalizedPartitions(ctx); err != nil {
			p.l.Error().Err(err).Msg("v2 scheduler: could not create finalized view partitions")
			return
		}

		p.finalizedDay = today
	}
}
