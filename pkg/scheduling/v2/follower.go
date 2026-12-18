package v2

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/internal/queueutils"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// FollowerOpts configures a Follower.
type FollowerOpts struct {
	// Interval is the tick: the process heartbeat, the division of the namespaces between the live
	// followers and the checkpoint. The process TTL is three intervals.
	Interval time.Duration
	// TailInterval is how often a live partition's log is re-read as the backstop of the wake-ups.
	TailInterval time.Duration
	// TailPage is how many rows one read returns at most.
	TailPage int32
	// Apply projects one namespace's rows, in id order. A position is checkpointed only once every
	// batch at or below it has returned nil; an error restarts the partition's reader from the
	// checkpoint, so Apply must be idempotent.
	Apply func(ctx context.Context, ns repov2.Namespace, rows []repov2.EventRow) error
	// Hold is the lowest event id of the namespace that Apply has taken but not projected yet (an
	// event it waits on another for), zero when none: the checkpoint stays below it. Optional.
	Hold func(tenantNamespaceID int64) int64
}

// Follower is the OLAP writer's side of the consumer model (05-olap.md): the scheduler's reader
// with decide off. It runs as a v2_process of kind OLAP, follows every namespace the division
// gives it (its id modulo the number of live OLAP processes, by this process's position among
// them), one partitionFollower per partition with followed namespaces, each a cursor read per
// namespace batched per poll with the partition's wake-ups as the fast path, exactly as
// partitionManager.tail minus the views and the loops. Its consumer rows have role OLAP and are
// checkpointed to the position Apply has confirmed.
type Follower struct {
	repo      repov2.Repository
	pubsub    msgqueue.PubSub
	l         *zerolog.Logger
	opts      FollowerOpts
	processID uuid.UUID

	mu         sync.Mutex
	partitions map[int16]*partitionFollower

	// registered is set once the process row exists; only then is there anything to clean up
	registered atomic.Bool
}

func NewFollower(repo repov2.Repository, pubsub msgqueue.PubSub, l *zerolog.Logger, opts FollowerOpts) *Follower {
	return &Follower{
		repo:       repo,
		pubsub:     pubsub,
		l:          l,
		opts:       opts,
		processID:  uuid.New(),
		partitions: make(map[int16]*partitionFollower),
	}
}

func (f *Follower) ProcessID() uuid.UUID {
	return f.processID
}

// Start runs the follower until ctx ends. The returned function stops the readers, checkpoints
// one last time and deletes the process row; the consumer rows stay, with their positions, for
// the next OLAP process to start from.
func (f *Follower) Start(ctx context.Context) (func() error, error) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})

	go func() {
		defer close(done)

		ticker := time.NewTicker(f.opts.Interval)
		defer ticker.Stop()

		for {
			// while no tenant is on v2 the ticks do nothing, as the scheduler's
			if f.repo.Tenants().Any(ctx) {
				f.tick(ctx)
			}

			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	return func() error {
		cancel()
		<-done

		f.mu.Lock()
		partitions := f.partitions
		f.partitions = make(map[int16]*partitionFollower)
		f.mu.Unlock()

		for _, pf := range partitions {
			pf.stop()
		}

		if !f.registered.Load() {
			return nil
		}

		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()

		for _, pf := range partitions {
			pf.checkpoint(stopCtx)
		}

		return f.repo.Scheduler().DeleteProcess(stopCtx, f.processID)
	}, nil
}

// tick: stay alive, divide the namespaces between the live OLAP processes, make the partition
// followers match this process's share, checkpoint, and clean up after dead followers.
func (f *Follower) tick(ctx context.Context) {
	sched := f.repo.Scheduler()

	if err := sched.HeartbeatProcess(ctx, f.processID, sqlcv2.V2ProcessKindOLAP, 3*f.opts.Interval); err != nil {
		f.l.Error().Err(err).Msg("v2 olap: heartbeat failed")
		return
	}

	f.registered.Store(true)

	live, err := sched.ListLiveProcesses(ctx, sqlcv2.V2ProcessKindOLAP)

	if err != nil {
		f.l.Error().Err(err).Msg("v2 olap: could not list the live OLAP processes")
		return
	}

	index := slices.Index(live, f.processID)

	if index < 0 {
		f.l.Warn().Msg("v2 olap: this process is not among the live OLAP processes")
		return
	}

	namespaces, err := sched.ListAllNamespaces(ctx)

	if err != nil {
		f.l.Error().Err(err).Msg("v2 olap: could not list namespaces")
		return
	}

	// the division: deterministic in the namespace's surrogate and the sorted live processes,
	// so every follower computes the same assignment from the same rows
	wanted := make(map[int16][]repov2.Namespace)

	for _, ns := range namespaces {
		if ns.ID%int64(len(live)) == int64(index) {
			wanted[ns.PartitionID] = append(wanted[ns.PartitionID], ns)
		}
	}

	f.mu.Lock()
	var stopped []*partitionFollower
	followers := make([]*partitionFollower, 0, len(wanted))

	for id, pf := range f.partitions {
		if _, ok := wanted[id]; !ok {
			stopped = append(stopped, pf)
			delete(f.partitions, id)
		}
	}

	for id := range wanted {
		pf, ok := f.partitions[id]

		if !ok {
			pf = newPartitionFollower(id, f.processID, f.repo, f.pubsub, f.l, f.opts)
			f.partitions[id] = pf
		}

		followers = append(followers, pf)
	}
	f.mu.Unlock()

	// a partition with nothing left to follow. Its rows stay: the namespaces' next followers
	// start from them (a row of a live process is read like a dead one's, as the max)
	for _, pf := range stopped {
		pf.set(ctx, nil)
		pf.stop()
	}

	var checkpointed []int64

	for _, pf := range followers {
		pf.set(ctx, wanted[pf.id])
		pf.start(ctx)
		pf.checkpoint(ctx)
		checkpointed = append(checkpointed, pf.checkpointed()...)
	}

	// the dead rows of a namespace go only once this process has written its own row for it at or
	// above the inherited position: until then the dead row is the namespace's only checkpoint
	if len(checkpointed) > 0 {
		if err := sched.DeleteDeadOLAPConsumers(ctx, checkpointed); err != nil {
			f.l.Error().Err(err).Msg("v2 olap: could not delete dead consumer rows")
		}
	}
}

// checkpoint writes each followed namespace's projected position into this process's OLAP row for
// it: after every applied batch (so the tail a list merges stays as small as the batch in flight)
// and on the tick (for positions a released hold moves without a batch). A missing row is inserted
// first; a refusal (the process row lapsed and a peer deleted the consumer rows meanwhile) forgets
// the rows, so the next checkpoint inserts them again.
func (p *partitionFollower) checkpoint(ctx context.Context) {
	positions := p.positions(ctx)

	if len(positions) == 0 {
		return
	}

	if err := p.repo.Scheduler().CheckpointFollower(ctx, positions, p.processID); err != nil {
		if errors.Is(err, repov2.ErrNotOwner) {
			p.l.Warn().Int16("partition_id", p.id).Msg("v2 olap: checkpoint refused, the process or its rows are gone")
			p.forgetRegistrations()
		} else {
			p.l.Error().Err(err).Int16("partition_id", p.id).Msg("v2 olap: could not checkpoint")
		}

		return
	}

	p.markCheckpointed(positions)
}

// partitionFollower reads the followed namespaces of one partition: partitionManager's input side
// without decisions. It runs from its first namespace until its last is gone.
type partitionFollower struct {
	id        int16
	processID uuid.UUID
	repo      repov2.Repository
	pubsub    msgqueue.PubSub
	l         *zerolog.Logger
	opts      FollowerOpts

	mu         sync.Mutex
	namespaces map[int64]repov2.Namespace
	// reader is the partition's reader once its start is read; nil while it is being rebuilt
	reader *reader
	// projected is, by namespace, the reader's applied position as of the last batch Apply
	// confirmed, held below what Apply still waits on: what the checkpoint writes
	projected map[int64]int64
	// registered is set once the process's OLAP row for the namespace exists; written once a
	// checkpoint of the namespace through that row succeeded
	registered map[int64]bool
	written    map[int64]bool

	wake *wakeups
	kick chan struct{}

	cancel context.CancelFunc
	done   chan struct{}
}

func newPartitionFollower(id int16, processID uuid.UUID, repo repov2.Repository, pubsub msgqueue.PubSub, l *zerolog.Logger, opts FollowerOpts) *partitionFollower {
	return &partitionFollower{
		id:         id,
		processID:  processID,
		repo:       repo,
		pubsub:     pubsub,
		l:          l,
		opts:       opts,
		namespaces: make(map[int64]repov2.Namespace),
		projected:  make(map[int64]int64),
		registered: make(map[int64]bool),
		written:    make(map[int64]bool),
		wake:       newWakeups(int(opts.TailPage)),
		kick:       make(chan struct{}, 1),
	}
}

// start runs the reader; a running one is left alone.
func (p *partitionFollower) start(ctx context.Context) {
	if p.done != nil {
		return
	}

	ctx, p.cancel = context.WithCancel(ctx)
	p.done = make(chan struct{})

	go func() {
		defer close(p.done)
		p.run(ctx)
	}()
}

func (p *partitionFollower) stop() {
	if p.done == nil {
		return
	}

	p.cancel()
	<-p.done
	p.done = nil
}

func (p *partitionFollower) kickTail() {
	select {
	case p.kick <- struct{}{}:
	default:
	}
}

func (p *partitionFollower) run(ctx context.Context) {
	retries := 0

	for ctx.Err() == nil {
		err := p.tail(ctx)

		if ctx.Err() != nil {
			return
		}

		p.l.Error().Err(err).Int16("partition_id", p.id).Msg("v2 olap: partition reader stopped, restarting")
		queueutils.SleepWithExponentialBackoff(100*time.Millisecond, 5*time.Second, retries)
		retries++
	}
}

// tail is partitionManager.tail without views or loops: the start positions, the chunks that may
// hold anything above them (sealed ones included: the scheduler's snapshot covers what its reader
// never reads, nothing covers it here), the reader over the followed namespaces, the wake-up
// subscription, catch-up, then wake-ups with the poll as the backstop. A restart (a poll or Apply
// failed) rebuilds the reader from the checkpoints: whatever was projected past them is projected
// again, idempotently.
func (p *partitionFollower) tail(ctx context.Context) error {
	p.mu.Lock()
	p.reader = nil
	p.mu.Unlock()

	snap, err := p.repo.Scheduler().LoadFollowerStart(ctx, p.id)

	if err != nil {
		return err
	}

	p.mu.Lock()
	lowest := snap.Horizon

	for _, ns := range p.namespaces {
		lowest = min(lowest, start(snap, ns.ID))
	}
	p.mu.Unlock()

	chunks, err := p.repo.Scheduler().ListRetainedChunks(ctx, p.id, lowest)

	if err != nil {
		return err
	}

	r := newReader(p.opts.TailPage, chunks)

	// every followed namespace gets its cursor under the lock: one added meanwhile is added by
	// set once the reader is in place, never twice and never missed
	p.mu.Lock()
	for _, ns := range p.namespaces {
		p.add(r, ns, snap)
	}
	p.reader = r
	p.mu.Unlock()

	unsubscribe, err := p.pubsub.Sub(msgqueue.V2PartitionTopic(p.id), p.onWakeup)

	if err != nil {
		return err
	}

	defer unsubscribe() // nolint:errcheck

	p.l.Info().Int16("partition_id", p.id).Int64("horizon", snap.Horizon).Int64("oldest", snap.Oldest).Int("chunks", len(chunks)).Msg("v2 olap: following partition, catching up")

	ticker := time.NewTicker(p.opts.TailInterval)
	defer ticker.Stop()

	live := false

	for {
		if !r.allLive() {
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

			got, _, err := p.poll(ctx, r)

			if err != nil {
				return err
			}

			if !got && !r.allLive() {
				time.Sleep(5 * time.Millisecond)
			}

			continue
		}

		if !live {
			live = true
			p.l.Info().Int16("partition_id", p.id).Msg("v2 olap: partition live")
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-p.wake.ready:
			if err := p.takeWakeups(ctx, r); err != nil {
				return err
			}

			continue
		case <-ticker.C:
		case <-p.kick:
		}

		_, full, err := p.poll(ctx, r)

		if err != nil {
			return err
		}

		// a full page means more in the log: read again now, not at the next tick
		if full {
			p.kickTail()
		}
	}
}

// start is where a namespace's cursor begins: its OLAP checkpoint, else the oldest retained
// position of the partition (everything still in Postgres is projected; a bounded distance below
// the horizon would skip events, and the scheduler's snapshot that makes that safe for it has no
// counterpart here).
func start(snap *repov2.PartitionSnapshot, tenantNamespaceID int64) int64 {
	if s, ok := snap.Starts[tenantNamespaceID]; ok {
		return s
	}

	return snap.Oldest
}

// add gives a namespace its cursor. Under p.mu.
func (p *partitionFollower) add(r *reader, ns repov2.Namespace, snap *repov2.PartitionSnapshot) {
	s := start(snap, ns.ID)
	r.add(ns.ID, s, snap.Horizon)
	p.l.Info().Str("tenant_id", ns.TenantID.String()).Str("namespace", ns.Namespace).Int16("partition_id", p.id).Int64("start", s).Int64("horizon", snap.Horizon).Msg("v2 olap: following namespace")
}

func accepting(int64) bool { return true }

// poll reads every followed namespace's log and applies what it returned; it reports whether any
// namespace got rows and whether any got a full page.
func (p *partitionFollower) poll(ctx context.Context, r *reader) (got bool, full bool, err error) {
	rows, err := r.poll(ctx, p.repo.Scheduler(), p.id, accepting)

	if err != nil {
		return false, false, err
	}

	for _, nsRows := range rows {
		if len(nsRows) >= int(p.opts.TailPage) {
			full = true
		}
	}

	return len(rows) > 0, full, p.apply(ctx, r, rows)
}

// takeWakeups applies the held wake-up rows and reads the log of the namespaces whose wake-ups
// went past the limit or the jump.
func (p *partitionFollower) takeWakeups(ctx context.Context, r *reader) error {
	rows, read := p.wake.take(accepting)
	observed, jumped := r.observe(rows)

	if err := p.apply(ctx, r, observed); err != nil {
		return err
	}

	read = append(read, jumped...)

	if len(read) == 0 {
		return nil
	}

	_, _, err := p.poll(ctx, r)

	return err
}

// apply hands each namespace its rows, in namespace order, and records the reader's applied
// position for every followed namespace once all of them are projected: every event at or below
// the recorded position was returned by this or an earlier poll, and all of those are in the OLAP
// tables now, except what Apply holds (an event waiting on another's, see FollowerOpts.Hold),
// below which the position stays. An error leaves the positions as they were and restarts the
// reader.
func (p *partitionFollower) apply(ctx context.Context, r *reader, rows map[int64][]repov2.EventRow) error {
	ids := make([]int64, 0, len(rows))

	for id := range rows {
		ids = append(ids, id)
	}

	slices.Sort(ids)

	for _, id := range ids {
		p.mu.Lock()
		ns, ok := p.namespaces[id]
		p.mu.Unlock()

		if !ok {
			// removed since the read: its next follower starts from its checkpoint
			continue
		}

		if err := p.opts.Apply(ctx, ns, rows[id]); err != nil {
			return err
		}
	}

	positions := r.positions()

	p.mu.Lock()
	for id, pos := range positions {
		if _, ok := p.namespaces[id]; !ok {
			continue
		}

		if p.opts.Hold != nil {
			if hold := p.opts.Hold(id); hold > 0 && hold-1 < pos {
				pos = hold - 1
			}
		}

		if pos > p.projected[id] {
			p.projected[id] = pos
		}
	}
	p.mu.Unlock()

	// the batch is committed (Apply returned) before its position is written anywhere
	p.checkpoint(ctx)

	return nil
}

// onWakeup is the subscription handler: the batch's rows, held for the reader's goroutine.
func (p *partitionFollower) onWakeup(msg *msgqueue.Message) error {
	for _, payload := range msg.Payloads {
		var rows []repov2.EventRow

		if err := json.Unmarshal(payload, &rows); err != nil {
			p.l.Error().Err(err).Msg("v2 olap: dropping undecodable wake-up")
			continue
		}

		p.wake.put(rows)
	}

	return nil
}

// set makes the followed namespaces the given ones: the ones no longer followed lose their cursor
// (their row stays, as the position their next follower starts from); new ones get their cursor
// from a fresh start when the reader exists (else the reader's own start lists them, see tail).
// Called from the tick.
func (p *partitionFollower) set(ctx context.Context, namespaces []repov2.Namespace) {
	want := make(map[int64]repov2.Namespace, len(namespaces))

	for _, ns := range namespaces {
		want[ns.ID] = ns
	}

	p.mu.Lock()
	var added []repov2.Namespace

	for id := range p.namespaces {
		if _, ok := want[id]; !ok {
			p.forget(id)
		}
	}

	for id, ns := range want {
		if _, ok := p.namespaces[id]; !ok {
			p.namespaces[id] = ns
			added = append(added, ns)
		}
	}

	rebuilding := p.reader == nil
	p.mu.Unlock()

	if len(added) == 0 || rebuilding {
		return
	}

	snap, err := p.repo.Scheduler().LoadFollowerStart(ctx, p.id)

	if err == nil {
		lowest := snap.Horizon

		for _, ns := range added {
			lowest = min(lowest, start(snap, ns.ID))
		}

		var chunks []int64

		if chunks, err = p.repo.Scheduler().ListRetainedChunks(ctx, p.id, lowest); err == nil {
			p.mu.Lock()
			if r := p.reader; r != nil {
				r.extend(chunks)

				for _, ns := range added {
					if _, ok := p.namespaces[ns.ID]; ok {
						p.add(r, ns, snap)
					}
				}
			}
			p.mu.Unlock()
		}
	}

	if err != nil {
		p.l.Error().Err(err).Int16("partition_id", p.id).Msg("v2 olap: could not read the start of new namespaces")

		// forgotten whole, cursor included (a rebuild meanwhile may have given them one): the
		// next tick adds them again
		p.mu.Lock()
		for _, ns := range added {
			p.forget(ns.ID)
		}
		p.mu.Unlock()

		return
	}

	// back-to-back polls until the new cursors reach their horizon
	p.kickTail()
}

// forget drops a namespace and everything held for it, its cursor included. Under p.mu.
func (p *partitionFollower) forget(tenantNamespaceID int64) {
	delete(p.namespaces, tenantNamespaceID)
	delete(p.projected, tenantNamespaceID)
	delete(p.registered, tenantNamespaceID)
	delete(p.written, tenantNamespaceID)

	if p.reader != nil {
		p.reader.remove(tenantNamespaceID)
	}
}

// positions is what the checkpoint writes for this partition: the projected position of every
// followed namespace that has one, its row inserted first when missing.
func (p *partitionFollower) positions(ctx context.Context) []repov2.NamespacePosition {
	p.mu.Lock()
	type pos struct {
		ns      repov2.Namespace
		applied int64
		reg     bool
	}

	all := make([]pos, 0, len(p.projected))

	for id, applied := range p.projected {
		if applied <= 0 {
			continue
		}

		all = append(all, pos{ns: p.namespaces[id], applied: applied, reg: p.registered[id]})
	}
	p.mu.Unlock()

	// in namespace order: a per-batch checkpoint and the tick's can overlap, and each batch holds
	// its row locks until it commits
	slices.SortFunc(all, func(a, b pos) int { return cmp.Compare(a.ns.ID, b.ns.ID) })

	out := make([]repov2.NamespacePosition, 0, len(all))

	for _, c := range all {
		if !c.reg {
			if err := p.repo.Scheduler().RegisterConsumer(ctx, c.ns, p.processID, sqlcv2.V2ConsumerRoleCONSUMER); err != nil {
				p.l.Error().Err(err).Str("tenant_id", c.ns.TenantID.String()).Str("namespace", c.ns.Namespace).Msg("v2 olap: could not register as the namespace's consumer")
				continue
			}

			p.mu.Lock()
			p.registered[c.ns.ID] = true
			p.mu.Unlock()
		}

		out = append(out, repov2.NamespacePosition{Namespace: c.ns, Applied: c.applied})
	}

	return out
}

// markCheckpointed records that the namespaces' rows hold a position of this process.
func (p *partitionFollower) markCheckpointed(positions []repov2.NamespacePosition) {
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, pos := range positions {
		if _, ok := p.namespaces[pos.Namespace.ID]; ok {
			p.written[pos.Namespace.ID] = true
		}
	}
}

// checkpointed is the followed namespaces whose rows this process has written.
func (p *partitionFollower) checkpointed() []int64 {
	p.mu.Lock()
	defer p.mu.Unlock()

	ids := make([]int64, 0, len(p.written))

	for id := range p.written {
		ids = append(ids, id)
	}

	return ids
}

// forgetRegistrations makes the next checkpoint insert every row again: a peer deleted them while
// this process's heartbeat had lapsed.
func (p *partitionFollower) forgetRegistrations() {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.registered = make(map[int64]bool)
	p.written = make(map[int64]bool)
}
