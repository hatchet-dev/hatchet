// Package v2 is the scheduling layer of the v2 engine. The event log in Postgres is the truth; each
// owned partition reads its namespaces' logs into one in-memory scheduler per namespace
// (scheduler.go), which decides, writes its decisions as fenced events and pushes assignments to
// the gRPC processes.
//
// The layers, outermost first:
//   - SchedulingPool (pool.go): claims partitions, closes and seals their chunks.
//   - partitionManager (partition_manager.go): snapshot, reader and wake-ups of one partition.
//   - namespaceManager (namespace_manager.go): the loop of one namespace.
//   - scheduler (scheduler.go): the state and its decisions.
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

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/pkg/integrations/metrics/prometheus"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

type PoolOpts struct {
	// OwnershipInterval is how often the process claims partitions, which also renews its lease,
	// and how often it checkpoints and reconciles its namespace loops. The lease is three
	// intervals.
	OwnershipInterval time.Duration
	// ChunkCheckInterval is how often the process checks the chunks of the partitions it owns.
	ChunkCheckInterval time.Duration
	Chunks             repov2.ChunkPolicy
	// AckTimeout is how long an assignment may go without any report from its worker before the
	// scheduler doubts its delivery, and again before it requeues the task.
	AckTimeout time.Duration
	// HeartbeatTimeout is how long an UP worker may go without a heartbeat before the scheduler
	// downs it.
	HeartbeatTimeout time.Duration
	// WaitHorizon is how far ahead the scheduler holds durable waits on sleeps alone in memory; a
	// later one stays in the database until the horizon reaches it. Zero holds every wait.
	WaitHorizon time.Duration
	// MaxReassignments is how many times a task may be given up on short of a retry (an
	// unacknowledged assignment, a dead worker) before it is failed; a task may set a lower limit.
	MaxReassignments int32
	// TailInterval is how often the tail of a live partition runs as the backstop of the wake-ups.
	TailInterval time.Duration
	// TailPage is how many rows one tail read returns at most.
	TailPage int32
}

func DefaultPoolOpts() PoolOpts {
	return PoolOpts{
		OwnershipInterval:  2 * time.Second,
		ChunkCheckInterval: 5 * time.Second,
		Chunks: repov2.ChunkPolicy{
			MaxRows:   1 << 22,
			SealGrace: 30 * time.Second,
		},
		AckTimeout:       5 * time.Second,
		HeartbeatTimeout: 15 * time.Second,
		WaitHorizon:      time.Hour,
		MaxReassignments: 10,
		TailInterval:     250 * time.Millisecond,
		TailPage:         1000,
	}
}

// finalizedRunPartitionsInterval is how often a scheduler makes sure the day partitions of
// v2_finalized_runs exist, the same interval v1 creates its day partitions on. They are created two
// days ahead, and a deployment whose partitions have gone stale gets today's as soon as its first
// tenant opts in to v2, when the loop starts.
const finalizedRunPartitionsInterval = 15 * time.Minute

// SchedulingPool is one scheduler process's membership in the group of schedulers that share the
// v2 partitions. It runs the process's loops: claim and renew a fair share of the partitions, run
// one partitionManager per partition it owns, close and seal the event-log chunks of those
// partitions, keep the day partitions of the finalized runs and the event list created, and
// refresh the partition cache. Owned reports the partitions it holds. It has the role and the name
// of v1's SchedulingPool, whose tenantManagers are the partitionManagers here.
type SchedulingPool struct {
	repo      repov2.Repository
	pubsub    msgqueue.PubSub
	l         *zerolog.Logger
	opts      PoolOpts
	processID uuid.UUID

	mu         sync.Mutex
	owned      []repov2.Grant
	onChange   func(owned []repov2.Grant)
	partitions map[int16]*partitionManager

	// registered is set once the process row exists; only then is there anything to clean up
	registered atomic.Bool
}

// NewSchedulingPool builds the pool. pubsub carries the partitions' wake-ups to it and its pushes
// to the dispatchers.
func NewSchedulingPool(repo repov2.Repository, pubsub msgqueue.PubSub, l *zerolog.Logger, opts PoolOpts) *SchedulingPool {
	p := &SchedulingPool{
		repo:       repo,
		pubsub:     pubsub,
		l:          l,
		opts:       opts,
		processID:  uuid.New(),
		partitions: make(map[int16]*partitionManager),
	}

	// a partition this process gives up is reported before it changes hands: its loops stop first
	p.OnOwnershipChange(p.stopPartitionsOff)

	return p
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

// Start runs the pool until ctx ends. The returned function stops the partition managers and hands
// the partitions back so another scheduler can take them without waiting out the heartbeat.
func (p *SchedulingPool) Start(ctx context.Context) (func() error, error) {
	ctx, cancel := context.WithCancel(ctx)

	var wg sync.WaitGroup

	wg.Go(func() {
		p.repo.Partitions().Run(ctx, time.Second)
	})

	wg.Go(func() {
		repov2.TickIfAnyTenant(ctx, p.repo.Tenants(), p.opts.OwnershipInterval, p.reconcile)
	})

	// the partitions' upkeep grows with their namespaces, so it must not hold up the lease
	wg.Go(func() {
		repov2.TickIfAnyTenant(ctx, p.repo.Tenants(), p.opts.OwnershipInterval, p.tend)
	})

	wg.Go(func() {
		repov2.TickIfAnyTenant(ctx, p.repo.Tenants(), p.opts.ChunkCheckInterval, p.maintainChunks)
	})

	// the day partitions have a loop of their own: a seal that waits on locks must not delay them
	wg.Go(func() {
		repov2.TickIfAnyTenant(ctx, p.repo.Tenants(), finalizedRunPartitionsInterval, p.ensureFinalizedRunPartitions)
	})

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

		return p.repo.Processes().Delete(releaseCtx, p.processID)
	}, nil
}

func (p *SchedulingPool) ttl() time.Duration {
	return 3 * p.opts.OwnershipInterval
}

// reconcile is the ownership tick: renew the lease and claim a fair share of partitions in one
// statement, record what this process owns and run a manager for every held grant. Nothing in it
// grows with the namespaces: tend does that work.
func (p *SchedulingPool) reconcile(poolCtx context.Context) {
	ctx, span := telemetry.NewSpan(poolCtx, "v2-scheduler-reconcile-ownership")
	defer span.End()

	// the claim is this process's lease renewal, so no step of a tick may delay the next one: what has
	// not answered within an interval is given up on and tried again
	ctx, cancel := context.WithTimeout(ctx, p.opts.OwnershipInterval)
	defer cancel()

	owned, err := p.repo.Scheduler().ClaimPartitions(ctx, p.processID, p.ttl())

	if err != nil {
		p.l.Error().Err(err).Msg("v2 scheduler: could not claim partitions")
		return
	}

	p.registered.Store(true)

	owned = p.releaseExcess(ctx, owned)
	p.setOwned(owned)
	// the managers outlive the tick and its timeout
	p.startManagers(poolCtx, owned)

	p.deleteExpiredProcesses(ctx)
}

// deleteExpiredProcesses deletes the process rows crashed processes left behind (a graceful stop deletes its
// own row, and a claim already treats an expired owner as claimable, so this is garbage collection).
// The cutoff is three leases behind the database's now, the clock the leases are written with: a
// process that is merely paused renews within one lease, and a deleted process that still runs would
// register again and race a claim on its previous partitions.
// Every scheduler runs it on its ownership tick, and it must not delay the next tick's claim, which
// is this process's lease renewal: the statement never waits for a row lock (a held partition is
// ErrPartitionLocked, tried again next tick) and the call shares the tick's timeout.
func (p *SchedulingPool) deleteExpiredProcesses(ctx context.Context) {
	deleted, err := p.repo.Processes().DeleteExpired(ctx, 3*p.ttl())

	if errors.Is(err, repov2.ErrPartitionLocked) {
		p.l.Debug().Msg("v2 scheduler: skipped deleting expired processes, a partition is locked")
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

// tend is the partitions' upkeep tick: a loop for every namespace placed on a held partition,
// checkpoints, and the rows of dead consumers.
func (p *SchedulingPool) tend(ctx context.Context) {
	ctx, span := telemetry.NewSpan(ctx, "v2-scheduler-tend-partitions")
	defer span.End()

	// the rows of dead consumers go once the managers have read their predecessors' positions
	if ready := p.tendPartitions(ctx); len(ready) > 0 {
		if err := p.repo.Scheduler().DeleteDeadConsumers(ctx, ready); err != nil {
			p.l.Error().Err(err).Msg("v2 scheduler: could not delete dead consumer rows")
		}
	}
}

// partitionIDs lists the partitions of the grants.
func partitionIDs(grants []repov2.Grant) []int16 {
	ids := make([]int16, len(grants))

	for i, grant := range grants {
		ids[i] = grant.PartitionID
	}

	return ids
}

// startManagers makes the set of running partition managers match the held grants: the ones this
// process no longer holds were stopped by the ownership callback.
func (p *SchedulingPool) startManagers(ctx context.Context, owned []repov2.Grant) {
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, grant := range owned {
		if _, ok := p.partitions[grant.PartitionID]; !ok {
			pm := newPartitionManager(grant, p.processID, p.repo, p.pubsub, p.l, p.opts)
			p.partitions[grant.PartitionID] = pm
			pm.start(ctx)
		}
	}
}

// tendPartitions gives each running manager the namespaces placed on its partition since it was
// claimed, and checkpoints its position. It returns the partitions whose manager has taken its
// snapshot.
func (p *SchedulingPool) tendPartitions(ctx context.Context) []int16 {
	managers := valuesOf(&p.mu, p.partitions)

	if len(managers) == 0 {
		return nil
	}

	ids := make([]int16, len(managers))

	for i, pm := range managers {
		ids[i] = pm.id
	}

	namespaces, err := p.repo.Scheduler().ListNamespaces(ctx, ids)

	if err != nil {
		p.l.Error().Err(err).Msg("v2 scheduler: could not list namespaces")
		return nil
	}

	byPartition := make(map[int16][]repov2.Namespace)

	for _, ns := range namespaces {
		byPartition[ns.PartitionID] = append(byPartition[ns.PartitionID], ns)
	}

	var ready []int16

	for _, pm := range managers {
		ok, err := pm.tend(ctx, byPartition[pm.id])

		if ok {
			ready = append(ready, pm.id)
		}

		if err != nil {
			if errors.Is(err, repov2.ErrNotOwner) {
				// the next claim lists what this process still owns
				p.l.Warn().Int16("partition_id", pm.id).Msg("v2 scheduler: checkpoint refused, the partition is no longer this process's")
			} else {
				p.l.Error().Err(err).Int16("partition_id", pm.id).Msg("v2 scheduler: could not checkpoint")
			}
		}
	}

	return ready
}

// stopPartitionsOff stops, and waits for, the managers whose grant is not among the held ones: a
// partition this process gave up, and one that changed hands and came back under a new generation
// (its next manager starts over from the checkpoints). It is the ownership callback, so it runs
// before a partition is released and when the pool shuts down.
func (p *SchedulingPool) stopPartitionsOff(owned []repov2.Grant) {
	var stopped []*partitionManager

	p.mu.Lock()
	for id, pm := range p.partitions {
		if !slices.Contains(owned, pm.grant) {
			stopped = append(stopped, pm)
			delete(p.partitions, id)
		}
	}
	p.mu.Unlock()

	for _, pm := range stopped {
		pm.stop()
		p.l.Info().Int16("partition_id", pm.id).Msg("v2 scheduler: released partition")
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
// first, or a peer just joined) stops the loops on the excess and hands those partitions back for
// the peer to claim. Returns what this process still owns.
func (p *SchedulingPool) releaseExcess(ctx context.Context, owned []repov2.Grant) []repov2.Grant {
	fair, err := p.repo.Scheduler().FairShare(ctx, partitionCount)

	if err != nil || len(owned) <= fair {
		return owned
	}

	keep, release := owned[:fair], owned[fair:]

	// the loops on the excess are fully stopped before it changes hands
	p.setOwned(keep)

	// on a failed release the database decides: the next tick lists what this process still owns,
	// and until then it acts only for the partitions it meant to keep
	if err := p.repo.Scheduler().ReleaseSomePartitions(ctx, p.processID, partitionIDs(release)); err != nil {
		p.l.Error().Err(err).Msg("v2 scheduler: could not release excess partitions")
		return keep
	}

	p.l.Info().Int("released", len(release)).Int("kept", len(keep)).Msg("v2 scheduler: released partitions above fair share")

	return keep
}

// maintainChunks advances chunk states OPEN --> CLOSING --> SEALED.
//
// Scheduler runs it on a tick every ChunkCheckInterval. The state is advanced for the chunks of the
// partitions it owns. Additionally, this reports the age of the oldest chunk still waiting for its
// seal, across all partitions, to allow for monitoring for orphaned chunks.
func (p *SchedulingPool) maintainChunks(ctx context.Context) {
	p.reportOldestClosingChunk(ctx)
	p.closeAndSealChunks(ctx)
}

// reportOldestClosingChunk sets the hatchet_v2_oldest_closing_chunk_age_seconds gauge: how long the
// oldest closed chunk has waited for its seal, or zero when no chunk is waiting. A value that keeps
// growing means a seal is stuck.
//
// It looks at every partition, not only the ones this scheduler owns, so a chunk whose owner is
// not sealing it still shows up.
func (p *SchedulingPool) reportOldestClosingChunk(ctx context.Context) {
	age, err := p.repo.Scheduler().OldestClosingChunkAge(ctx)

	if err != nil {
		p.l.Error().Err(err).Msg("v2 scheduler: could not read oldest closing chunk")
		return
	}

	prometheus.V2OldestClosingChunkAge.Set(age.Seconds())
}

// ensureFinalizedRunPartitions makes sure the day partitions of the v2_finalized_runs table exist,
// from yesterday to the day after tomorrow. The table is shared by the whole database, so every
// scheduler does this, whichever scheduler partitions it owns. Creating a partition that exists
// does nothing.
func (p *SchedulingPool) ensureFinalizedRunPartitions(ctx context.Context) {
	if err := p.repo.Scheduler().EnsureFinalizedRunPartitions(ctx); err != nil {
		p.l.Error().Err(err).Msg("v2 scheduler: could not create v2_finalized_runs partitions")
	}
}

// closeAndSealChunks works on the event-log chunks of the partitions this process owns: it closes
// an open chunk that is past the policy, which opens the next one, and seals closing chunks past
// their grace.
func (p *SchedulingPool) closeAndSealChunks(ctx context.Context) {
	owned := p.Owned()

	if len(owned) == 0 {
		return
	}

	ctx, span := telemetry.NewSpan(ctx, "v2-scheduler-close-chunks")
	defer span.End()

	// what could not be closed or sealed is reported and tried again next tick; the rest went ahead
	closed, err := p.repo.Scheduler().CloseAndSealChunks(ctx, p.processID, owned, p.opts.Chunks)

	if err != nil {
		p.l.Error().Err(err).Msg("v2 scheduler: could not close or seal chunks")
	}

	if closed > 0 {
		p.l.Info().Int("chunks", closed).Msg("v2 scheduler: closed chunks")
	}
}
