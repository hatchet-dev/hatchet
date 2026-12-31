package v2

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/pkg/integrations/metrics/prometheus"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

type PoolOpts struct {
	// OwnershipInterval is how often the pool renews its lease and reconciles partition ownership.
	// The lease TTL is 3 * OwnershipInterval.
	OwnershipInterval time.Duration
	// ChunkCheckInterval is how often the pool checks and seals event-log chunks for owned partitions.
	ChunkCheckInterval time.Duration
	Chunks             repov2.ChunkPolicy
	// OnOwnershipChange, if set, runs whenever Owned changes, including when a partition is regained at
	// a new generation. Excess partitions are reported gone before they are released in the database.
	OnOwnershipChange func(owned []repov2.Grant)
}

func DefaultPoolOpts() PoolOpts {
	return PoolOpts{
		OwnershipInterval:  2 * time.Second,
		ChunkCheckInterval: 5 * time.Second,
		Chunks: repov2.ChunkPolicy{
			MaxRows:   1 << 22,
			SealGrace: 30 * time.Second,
		},
	}
}

// finalizedRunPartitionsInterval is how often a scheduler makes sure the day partitions of
// v2_finalized_runs exist, the same interval v1 creates its day partitions on. They are created two
// days ahead, and a deployment whose partitions have gone stale gets today's when the loop starts.
const finalizedRunPartitionsInterval = 15 * time.Minute

// SchedulingPool is one scheduler process's membership in the group of schedulers that share the
// v2 partitions. It runs the process's loops: claim and renew a fair share of the partitions, close
// and seal the event-log chunks of the partitions it owns, keep the day partitions of
// v2_finalized_runs created, and refresh the partition cache. Owned reports the partitions it
// holds, and OnOwnershipChange tells the caller when that set changes. It has the role and the name
// of v1's SchedulingPool.
type SchedulingPool struct {
	repo    repov2.Repository
	pubsub  msgqueue.PubSub
	l       *zerolog.Logger
	opts    PoolOpts
	process *repov2.ProcessRegistration

	mu    sync.Mutex
	owned []repov2.Grant
}

func NewSchedulingPool(repo repov2.Repository, pubsub msgqueue.PubSub, l *zerolog.Logger, opts PoolOpts) *SchedulingPool {
	return &SchedulingPool{
		repo:    repo,
		pubsub:  pubsub,
		l:       l,
		opts:    opts,
		process: repov2.NewProcessRegistration(repo.Processes(), sqlcv2.V2ProcessKindSCHEDULER),
	}
}

func (p *SchedulingPool) ProcessID() uuid.UUID {
	return p.process.ID()
}

// Owned returns the grants held as of the last ownership tick, ordered by partition ID.
// Callers must still fence writes in the database because ownership may have changed since the tick.
func (p *SchedulingPool) Owned() []repov2.Grant {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.owned
}

// Start runs the pool's background loops until ctx is canceled. The returned cleanup function stops
// the loops, notifies ownership listeners, releases owned partitions, and deletes the process row.
func (p *SchedulingPool) Start(ctx context.Context) (func() error, error) {
	// one buffered wake-up is enough: a claim takes whatever is free by the time it runs
	released := make(chan struct{}, 1)

	unsubscribe, err := p.pubsub.Sub(msgqueue.V2PartitionsReleasedTopic(), func(*msgqueue.Message) error {
		select {
		case released <- struct{}{}:
		default:
		}

		return nil
	})

	if err != nil {
		return nil, fmt.Errorf("could not subscribe to released partitions: %w", err)
	}

	ctx, cancel := context.WithCancel(ctx)

	var wg sync.WaitGroup

	wg.Go(func() {
		p.repo.Partitions().Run(ctx, time.Second)
	})

	wg.Go(func() {
		repov2.TickOrWake(ctx, p.opts.OwnershipInterval, released, p.reconcile)
	})

	wg.Go(func() {
		repov2.Tick(ctx, p.opts.ChunkCheckInterval, p.maintainChunks)
	})

	// Separate loop so slow chunk seals do not delay day-partition maintenance.
	wg.Go(func() {
		repov2.Tick(ctx, finalizedRunPartitionsInterval, p.ensureFinalizedRunPartitions)
	})

	return func() error {
		cancel()
		wg.Wait()

		// last, because it can wait on a broker that is reconnecting
		defer func() {
			if err := unsubscribe(); err != nil {
				p.l.Warn().Err(err).Msg("v2 scheduler: could not unsubscribe from released partitions")
			}
		}()

		releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer releaseCancel()

		p.setOwned(nil)

		if err := p.repo.Scheduler().ReleasePartitions(releaseCtx, p.process.ID()); err != nil {
			return err
		}

		if err := p.process.Delete(releaseCtx); err != nil {
			return err
		}

		// after the delete: peers count this process in the fair share until its row is gone
		select {
		case <-p.announceReleased():
		case <-releaseCtx.Done():
		}

		return nil
	}, nil
}

func (p *SchedulingPool) ttl() time.Duration {
	return 3 * p.opts.OwnershipInterval
}

func (p *SchedulingPool) reconcile(ctx context.Context) {
	ctx, span := telemetry.NewSpan(ctx, "v2-scheduler-reconcile-ownership")
	defer span.End()

	// Bound the whole tick to one interval so a slow release or cleanup never delays the next lease renewal.
	ctx, cancel := context.WithTimeout(ctx, p.opts.OwnershipInterval)
	defer cancel()

	owned, err := p.repo.Scheduler().ClaimPartitions(ctx, p.process.ID(), p.ttl())

	if err != nil {
		p.l.Error().Err(err).Msg("v2 scheduler: could not claim partitions")
		return
	}

	keep, excess := p.splitExcess(ctx, owned)

	// before the release, so that local work on the excess stops before a peer can claim it
	p.setOwned(keep)
	p.release(ctx, excess)

	p.deleteExpiredProcesses(ctx)
}

// deleteExpiredProcesses sweeps crashed process rows after 3 lease TTLs so a briefly stalled
// process can renew before being deleted. A locked partition fails the delete at once, and the next
// tick retries it.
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

func (p *SchedulingPool) setOwned(owned []repov2.Grant) {
	p.mu.Lock()
	changed := !slices.Equal(p.owned, owned)
	p.owned = owned
	p.mu.Unlock()

	if changed && p.opts.OnOwnershipChange != nil {
		p.opts.OnOwnershipChange(owned)
	}
}

// partitionCount matches the 64 rows seeded into v2_partition.
const partitionCount = 64

// splitExcess splits off the grants above this process's fair share. When the share can't be read,
// nothing is excess.
func (p *SchedulingPool) splitExcess(ctx context.Context, owned []repov2.Grant) (keep, excess []repov2.Grant) {
	fair, err := p.repo.Scheduler().FairShare(ctx, partitionCount)

	if err != nil || len(owned) <= fair {
		return owned, nil
	}

	return owned[:fair], owned[fair:]
}

// release gives partitions back, because v2_claim_partitions never takes them from a live owner. After
// a failure, the next successful claim returns the grants this process still holds.
func (p *SchedulingPool) release(ctx context.Context, grants []repov2.Grant) {
	if len(grants) == 0 {
		return
	}

	ids := make([]int16, len(grants))

	for i, grant := range grants {
		ids[i] = grant.PartitionID
	}

	if err := p.repo.Scheduler().ReleaseSomePartitions(ctx, p.process.ID(), ids); err != nil {
		p.l.Error().Err(err).Msg("v2 scheduler: could not release excess partitions")
		return
	}

	p.announceReleased()

	p.l.Info().Int("released", len(grants)).Msg("v2 scheduler: released partitions above fair share")
}

// announceReleased wakes the other schedulers to claim. It publishes in the background, because a
// stalled broker can block a publish past its context and the caller may be renewing the lease. The
// returned channel closes when the publish is done.
func (p *SchedulingPool) announceReleased() <-chan struct{} {
	done := make(chan struct{})

	go func() {
		defer close(done)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		msg := &msgqueue.Message{ID: msgqueue.MsgIDV2PartitionsReleased}

		if err := p.pubsub.Pub(ctx, msgqueue.V2PartitionsReleasedTopic(), msg); err != nil {
			p.l.Warn().Err(err).Msg("v2 scheduler: could not announce released partitions")
		}
	}()

	return done
}

func (p *SchedulingPool) maintainChunks(ctx context.Context) {
	p.reportOldestClosingChunk(ctx)
	p.closeAndSealChunks(ctx)
}

// reportOldestClosingChunk checks all partitions, not just owned ones, so an unsealed chunk whose
// owner is stuck or gone still surfaces in metrics.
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

func (p *SchedulingPool) closeAndSealChunks(ctx context.Context) {
	owned := p.Owned()

	if len(owned) == 0 {
		return
	}

	ctx, span := telemetry.NewSpan(ctx, "v2-scheduler-close-chunks")
	defer span.End()

	closed, err := p.repo.Scheduler().CloseAndSealChunks(ctx, p.process.ID(), owned, p.opts.Chunks)

	if err != nil {
		p.l.Error().Err(err).Msg("v2 scheduler: could not close or seal chunks")
	}

	if closed > 0 {
		p.l.Info().Int("chunks", closed).Msg("v2 scheduler: closed chunks")
	}
}
