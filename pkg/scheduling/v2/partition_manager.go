package v2

import (
	"context"
	"encoding/json"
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
	id        int16
	processID uuid.UUID
	repo      repov2.Repository
	pubsub    msgqueue.PubSub
	l         *zerolog.Logger
	opts      PoolOpts
	// processes is the pool's view of the gRPC processes, shared by the loops
	processes func() map[uuid.UUID]bool

	mu    sync.Mutex
	loops map[int64]*namespaceManager // by v2_tenant_namespace.id
	// reader is the partition's reader once its snapshot is taken (ready)
	reader *reader

	// ready is set once the partition's own snapshot is taken: only then can a namespace placed
	// later get a snapshot of its own and a cursor in the reader
	ready atomic.Bool

	wake chan []repov2.EventRow
	kick chan struct{}

	cancel context.CancelFunc
	done   chan struct{}
}

func newPartitionManager(id int16, processID uuid.UUID, repo repov2.Repository, pubsub msgqueue.PubSub, l *zerolog.Logger, opts PoolOpts, processes func() map[uuid.UUID]bool) *partitionManager {
	return &partitionManager{
		id:        id,
		processID: processID,
		repo:      repo,
		pubsub:    pubsub,
		l:         l,
		opts:      opts,
		processes: processes,
		loops:     make(map[int64]*namespaceManager),
		wake:      make(chan []repov2.EventRow, 1024),
		kick:      make(chan struct{}, 1),
		done:      make(chan struct{}),
	}
}

func (p *partitionManager) start(ctx context.Context) {
	ctx, p.cancel = context.WithCancel(ctx)

	go func() {
		defer close(p.done)
		p.run(ctx)
	}()
}

// stop ends the reader, the subscription and the namespace loops, fully, and deletes the process's
// consumer rows on the partition. The caller releases the partition afterwards.
func (p *partitionManager) stop() {
	p.cancel()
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

	snap, err := p.repo.Scheduler().LoadSnapshot(ctx, p.id, namespaces)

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

	r := newReader(p.opts.TailPage, res.Chunks)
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

	p.l.Info().Int16("partition_id", p.id).Int64("horizon", snap.Horizon).Int("namespaces", len(namespaces)).Msg("v2 scheduler: partition claimed, catching up")

	ticker := time.NewTicker(p.opts.TailInterval)
	defer ticker.Stop()

	live := false

	for {
		if !r.allLive() {
			// catch up: back to back polls until every namespace has confirmed every committed
			// event up to its horizon. Wake-ups keep flowing to the namespaces that are live
			if ctx.Err() != nil {
				return ctx.Err()
			}

			select {
			case rows := <-p.wake:
				p.dispatch(ctx, r, r.observe(rows))
			default:
			}

			rows, err := r.poll(ctx, p.repo.Scheduler(), p.id)

			if err != nil {
				return err
			}

			p.dispatch(ctx, r, rows)

			if len(rows) == 0 && !r.allLive() {
				// a horizon waits on a transaction still in flight
				time.Sleep(5 * time.Millisecond)
			}

			continue
		}

		if !live {
			live = true
			p.l.Info().Int16("partition_id", p.id).Msg("v2 scheduler: partition live")
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case rows := <-p.wake:
			p.dispatch(ctx, r, r.observe(rows))
			continue
		case <-ticker.C:
		case <-p.kick:
		}

		// the backstop: whatever the wake-ups did not deliver, and the applied positions
		rows, err := r.poll(ctx, p.repo.Scheduler(), p.id)

		if err != nil {
			return err
		}

		p.dispatch(ctx, r, rows)
	}
}

// onWakeup is the subscription handler: the batch's rows, queued for the input loop. A full
// queue drops the message; the poll reads what it carried.
func (p *partitionManager) onWakeup(msg *msgqueue.Message) error {
	for _, payload := range msg.Payloads {
		var rows []repov2.EventRow

		if err := json.Unmarshal(payload, &rows); err != nil {
			p.l.Error().Err(err).Msg("v2 scheduler: dropping undecodable wake-up")
			continue
		}

		select {
		case p.wake <- rows:
		default:
			p.l.Warn().Int16("partition_id", p.id).Msg("v2 scheduler: wake-up queue full, leaving the rows to the poll")
		}
	}

	return nil
}

// dispatch hands every loop its namespace's rows and its applied position. Rows are already by
// tenant_namespace_id; a namespace with rows but no loop was dropped by the reader. The loop records the
// position once it has applied the batch: the checkpoint never runs ahead of memory.
func (p *partitionManager) dispatch(ctx context.Context, r *reader, rows map[int64][]repov2.EventRow) {
	positions := r.positions()

	p.mu.Lock()
	loops := make([]*namespaceManager, 0, len(p.loops))

	for _, m := range p.loops {
		loops = append(loops, m)
	}
	p.mu.Unlock()

	for _, m := range loops {
		applied, ok := positions[m.ns.ID]

		if !ok {
			// registered, not yet in the reader: its snapshot is being taken
			continue
		}

		m.push(ctx, inbound{rows: rows[m.ns.ID], applied: applied})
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

		m := newNamespaceManager(ns, p.processID, p.repo, p.l, p.opts, p.kickTail, p.processes)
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
// OWNER rows are inserted once the lock is released.
func (p *partitionManager) startLoops(ctx context.Context, r *reader, loops []*namespaceManager, snap *repov2.PartitionSnapshot) {
	p.mu.Lock()
	started := make([]*namespaceManager, 0, len(loops))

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
		started = append(started, m)

		p.l.Info().Str("tenant_id", m.ns.TenantID.String()).Str("namespace", m.ns.Namespace).Int16("partition_id", p.id).Int64("start", start).Int64("horizon", snap.Horizon).Msg("v2 scheduler: started namespace loop")
	}
	p.mu.Unlock()

	for _, m := range started {
		p.registerConsumer(ctx, m)
	}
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

	snap, err := p.repo.Scheduler().LoadSnapshot(ctx, p.id, added)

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

// registerConsumer inserts the process's OWNER row for the loop's namespace; a failure is retried
// at the checkpoint, which needs the row.
func (p *partitionManager) registerConsumer(ctx context.Context, m *namespaceManager) {
	if err := p.repo.Scheduler().RegisterConsumer(ctx, m.ns, p.processID); err != nil {
		p.l.Error().Err(err).Str("tenant_id", m.ns.TenantID.String()).Str("namespace", m.ns.Namespace).Msg("v2 scheduler: could not register as the namespace's consumer")
		return
	}

	m.registered = true
}

// checkpoint writes each namespace's applied position into the process's OWNER row for it (design
// 3.3): the namespace's own position, not a partition-wide one.
func (p *partitionManager) checkpoint(ctx context.Context) error {
	p.mu.Lock()
	loops := make([]*namespaceManager, 0, len(p.loops))

	for _, m := range p.loops {
		loops = append(loops, m)
	}
	p.mu.Unlock()

	positions := make([]repov2.NamespacePosition, 0, len(loops))

	for _, m := range loops {
		applied := m.applied.Load()

		if applied <= 0 {
			continue
		}

		if !m.registered {
			p.registerConsumer(ctx, m)
		}

		if m.registered {
			positions = append(positions, repov2.NamespacePosition{Namespace: m.ns, Applied: applied})
		}
	}

	if len(positions) == 0 {
		return nil
	}

	return p.repo.Scheduler().Checkpoint(ctx, positions, p.processID)
}
