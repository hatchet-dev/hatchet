package v2

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/trace"

	"github.com/hatchet-dev/hatchet/internal/enumerables"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

// inbound is what the partition manager has handed a namespace loop since the loop last took it:
// the namespace's rows, at most one handing's while the loop is busy, and the latest applied
// position.
type inbound struct {
	rows    []repov2.EventRow
	applied int64
}

// namespaceManager runs the single-threaded scheduling loop of one (tenant, namespace): it applies
// the namespace's events to the in-memory scheduler, from the snapshot it was started with onward,
// and once the partition's reader has confirmed everything up to that snapshot's horizon it decides
// and writes its decisions in fenced passes, for as long as this process owns the partition. From
// the prototype's namespaceManager.
type namespaceManager struct {
	ns repov2.Namespace
	// grant is the claim of the namespace's partition every pass is fenced on
	grant     repov2.Grant
	processID uuid.UUID
	repo      repov2.Repository
	l         *zerolog.Logger
	opts      PoolOpts
	// writer writes the passes of the partition's namespaces together
	writer *passWriter
	// stats counts the loop's own writes, when it has no writer
	stats *writeStats

	sched *scheduler
	// horizon is the snapshot's last_value: no decision before the namespace's applied position
	// has reached it (design 3.3)
	horizon int64
	live    bool

	in *mailbox[inbound]
	// busy is set from a push of rows until the pass that follows them ends: a busy loop is handed
	// no rows, they stay held or in the log, so what waits for a loop is bounded
	busy atomic.Bool
	// turnedAway is set when rows were kept from the loop while it was busy; it calls onIdle once
	// it is idle, to have them handed over
	turnedAway atomic.Bool
	onIdle     func()
	// registered is set once a checkpoint has written the process's PRIMARY consumer row for the
	// namespace; checkpointed is the position it last wrote
	registered   bool
	checkpointed int64
	// applied is the reader's confirmed position as of the last batch this loop has applied: what
	// the checkpoint writes into the consumer row (every event at or below it is in memory)
	applied atomic.Int64
	// quiet: the loop is live with nothing queued, assigned or waiting, so the reader may poll its
	// log on the idle schedule; hasWorkers bounds that schedule by the heartbeat timeout. Both are
	// set by the loop after every batch and pass and read by the partition's input loop.
	quiet      atomic.Bool
	hasWorkers atomic.Bool

	cancel context.CancelFunc
	done   chan struct{}
}

func newNamespaceManager(ns repov2.Namespace, grant repov2.Grant, processID uuid.UUID, repo repov2.Repository, l *zerolog.Logger, opts PoolOpts, writer *passWriter, onIdle func()) *namespaceManager {
	return &namespaceManager{
		writer:    writer,
		ns:        ns,
		grant:     grant,
		processID: processID,
		repo:      repo,
		l:         l,
		opts:      opts,
		sched:     newScheduler(ns.TenantID, ns.Namespace, ns.ID, opts),
		in:        newMailbox[inbound](),
		onIdle:    onIdle,
		done:      make(chan struct{}),
	}
}

// start loads the snapshot's state and runs the loop. Rows queued on the manager before this were
// committed after the snapshot, or are covered by the rows' pointers.
func (m *namespaceManager) start(ctx context.Context, snap *repov2.NamespaceSnapshot, horizon int64) {
	m.sched.load(snap)
	m.horizon = horizon

	ctx, m.cancel = context.WithCancel(ctx)

	go func() {
		defer close(m.done)
		m.run(ctx)
	}()
}

func (m *namespaceManager) stop() {
	m.cancel()
	<-m.done
}

// accepting reports whether the loop takes rows now; when it does not, the loop calls onIdle once
// it is idle. Called from the partition's input loop, the only caller that sets busy.
func (m *namespaceManager) accepting() bool {
	// turnedAway before busy, against the loop's busy before turnedAway: one side sees the other
	m.turnedAway.Store(true)

	if m.busy.Load() {
		return false
	}

	m.turnedAway.Store(false)

	return true
}

// push hands rows and the applied position to the loop without waiting for it: a slow namespace
// must not hold up the partition's other namespaces. Rows are pushed only while it is accepting.
func (m *namespaceManager) push(b inbound) {
	m.in.put(func(waiting *inbound) {
		waiting.rows = append(waiting.rows, b.rows...)
		waiting.applied = max(waiting.applied, b.applied)
	})

	if len(b.rows) > 0 {
		m.busy.Store(true)
	}
}

// idle clears busy once the loop has caught up with what it was handed, and asks for the rows
// kept from it meanwhile.
func (m *namespaceManager) idle() {
	m.busy.Store(false)

	// a push since the take: its rows are waiting, the loop is busy until it takes them
	if len(m.in.ready) > 0 {
		m.busy.Store(true)
		return
	}

	if m.turnedAway.Swap(false) {
		m.onIdle()
	}
}

func (m *namespaceManager) run(ctx context.Context) {
	// time drives the acknowledgement timeouts and the liveness verdicts
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	// a rate limit's window ends, or its pause, between two ticks
	window := time.NewTimer(0)
	<-window.C
	defer window.Stop()

	pass := func() {
		if at := m.pass(ctx); !at.IsZero() {
			window.Reset(time.Until(at))
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-m.in.ready:
			if m.applyInbound() {
				pass()
			}

			m.note()
			m.idle()
		case <-ticker.C:
			if m.live {
				pass()
				m.note()
			}
		case <-window.C:
			if m.live {
				pass()
				m.note()
			}
		}
	}
}

// note publishes what the reader's idle tier asks of the loop: whether it has anything to decide
// on, and whether it has workers.
func (m *namespaceManager) note() {
	m.quiet.Store(m.live && len(m.sched.tasks) == 0 && len(m.sched.unrouted) == 0 && len(m.sched.ready) == 0)
	m.hasWorkers.Store(len(m.sched.workers) > 0)
}

// applyInbound applies what the loop was handed and reports whether a pass is due: the loop has
// just gone live, or it is live and has something new to decide on.
func (m *namespaceManager) applyInbound() bool {
	b := m.in.take()

	for _, row := range b.rows {
		m.sched.apply(row)
	}

	m.sched.prune(b.applied)
	m.applied.Store(b.applied)

	if !m.live && b.applied >= m.horizon {
		m.goLive()
		return true
	}

	return m.live && (len(b.rows) > 0 || len(m.sched.unrouted) > 0)
}

func (m *namespaceManager) goLive() {
	m.live = true
	m.sched.goLive(time.Now())
	m.l.Info().Str("tenant_id", m.ns.TenantID.String()).Str("namespace", m.ns.Namespace).Int64("horizon", m.horizon).Int("tasks", len(m.sched.tasks)).Int("workers", len(m.sched.workers)).Msg("v2 scheduler: namespace live")
}

// pass is one decision cycle (design 3.1): the decisions are made from memory and the instant
// alone, written in one fenced batch of guarded statements, and pushed once it has committed.
// What the write returns are the log's rows of the decisions whose guards held, applied like any
// other row; a decision whose guard did not hold, or whose pass failed, wrote nothing and is
// released for the next pass to decide again. Satisfied entries are routed first: their events
// are committed already.
func (m *namespaceManager) pass(ctx context.Context) time.Time {
	ctx, span := telemetry.NewSpan(ctx, "v2-schedule-namespace")
	defer span.End()

	now := time.Now()
	m.extendWaits(ctx, now)

	d := m.sched.pass(now)

	for processID, msgs := range d.deliveries {
		m.repo.Scheduler().Push(ctx, processID, m.ns.TenantID, msgs)
	}

	m.annotate(span, d)

	if d.Len() == 0 {
		return d.wakeAt
	}

	written, err := m.write(ctx, now, d.Decisions)

	if err != nil {
		if ctx.Err() == nil {
			m.l.Warn().Err(err).Str("tenant_id", m.ns.TenantID.String()).Str("namespace", m.ns.Namespace).Msg("v2 scheduler: pass failed, its decisions are decided again")
		}

		m.sched.releaseUnwritten()

		return d.wakeAt
	}

	telemetry.WithAttributes(span, telemetry.AttributeKV{Key: "v2.written", Value: len(written.Events)})

	// before anything a worker reports on them: a report read first would move the task's pointer
	// past its TASK_ASSIGNED, and the assignment would never be applied
	for _, e := range written.Events {
		m.sched.apply(e)
	}

	m.sched.releaseUnwritten()
	m.warn(written.Events)

	return d.wakeAt
}

// extendWaits reads the waits the horizon has reached since it was last moved. On failure the
// horizon stays where it is and the next pass reads again.
func (m *namespaceManager) extendWaits(ctx context.Context, now time.Time) {
	from, until, due := m.sched.waitsDue(now)

	if !due {
		return
	}

	rows, err := m.repo.Scheduler().ListWaitsDue(ctx, m.ns, from, until)

	if err != nil {
		if ctx.Err() == nil {
			m.l.Warn().Err(err).Str("tenant_id", m.ns.TenantID.String()).Str("namespace", m.ns.Namespace).Msg("v2 scheduler: could not read the waits due")
		}

		return
	}

	waits := enumerables.Map(rows, func(row *sqlcv2.ListWaitsDueRow) waitRow {
		return waitRowOf((*sqlcv2.ListWaitConditionsByNamespaceRow)(row))
	})

	m.sched.extendWaits(waits, until)
}

func (m *namespaceManager) annotate(span trace.Span, d decisions) {
	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "tenant.id", Value: m.ns.TenantID},
		telemetry.AttributeKV{Key: "v2.namespace", Value: m.ns.Namespace},
		telemetry.AttributeKV{Key: "v2.decisions", Value: len(d.Assignments)},
		telemetry.AttributeKV{Key: "v2.requeues", Value: len(d.Requeues)},
		telemetry.AttributeKV{Key: "v2.lost", Value: len(d.Lost)},
		telemetry.AttributeKV{Key: "v2.verdicts", Value: len(d.Verdicts)},
		telemetry.AttributeKV{Key: "v2.cancels", Value: len(d.Cancels)},
	)
}

func (m *namespaceManager) warn(written []repov2.EventRow) {
	for _, e := range written {
		if msg, ok := warnWritten[e.Kind]; ok {
			m.l.Warn().Str("tenant_id", m.ns.TenantID.String()).Str("topic_id", e.TopicID.String()).Msg(msg)
		}
	}
}

// warnWritten are the decisions worth a warning once they are written.
var warnWritten = map[repov2.EventKind]string{
	repov2.EventKindWorkerDown:   "v2 scheduler: worker down",
	repov2.EventKindTaskRequeued: "v2 scheduler: requeued an assignment no worker acknowledged",
}

func (m *namespaceManager) write(ctx context.Context, now time.Time, d repov2.Decisions) (repov2.Written, error) {
	place, err := m.repo.Partitions().Resolve(ctx, m.ns.TenantID, m.ns.Namespace)

	if err != nil {
		return repov2.Written{}, err
	}

	pc := repov2.PassContext{Placement: place, Namespace: m.ns, ProcessID: m.processID, Grant: m.grant, Now: now}
	m.opts.WritePath.Configure(&pc)

	if m.writer == nil {
		start := time.Now()
		written, err := m.repo.Scheduler().WriteDecisions(ctx, pc, d)

		if m.stats != nil {
			m.stats.wrote(1, d.Len(), time.Since(start))
		}

		return written, err
	}

	return m.writer.write(ctx, repov2.PassWrite{Pass: pc, Decisions: d})
}
