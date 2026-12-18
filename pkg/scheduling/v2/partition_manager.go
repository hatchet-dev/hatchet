package v2

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/internal/queueutils"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// catchUpWindow is how far below the horizon a namespace with no checkpoint starts its cursor: the
// most a partition allocates inside the ingest statement timeout at the reference load, with
// margin (design 4.4, step 5).
const catchUpWindow = 1 << 17

// partitionManager is the input side of one owned partition (design 4.4, 5.1, rev 6): the snapshot
// its namespaces start from, the reader that polls every namespace's cursor in one batch, the
// subscription to the partition's wake-ups, and the routing of every row to its namespace's loop by
// tenant_namespace_id. It runs from the claim of the partition until its release.
type partitionManager struct {
	id int16
	// grant is the claim this manager runs under; a partition that changed hands and came back
	// gets a new manager under its new generation
	grant     repov2.Grant
	processID uuid.UUID
	repo      repov2.Repository
	pubsub    msgqueue.PubSub
	l         *zerolog.Logger
	opts      PoolOpts
	// writer writes the passes of the partition's namespaces, under the partition write path
	writer *passWriter
	stats  *writeStats

	// tendMu keeps an upkeep pass and stop apart: stop deletes the process's consumer rows, which a
	// checkpoint finishing after it would write back
	tendMu  sync.Mutex
	stopped bool

	mu    sync.Mutex
	loops map[int64]*namespaceManager // by v2_tenant_namespace.id
	// reader is the partition's reader once its snapshot is taken (ready)
	reader *reader

	// ready is set once the partition's own snapshot is taken: only then can a namespace placed
	// later get a snapshot of its own and a cursor in the reader
	ready atomic.Bool

	wake *wakeups
	kick chan struct{}

	// nextSweepAt is when the partition's worker rows are next swept (tend)
	nextSweepAt time.Time

	cancel context.CancelFunc
	done   chan struct{}
}

func newPartitionManager(grant repov2.Grant, processID uuid.UUID, repo repov2.Repository, pubsub msgqueue.PubSub, l *zerolog.Logger, opts PoolOpts, stats *writeStats, slots chan struct{}) *partitionManager {
	return &partitionManager{
		writer:    newPassWriterFor(opts.WritePath, repo, stats, slots),
		stats:     stats,
		id:        grant.PartitionID,
		grant:     grant,
		processID: processID,
		repo:      repo,
		pubsub:    pubsub,
		l:         l,
		opts:      opts,
		loops:     make(map[int64]*namespaceManager),
		wake:      newWakeups(int(opts.TailPage)),
		kick:      make(chan struct{}, 1),
		done:      make(chan struct{}),
	}
}

func (p *partitionManager) start(ctx context.Context) {
	ctx, p.cancel = context.WithCancel(ctx)

	if p.writer != nil {
		go p.writer.run(ctx)
	}

	go func() {
		defer close(p.done)
		p.run(ctx)
	}()
}

// stop ends the reader, the subscription and the namespace loops, fully, and deletes the process's
// consumer rows on the partition. The caller releases the partition afterwards.
func (p *partitionManager) stop() {
	p.cancel()

	p.tendMu.Lock()
	p.stopped = true
	p.tendMu.Unlock()

	<-p.done
	p.stopLoops()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := p.repo.Scheduler().DeleteConsumers(ctx, []int16{p.id}, p.processID); err != nil {
		p.l.Error().Err(err).Int16("partition_id", p.id).Msg("v2 scheduler: could not delete consumer rows")
	}
}

// stopLoops stops, and waits for, every namespace loop.
func (p *partitionManager) stopLoops() {
	p.mu.Lock()
	loops := p.loops
	p.loops = make(map[int64]*namespaceManager)
	p.reader = nil
	p.mu.Unlock()

	for _, m := range loops {
		if m.cancel != nil {
			m.stop()
		}
	}
}

// kickTail asks for a poll now.
func (p *partitionManager) kickTail() {
	select {
	case p.kick <- struct{}{}:
	default:
	}
}

// run is the partition's input loop: startup (snapshot, catch-up of every namespace to the
// horizon), then the wake-ups as the fast path with the batched poll as the backstop.
func (p *partitionManager) run(ctx context.Context) {
	retries := 0

	for ctx.Err() == nil {
		err := p.tail(ctx)

		if ctx.Err() != nil {
			return
		}

		p.l.Error().Err(err).Int16("partition_id", p.id).Msg("v2 scheduler: partition reader stopped, restarting")
		queueutils.SleepWithExponentialBackoff(100*time.Millisecond, 5*time.Second, retries)
		retries++
	}
}

func (p *partitionManager) tail(ctx context.Context) error {
	// a restart (a poll or a snapshot failed) rebuilds every loop from a fresh snapshot: the
	// positions below are this process's own checkpoints, and memory that outlived a database
	// failure may hold decisions the database lost
	p.stopLoops()

	namespaces, err := p.repo.Scheduler().ListNamespaces(ctx, []int16{p.id})

	if err != nil {
		return err
	}

	// the loops exist before the snapshot, so a row committed after it has somewhere to queue
	loops := p.register(namespaces)
	snapshotStart := time.Now()

	snap, err := p.repo.Scheduler().LoadSnapshot(ctx, p.id, namespaces, p.waitsUntil())

	if err != nil {
		p.unregister(loops)
		return err
	}

	// the first poll reads the chunk list only; until then every chunk the partition is writing to
	res, err := p.repo.Scheduler().PollNamespaces(ctx, p.id, nil, nil, p.opts.TailPage)

	if err != nil {
		p.unregister(loops)
		return err
	}

	r := newTieredReader(p.opts.TailPage, p.opts.TailInterval, res.Chunks)
	p.startLoops(ctx, r, loops, snap)

	p.mu.Lock()
	p.reader = r
	p.mu.Unlock()
	p.ready.Store(true)

	// the wake-ups are the fast path of every live namespace; a namespace still catching up
	// takes its rows from the cursor read, in order
	unsubscribe, err := p.pubsub.Sub(msgqueue.V2PartitionTopic(p.id), p.onWakeup)

	if err != nil {
		return err
	}

	defer unsubscribe() // nolint:errcheck

	caughtUpFrom := time.Now()
	p.l.Info().Int16("partition_id", p.id).Int64("horizon", snap.Horizon).Int("namespaces", len(namespaces)).Dur("snapshot", caughtUpFrom.Sub(snapshotStart)).Msg("v2 scheduler: partition claimed, catching up")

	ticker := time.NewTicker(p.opts.TailInterval)
	defer ticker.Stop()

	live := false
	var lastHandoff time.Time

	for {
		if !r.allLive() {
			// catch up: back to back polls until every namespace has confirmed every committed
			// event up to its horizon. Wake-ups keep flowing to the namespaces that are live
			if ctx.Err() != nil {
				return ctx.Err()
			}

			select {
			case <-p.wake.ready:
				if err := p.takeWakeups(ctx, r); err != nil {
					return err
				}
			default:
			}

			rows, err := p.poll(ctx, r, false)

			if err != nil {
				return err
			}

			if rows == 0 && !r.allLive() {
				// a horizon waits on a transaction still in flight
				time.Sleep(5 * time.Millisecond)
			}

			continue
		}

		if !live {
			live = true
			p.l.Info().Int16("partition_id", p.id).Dur("catch_up", time.Since(caughtUpFrom)).Msg("v2 scheduler: partition live")
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-p.wake.ready:
			pace(ctx, lastHandoff)
			lastHandoff = time.Now()

			if err := p.takeWakeups(ctx, r); err != nil {
				return err
			}

			continue
		case <-ticker.C:
		case <-p.kick:
		}

		// the backstop: whatever the wake-ups did not deliver, and the applied positions
		if _, err := p.poll(ctx, r, true); err != nil {
			return err
		}
	}
}

// handoffInterval is the least time between two wake-up hand-offs of a live partition.
const handoffInterval = time.Millisecond

// pace holds a hand-off until handoffInterval has passed since the previous one (last): under a
// sustained rate the rows of every wake-up that arrived meanwhile are handed over together, in one
// batch per namespace loop, instead of one hand-off and one apply batch per wake-up (measured: 9.6k
// hand-offs/s of 1.4 rows at 8.4k events/s). A wake-up after a quiet spell is handed over at once.
func pace(ctx context.Context, last time.Time) {
	wait := handoffInterval - time.Since(last)

	if wait <= 0 {
		return
	}

	t := time.NewTimer(wait)
	defer t.Stop()

	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// takeWakeups hands the held wake-ups to the namespaces accepting rows, and reads the log of
// those whose wake-ups went past the limit or the jump (hot from here on: their rows are in the log).
func (p *partitionManager) takeWakeups(ctx context.Context, r *reader) error {
	rows, read := p.wake.take(p.accepting())
	observed, jumped := r.observe(rows)
	read = append(read, jumped...)

	// a wake-up moves no applied position: only the loops with rows are woken
	p.dispatch(r, observed, false)

	if len(read) == 0 {
		return nil
	}

	r.promote(read)
	_, err := p.poll(ctx, r, false)

	return err
}

// poll reads the log of every namespace accepting rows and due, and hands them what it returned,
// returning how many namespaces got rows. A namespace whose page came back full has more in the
// log: it is read again once it accepts rows. A backstop poll also owes a read to the namespaces
// it skipped: they were busy, and the backstop is how their applied positions advance.
func (p *partitionManager) poll(ctx context.Context, r *reader, backstop bool) (int, error) {
	accepting := p.accepting()
	var skipped []int64

	rows, err := r.pollTiered(ctx, p.repo.Scheduler(), p.id, func(tenantNamespaceID int64) bool {
		ok := accepting(tenantNamespaceID)

		if !ok {
			skipped = append(skipped, tenantNamespaceID)
		}

		return ok
	}, p.idleness(), time.Now())

	if err != nil {
		return 0, err
	}

	if backstop {
		for _, tenantNamespaceID := range skipped {
			p.wake.readFor(tenantNamespaceID)
		}
	}

	for tenantNamespaceID, got := range rows {
		if len(got) >= int(p.opts.TailPage) {
			p.wake.readFor(tenantNamespaceID)
		}
	}

	p.dispatch(r, rows, true)

	return len(rows), nil
}

// onWakeup is the subscription handler: the batch's rows, held for the input loop.
func (p *partitionManager) onWakeup(msg *msgqueue.Message) error {
	for _, payload := range msg.Payloads {
		var rows []repov2.EventRow

		if err := json.Unmarshal(payload, &rows); err != nil {
			p.l.Error().Err(err).Msg("v2 scheduler: dropping undecodable wake-up")
			continue
		}

		p.wake.put(rows)
	}

	return nil
}

// accepting reports whether a namespace's loop takes rows now. A busy one keeps its held wake-ups
// and is skipped by the poll until it is idle. The loops are copied here, before the poll takes the
// reader's lock: startLoops takes the two locks the other way round.
func (p *partitionManager) accepting() func(tenantNamespaceID int64) bool {
	p.mu.Lock()
	loops := maps.Clone(p.loops)
	p.mu.Unlock()

	return func(tenantNamespaceID int64) bool {
		m, ok := loops[tenantNamespaceID]

		return !ok || m.accepting()
	}
}

// idleness is the reader's view of the loops for the idle tier: a loop with nothing queued,
// assigned or waiting is quiet, and may go unpolled for up to IdlePollMax; one with UP workers for
// a third of the heartbeat timeout at most, so that a heartbeat whose wake-up was lost is still
// read before the worker is judged silent (the SDKs heartbeat every few seconds). The loops are
// copied as in accepting, for the same lock-order reason.
func (p *partitionManager) idleness() idleness {
	if p.opts.IdlePollMax <= 0 {
		return alwaysHot
	}

	p.mu.Lock()
	loops := maps.Clone(p.loops)
	p.mu.Unlock()

	return func(tenantNamespaceID int64) (time.Duration, bool) {
		m, ok := loops[tenantNamespaceID]

		if !ok || !m.quiet.Load() {
			return 0, false
		}

		cap := p.opts.IdlePollMax

		if m.hasWorkers.Load() && p.opts.HeartbeatTimeout > 0 {
			cap = min(cap, p.opts.HeartbeatTimeout/3)
		}

		return cap, true
	}
}

// dispatch hands every loop its namespace's rows and its applied position, or, when all is false,
// only the loops that have rows (a poll moves applied positions and wakes every loop; a wake-up
// hand-off moves none, and waking every loop of the partition for each would cost O(namespaces)
// per hand-off). Rows are already by tenant_namespace_id; a namespace with rows but no loop was
// dropped by the reader. The loop records the position once it has applied the batch: the
// checkpoint never runs ahead of memory.
func (p *partitionManager) dispatch(r *reader, rows map[int64][]repov2.EventRow, all bool) {
	if !all && len(rows) == 0 {
		return
	}

	positions := r.positions()

	p.mu.Lock()
	loops := make([]*namespaceManager, 0, len(p.loops))

	for _, m := range p.loops {
		loops = append(loops, m)
	}
	p.mu.Unlock()

	for _, m := range loops {
		nsRows := rows[m.ns.ID]

		if !all && len(nsRows) == 0 {
			continue
		}

		applied, ok := positions[m.ns.ID]

		if !ok {
			// registered, not yet in the reader: its snapshot is being taken
			continue
		}

		m.push(inbound{rows: nsRows, applied: applied})
	}
}

// register creates the loops of namespaces that have none yet and returns them, not started.
func (p *partitionManager) register(namespaces []repov2.Namespace) []*namespaceManager {
	p.mu.Lock()
	defer p.mu.Unlock()

	var created []*namespaceManager

	for _, ns := range namespaces {
		if _, ok := p.loops[ns.ID]; ok {
			continue
		}

		m := newNamespaceManager(ns, p.grant, p.processID, p.repo, p.l, p.opts, p.writer, p.wake.signal)
		m.stats = p.stats
		p.loops[ns.ID] = m
		created = append(created, m)
	}

	return created
}

// unregister forgets loops that were never started, unless a rebuild of the partition has replaced
// them since (the replacement is the one running; it stays).
func (p *partitionManager) unregister(loops []*namespaceManager) {
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, m := range loops {
		if p.loops[m.ns.ID] == m {
			delete(p.loops, m.ns.ID)
		}
	}
}

// startLoops starts registered loops from the snapshot, under the lock: each gets its cursor in
// the reader (the predecessor's OWNER position, else a bounded distance below the horizon; design
// 4.4) and its goroutine. A loop a rebuild of the partition has replaced since it was registered
// is skipped (the replacement runs; two loops of one namespace would each account the slots). The
// PRIMARY rows are inserted once the lock is released.
func (p *partitionManager) startLoops(ctx context.Context, r *reader, loops []*namespaceManager, snap *repov2.PartitionSnapshot) {
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, m := range loops {
		if p.loops[m.ns.ID] != m {
			continue
		}

		start, ok := snap.Starts[m.ns.ID]

		if !ok {
			start = max(snap.Horizon-catchUpWindow, 0)
		}

		r.add(m.ns.ID, start, snap.Horizon)
		m.start(ctx, snap.Namespaces[m.ns.ID], snap.Horizon)

		p.l.Info().Str("tenant_id", m.ns.TenantID.String()).Str("namespace", m.ns.Namespace).Int16("partition_id", p.id).Int64("start", start).Int64("horizon", snap.Horizon).Msg("v2 scheduler: started namespace loop")
	}
}

// tend is the manager's upkeep pass, once its snapshot is taken: loops for the namespaces placed
// on the partition since, then a checkpoint. ok: the snapshot is taken and the manager runs.
func (p *partitionManager) tend(ctx context.Context, namespaces []repov2.Namespace) (ok bool, err error) {
	p.tendMu.Lock()
	defer p.tendMu.Unlock()

	if p.stopped || !p.ready.Load() {
		return false, nil
	}

	p.addNamespaces(ctx, namespaces)

	if err := p.checkpoint(ctx); err != nil {
		return true, err
	}

	return true, p.sweepWorkers(ctx)
}

// sweepBatch is how many worker rows one sweep statement deletes at most, and sweepBatches how
// many statements one tick runs: a backlog is worked off over ticks, each statement short.
// sweepInterval is how often a partition with no backlog is swept: rows age past a retention of
// hours, so a minute of lag costs nothing and an idle partition costs one statement a minute.
const (
	sweepBatch    = 1000
	sweepBatches  = 8
	sweepInterval = time.Minute
)

// sweepWorkers deletes the partition's worker rows that have been down longer than the retention
// window, in bounded batches behind the fence (design: review block 10). Each batch is its own
// short transaction that never waits on a worker row (SKIP LOCKED) and takes every worker row
// before its children, as every writer of worker rows does, so a registration, a heartbeat or a
// WORKER_DOWN on a row the sweep is deleting waits for one batch at most, no cycle through child
// rows exists, and the sweep waits only for the fence, holding nothing; the owner of a partition
// is the only sweeper of its rows, and a sweeper that lost the
// partition is refused by the fence. The tick's lease is not held up: the whole sweep is bounded
// by one interval. A partition left with a backlog (the last batch was full) is swept again next
// tick, one with none in sweepInterval.
func (p *partitionManager) sweepWorkers(ctx context.Context) error {
	if p.opts.WorkerRetention <= 0 {
		return nil
	}

	now := time.Now()

	if now.Before(p.nextSweepAt) {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, p.opts.OwnershipInterval)
	defer cancel()

	cutoff := now.Add(-p.opts.WorkerRetention)
	deleted, backlog := 0, false

	for range sweepBatches {
		n, err := p.repo.Scheduler().SweepInactiveWorkers(ctx, p.grant, p.processID, cutoff, sweepBatch)

		if err != nil {
			if deleted > 0 {
				p.l.Info().Int16("partition_id", p.id).Int("deleted", deleted).Msg("v2 scheduler: deleted worker rows past retention")
			}

			return fmt.Errorf("worker sweep: %w", err)
		}

		deleted += n
		backlog = n >= sweepBatch

		if !backlog {
			break
		}
	}

	if !backlog {
		p.nextSweepAt = now.Add(sweepInterval)
	}

	if deleted > 0 {
		p.l.Info().Int16("partition_id", p.id).Int("deleted", deleted).Msg("v2 scheduler: deleted worker rows past retention")
	}

	return nil
}

// addNamespaces starts loops for namespaces placed on the partition since it was claimed: each
// gets its own snapshot and its own cursor, and goes live once the reader has confirmed that
// snapshot's horizon for it. Called from the ownership tick, once the partition's own snapshot is
// taken (ready).
func (p *partitionManager) addNamespaces(ctx context.Context, namespaces []repov2.Namespace) {
	loops := p.register(namespaces)

	if len(loops) == 0 {
		return
	}

	added := make([]repov2.Namespace, len(loops))

	for i, m := range loops {
		added[i] = m.ns
	}

	snap, err := p.repo.Scheduler().LoadSnapshot(ctx, p.id, added, p.waitsUntil())

	if err != nil {
		p.l.Error().Err(err).Int16("partition_id", p.id).Msg("v2 scheduler: could not load new namespaces")
		// forgotten: the next tick tries again
		p.unregister(loops)

		return
	}

	p.mu.Lock()
	r := p.reader
	p.mu.Unlock()

	if r == nil {
		// the reader is being rebuilt: its own snapshot lists these namespaces
		p.unregister(loops)
		return
	}

	p.startLoops(ctx, r, loops, snap)

	// the reader polls back to back until the new cursors reach their horizon
	p.kickTail()
}

// checkpoint writes each namespace's applied position into the process's PRIMARY row for it (design
// 3.3): the namespace's own position, not a partition-wide one. A namespace whose position has not
// moved since its last checkpoint is skipped: an idle namespace costs the tick nothing.
func (p *partitionManager) checkpoint(ctx context.Context) error {
	p.mu.Lock()
	loops := make([]*namespaceManager, 0, len(p.loops))

	for _, m := range p.loops {
		loops = append(loops, m)
	}
	p.mu.Unlock()

	positions := make([]repov2.NamespacePosition, 0, len(loops))
	var written []*namespaceManager

	for _, m := range loops {
		applied := m.applied.Load()

		if applied <= 0 || (m.registered && applied == m.checkpointed) {
			continue
		}

		positions = append(positions, repov2.NamespacePosition{Namespace: m.ns, Applied: applied, New: !m.registered})
		written = append(written, m)
	}

	if len(positions) == 0 {
		return nil
	}

	// the rows of new namespaces go in with the batch: one round trip however many tenants came up
	if err := p.repo.Scheduler().Checkpoint(ctx, p.grant, positions, p.processID); err != nil {
		return err
	}

	for i, m := range written {
		m.registered = true
		m.checkpointed = positions[i].Applied
	}

	return nil
}

// waitsUntil is the horizon of the waits a snapshot loads.
func (p *partitionManager) waitsUntil() time.Time {
	if p.opts.WaitHorizon <= 0 {
		return time.Unix(1<<62, 0)
	}

	return time.Now().Add(p.opts.WaitHorizon)
}
