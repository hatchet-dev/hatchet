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
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

type PoolOpts struct {
	// OwnershipInterval is how often the process heartbeats, claims partitions, checkpoints and
	// reconciles its namespace loops. The process TTL is three intervals.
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
	// TailInterval is how often the tail of a live partition runs as the backstop of the wake-ups.
	TailInterval time.Duration
	// TailPage is how many rows one tail read returns at most.
	TailPage int32
}

func DefaultPoolOpts() PoolOpts {
	return PoolOpts{
		OwnershipInterval: 2 * time.Second,
		RollInterval:      5 * time.Second,
		AckTimeout:        5 * time.Second,
		HeartbeatTimeout:  15 * time.Second,
		TailInterval:      250 * time.Millisecond,
		TailPage:          1000,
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
	owned      []int16
	onChange   func(owned []int16)
	partitions map[int16]*partitionManager

	// processes is every gRPC process the ownership tick has listed, alive (true) or since
	// expired (false), shared by the namespace loops: a process never listed is not expired, so a
	// dispatcher that registered since the last tick is not downed on its first WORKER_UP
	processes atomic.Pointer[map[uuid.UUID]bool]

	// registered is set once the process row exists; only then is there anything to clean up
	registered atomic.Bool

	// finalizedDay is the UTC day the finalized view's partitions were last ensured for
	finalizedDay time.Time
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

	p.processes.Store(&map[uuid.UUID]bool{})

	// a partition this process gives up is reported before it changes hands: its loops stop first
	p.OnOwnershipChange(p.stopPartitionsOff)

	return p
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

// liveProcesses is what the namespace loops read.
func (p *SchedulingPool) liveProcesses() map[uuid.UUID]bool {
	return *p.processes.Load()
}

// Start runs the pool until ctx ends. The returned function stops the partition managers and hands
// the partitions back so another scheduler can take them without waiting out the heartbeat.
func (p *SchedulingPool) Start(ctx context.Context) (func() error, error) {
	ctx, cancel := context.WithCancel(ctx)

	var wg sync.WaitGroup

	wg.Add(3)

	go func() {
		defer wg.Done()
		// the scheduler writes events, so it follows the active chunk of its partitions too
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
// partitions, record what this process owns, run a manager for every owned partition and a loop
// for every namespace placed on it, checkpoint and clean up after dead consumers.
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

	owned = p.releaseExcess(ctx, owned)
	p.setOwned(owned)

	// which gRPC processes can still deliver: read once per tick for every loop
	if live, err := sched.ListLiveProcesses(ctx); err != nil {
		p.l.Error().Err(err).Msg("v2 scheduler: could not list live processes")
	} else {
		processes := make(map[uuid.UUID]bool, len(live))

		for id := range *p.processes.Load() {
			processes[id] = false
		}

		for id := range live {
			processes[id] = true
		}

		p.processes.Store(&processes)
	}

	// the rows of dead consumers go once the managers have read their predecessors' positions
	if ready := p.startPartitions(ctx, owned); len(ready) > 0 {
		if err := sched.DeleteDeadConsumers(ctx, ready); err != nil {
			p.l.Error().Err(err).Msg("v2 scheduler: could not delete dead consumer rows")
		}
	}
}

// startPartitions makes the set of running partition managers match the owned partitions (the
// ones this process no longer owns were stopped by the ownership callback), gives each the
// namespaces placed on it since it was claimed, and checkpoints its position. It returns the
// partitions whose manager has taken its snapshot.
func (p *SchedulingPool) startPartitions(ctx context.Context, owned []int16) []int16 {
	namespaces, err := p.repo.Scheduler().ListNamespaces(ctx, owned)

	if err != nil {
		p.l.Error().Err(err).Msg("v2 scheduler: could not list namespaces")
		return nil
	}

	byPartition := make(map[int16][]repov2.Namespace)

	for _, ns := range namespaces {
		byPartition[ns.PartitionID] = append(byPartition[ns.PartitionID], ns)
	}

	p.mu.Lock()
	managers := make([]*partitionManager, 0, len(owned))

	for _, id := range owned {
		pm, ok := p.partitions[id]

		if !ok {
			pm = newPartitionManager(id, p.processID, p.repo, p.pubsub, p.l, p.opts, p.liveProcesses)
			p.partitions[id] = pm
			pm.start(ctx)
		}

		managers = append(managers, pm)
	}
	p.mu.Unlock()

	var ready []int16

	for _, pm := range managers {
		if !pm.ready.Load() {
			continue
		}

		ready = append(ready, pm.id)
		pm.addNamespaces(ctx, byPartition[pm.id])

		if err := pm.checkpoint(ctx); err != nil {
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

// stopPartitionsOff stops, and waits for, the managers of partitions that are not among the owned
// ones. It is the ownership callback, so it runs before a partition is released and when the pool
// shuts down.
func (p *SchedulingPool) stopPartitionsOff(owned []int16) {
	var stopped []*partitionManager

	p.mu.Lock()
	for id, pm := range p.partitions {
		if !slices.Contains(owned, id) {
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
// first, or a peer just joined) stops the loops on the excess and hands those partitions back for
// the peer to claim. Returns what this process still owns.
func (p *SchedulingPool) releaseExcess(ctx context.Context, owned []int16) []int16 {
	fair, err := p.repo.Scheduler().FairShare(ctx, partitionCount)

	if err != nil || len(owned) <= fair {
		return owned
	}

	keep, release := owned[:fair], owned[fair:]

	// the loops on the excess are fully stopped before it changes hands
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
