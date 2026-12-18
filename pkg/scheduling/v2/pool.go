// Package v2 is the scheduling layer of the v2 engine. In this branch it is the ownership side
// only: which partitions this process owns and which chunk of each is open.
package v2

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/pkg/integrations/metrics/prometheus"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

type PoolOpts struct {
	// OwnershipInterval is how often the process claims partitions, which also renews its lease,
	// and how often it places new tenants. The lease is three intervals.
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

// SchedulingPool is one scheduler process's membership in the group of schedulers that share the
// v2 partitions. It runs the process's loops: claim and renew a fair share of the partitions, place
// new tenants, roll and seal the event-log chunks of the partitions it owns, and refresh the
// partition cache. Owned reports the partitions it holds, and OnOwnershipChange tells the caller
// when that set changes. It has the role and the name of v1's SchedulingPool.
type SchedulingPool struct {
	repo      repov2.Repository
	l         *zerolog.Logger
	opts      PoolOpts
	processID uuid.UUID

	mu       sync.Mutex
	owned    []repov2.Grant
	onChange func(owned []repov2.Grant)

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

// Owned returns the grants this process held as of its last ownership tick, ordered by partition.
// The list can be out of date: the partition rows decide, and the fence refuses every write under a
// grant this process no longer holds.
func (p *SchedulingPool) Owned() []repov2.Grant {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.owned
}

// OnOwnershipChange registers f, called with the grants this process holds whenever they change. A
// partition this process gives up is reported gone before it changes hands, so a namespace loop on
// it can be stopped first. A partition that changed hands and came back between two ticks is
// reported under its new generation: what ran for it under the old grant must start over. Set
// before Start.
func (p *SchedulingPool) OnOwnershipChange(f func(owned []repov2.Grant)) {
	p.onChange = f
}

// Start runs the pool until ctx ends. The returned function hands the partitions back so another
// scheduler can take them without waiting out the heartbeat.
func (p *SchedulingPool) Start(ctx context.Context) (func() error, error) {
	ctx, cancel := context.WithCancel(ctx)

	var wg sync.WaitGroup

	wg.Add(4)

	go func() {
		defer wg.Done()
		p.repo.Partitions().Run(ctx, time.Second)
	}()

	go func() {
		defer wg.Done()
		p.loop(ctx, p.opts.OwnershipInterval, p.reconcile)
	}()

	// placement has a loop of its own: a tenant whose placement is slow must not hold up the lease
	go func() {
		defer wg.Done()
		p.loop(ctx, p.opts.OwnershipInterval, p.place)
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

func (p *SchedulingPool) ttl() time.Duration {
	return 3 * p.opts.OwnershipInterval
}

// reconcile is the ownership tick: renew the lease and claim a fair share of partitions in one
// statement, and record what this process owns.
func (p *SchedulingPool) reconcile(ctx context.Context) {
	ctx, span := telemetry.NewSpan(ctx, "v2-scheduler-reconcile-ownership")
	defer span.End()

	sched := p.repo.Scheduler()

	// a claim that has not answered within an interval is given up on, and the next tick tries again
	claimCtx, cancel := context.WithTimeout(ctx, p.opts.OwnershipInterval)
	owned, err := sched.ClaimPartitions(claimCtx, p.processID, p.ttl())
	cancel()

	if err != nil {
		p.l.Error().Err(err).Msg("v2 scheduler: could not claim partitions")
		return
	}

	p.registered.Store(true)

	p.setOwned(p.releaseExcess(ctx, owned))

	p.sweepProcesses(ctx)
}

// sweepProcesses deletes the process rows crashed processes left behind (a graceful stop deletes its
// own row, and a claim already treats an expired owner as claimable, so this is garbage collection).
// The cutoff is three leases behind the database's now, the clock the leases are written with: a
// process that is merely paused renews within one lease, and a deleted process that still runs would
// register again and race a claim on its previous partitions.
// Every scheduler runs it on its ownership tick, and it must not delay the next tick's claim, which
// is this process's lease renewal: the statement never waits for a row lock (a held partition is
// ErrSweepContended, tried again next tick) and the call is bounded by one interval.
func (p *SchedulingPool) sweepProcesses(ctx context.Context) {
	sweepCtx, cancel := context.WithTimeout(ctx, p.opts.OwnershipInterval)
	defer cancel()

	deleted, err := p.repo.Scheduler().DeleteExpiredProcesses(sweepCtx, 3*p.ttl())

	if errors.Is(err, repov2.ErrSweepContended) {
		p.l.Debug().Msg("v2 scheduler: expired-process sweep skipped, a partition is locked")
		return
	}

	if err != nil {
		p.l.Error().Err(err).Msg("v2 scheduler: could not delete expired processes")
		return
	}

	if deleted > 0 {
		p.l.Info().Int("deleted", deleted).Msg("v2 scheduler: deleted expired processes")
	}
}

// place is the placement tick: put the tenants no scheduler has placed yet on a partition.
func (p *SchedulingPool) place(ctx context.Context) {
	ctx, span := telemetry.NewSpan(ctx, "v2-scheduler-place-tenants")
	defer span.End()

	if err := p.repo.Scheduler().PlaceTenants(ctx); err != nil {
		p.l.Error().Err(err).Msg("v2 scheduler: could not place tenants")
	}
}

// setOwned records the grants this process holds and reports a change to the ownership callback.
func (p *SchedulingPool) setOwned(owned []repov2.Grant) {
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
func (p *SchedulingPool) releaseExcess(ctx context.Context, owned []repov2.Grant) []repov2.Grant {
	fair, err := p.repo.Scheduler().FairShare(ctx, partitionCount)

	if err != nil || len(owned) <= fair {
		return owned
	}

	keep, release := owned[:fair], owned[fair:]

	// whatever follows ownership lets go of the excess before it changes hands
	p.setOwned(keep)

	ids := make([]int16, len(release))

	for i, grant := range release {
		ids[i] = grant.PartitionID
	}

	// on a failed release the database decides: the next tick lists what this process still owns,
	// and until then it acts only for the partitions it meant to keep
	if err := p.repo.Scheduler().ReleaseSomePartitions(ctx, p.processID, ids); err != nil {
		p.l.Error().Err(err).Msg("v2 scheduler: could not release excess partitions")
		return keep
	}

	p.l.Info().Int("released", len(release)).Int("kept", len(keep)).Msg("v2 scheduler: released partitions above fair share")

	return keep
}

// roll is the roller tick for the partitions this process owns.
func (p *SchedulingPool) roll(ctx context.Context) {
	// every scheduler reports this for all partitions, so a chunk whose owner is not sealing it
	// still shows up
	if age, err := p.repo.Scheduler().OldestClosingChunkAge(ctx); err != nil {
		p.l.Error().Err(err).Msg("v2 scheduler: could not read oldest closing chunk")
	} else {
		prometheus.V2OldestClosingChunkAge.Set(age.Seconds())
	}

	owned := p.Owned()

	if len(owned) == 0 {
		return
	}

	ctx, span := telemetry.NewSpan(ctx, "v2-scheduler-roll-chunks")
	defer span.End()

	// what could not be rolled or sealed is reported and tried again next tick; the rest went ahead
	rolled, err := p.repo.Scheduler().RollChunks(ctx, p.processID, owned, p.opts.Roll)

	if err != nil {
		p.l.Error().Err(err).Msg("v2 scheduler: roller failed")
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
