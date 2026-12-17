// Package v2 is the scheduling layer of the v2 engine.
//
// It follows the pattern of the v1 in-memory concurrency index (pkg/scheduling/v1/concurrency):
// the durable truth is in Postgres, the data structure decisions are made on is in memory, and the
// two are connected by a stream that is replayed into memory by a single consumer. Here the stream
// is the event log itself, read per namespace: the owner of a partition reads the logs of the
// namespaces placed on it, by (tenant_namespace_id, id) in one batch per poll (the wake-ups the writers
// publish carrying the event rows as the fast path, the cursor read as the backstop, the startup
// and the takeover), and runs one goroutine and one in-memory scheduler per (tenant, namespace)
// placed on it (event-sourced scheduler design, rev 6, as validated by the tail POC).
//
// The scheduling layer owns all partitioning logic (process heartbeat, partition claims, namespace
// placement, chunk rolling, the per-namespace checkpoints) and writes the events of its own
// decisions (TASK_ASSIGNED, TASK_REQUEUED, TASK_ASSIGNMENT_LOST, its WORKER_DOWN verdicts) in fenced
// batches, then pushes each assignment to the gRPC process holding the worker's stream. Everything
// a user or a worker causes is written by the gRPC layer.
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
	// checkpoints and reconciles its namespace loops, and how often it places new tenants. The
	// lease is three intervals.
	OwnershipInterval time.Duration
	// RollInterval is how often the roller looks at the owned partitions.
	RollInterval time.Duration
	Roll         repov2.RollPolicy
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
	// WritePath is how passes are written; empty is repov2.WritePathNamespace.
	WritePath repov2.WritePath
	// WorkerRetention is how long a worker row that went down is kept before the owner of its
	// namespace's partition deletes it (the API's worker list stops showing a down worker after 24
	// hours, so a shorter window hides rows the list would still show). Zero disables the sweep.
	WorkerRetention time.Duration
	// IdlePollMax caps the backstop poll interval of an idle namespace (one with nothing queued,
	// assigned or waiting whose last polls returned nothing): the interval doubles from
	// TailInterval up to it while the namespace stays idle, and any wake-up for the namespace
	// resets it. Zero polls every namespace at TailInterval.
	IdlePollMax time.Duration
}

func DefaultPoolOpts() PoolOpts {
	return PoolOpts{
		OwnershipInterval: 2 * time.Second,
		RollInterval:      5 * time.Second,
		AckTimeout:        5 * time.Second,
		HeartbeatTimeout:  15 * time.Second,
		WaitHorizon:       time.Hour,
		MaxReassignments:  10,
		TailInterval:      250 * time.Millisecond,
		TailPage:          1000,
		WorkerRetention:   24 * time.Hour,
		IdlePollMax:       30 * time.Second,
		Roll: repov2.RollPolicy{
			MaxRows:   1 << 22,
			SealGrace: 30 * time.Second,
		},
	}
}

// SchedulingPool owns this process's share of the v2 partitions and runs one partitionManager per
// owned partition. It is the v2 counterpart of v1's SchedulingPool of tenantManagers.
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

	// finalizedDay is the UTC day the finalized view's partitions were last ensured for
	finalizedDay time.Time

	// writes is what the partitions' writers wrote since the last report
	writes writeStats
	// writeSlots bounds the writes in flight across the partitions, under the slots write path
	writeSlots chan struct{}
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
		writeSlots: make(chan struct{}, max(repo.MaxConns(), 1)),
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

	wg.Add(6)

	go func() {
		defer wg.Done()
		// the scheduler writes events, so it follows the active chunk of its partitions too
		p.repo.Partitions().Run(ctx, time.Second)
	}()

	go func() {
		defer wg.Done()
		p.loop(ctx, p.opts.OwnershipInterval, p.reconcile)
	}()

	// the partitions' upkeep grows with their namespaces, so it must not hold up the lease either
	go func() {
		defer wg.Done()
		p.loop(ctx, p.opts.OwnershipInterval, p.tend)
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

	go func() {
		defer wg.Done()
		p.loop(ctx, 10*time.Second, p.reportWrites)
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

// reportWrites logs what the partitions' writers wrote since the last report: how many passes and
// decisions one write carried, and how long a write took.
func (p *SchedulingPool) reportWrites(context.Context) {
	writes := p.writes.writes.Swap(0)
	passes := p.writes.passes.Swap(0)
	decisions := p.writes.decisions.Swap(0)
	busy := time.Duration(p.writes.busy.Swap(0))

	if writes == 0 {
		return
	}

	p.l.Info().
		Int64("writes", writes).
		Int64("passes", passes).
		Float64("passes_per_write", float64(passes)/float64(writes)).
		Float64("decisions_per_write", float64(decisions)/float64(writes)).
		Float64("decisions_per_pass", float64(decisions)/float64(max(passes, 1))).
		Dur("avg_pass_write", busy/time.Duration(max(passes, 1))).
		Msg("v2 scheduler: writes")
}

func (p *SchedulingPool) ttl() time.Duration {
	return 3 * p.opts.OwnershipInterval
}

// reconcile is the ownership tick: renew the lease and claim a fair share of partitions in one
// statement, record what this process owns and run a manager for every held grant. Nothing in it
// grows with the namespaces: tend does that work.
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

	owned = p.releaseExcess(ctx, owned)
	p.setOwned(owned)
	p.startManagers(ctx, owned)

	p.sweepProcesses(ctx)
}

// sweepProcesses deletes the process rows crashed processes left behind (a graceful stop deletes its
// own row, and a claim already treats an expired owner as claimable, so this is garbage collection).
// The cutoff is three leases behind now: a process that is merely paused renews within one, and a
// deleted process that still runs would register again and race a claim on its previous partitions.
// Every scheduler runs it on its ownership tick, and it must not delay the next tick's claim, which
// is this process's lease renewal: the statement never waits for a row lock (a held partition is
// ErrSweepContended, tried again next tick) and the call is bounded by one interval.
func (p *SchedulingPool) sweepProcesses(ctx context.Context) {
	sweepCtx, cancel := context.WithTimeout(ctx, p.opts.OwnershipInterval)
	defer cancel()

	deleted, err := p.repo.Scheduler().DeleteExpiredProcesses(sweepCtx, time.Now().Add(-3*p.ttl()))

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

// place is the placement tick: put the tenants no scheduler has placed yet on a partition.
func (p *SchedulingPool) place(ctx context.Context) {
	ctx, span := telemetry.NewSpan(ctx, "v2-scheduler-place-tenants")
	defer span.End()

	if err := p.repo.Scheduler().PlaceTenants(ctx); err != nil {
		p.l.Error().Err(err).Msg("v2 scheduler: could not place tenants")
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
			pm := newPartitionManager(grant, p.processID, p.repo, p.pubsub, p.l, p.opts, &p.writes, p.writeSlots)
			p.partitions[grant.PartitionID] = pm
			pm.start(ctx)
		}
	}
}

// tendPartitions gives each running manager the namespaces placed on its partition since it was
// claimed, and checkpoints its position. It returns the partitions whose manager has taken its
// snapshot.
func (p *SchedulingPool) tendPartitions(ctx context.Context) []int16 {
	p.mu.Lock()
	managers := make([]*partitionManager, 0, len(p.partitions))

	for _, pm := range p.partitions {
		managers = append(managers, pm)
	}
	p.mu.Unlock()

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
