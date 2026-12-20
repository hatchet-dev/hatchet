package v2

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/trace"

	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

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

// start loads the snapshot and runs the loop. Rows queued before it were committed after the
// snapshot, or are covered by the pointers.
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

// accepting reports whether the loop takes rows now; when it does not, it calls onIdle once idle.
// Only the partition's input loop calls it.
func (m *namespaceManager) accepting() bool {
	// turnedAway before busy, against the loop's busy before turnedAway: one side sees the other
	m.turnedAway.Store(true)

	if m.busy.Load() {
		return false
	}

	m.turnedAway.Store(false)

	return true
}

// push hands the loop rows and the applied position without waiting, so a slow namespace does not
// hold up the partition's others.
func (m *namespaceManager) push(b inbound) {
	m.in.put(func(waiting *inbound) {
		waiting.rows = append(waiting.rows, b.rows...)
		waiting.applied = max(waiting.applied, b.applied)
	})

	if len(b.rows) > 0 {
		m.busy.Store(true)
	}
}

// idle clears busy once the loop has caught up, and asks for the rows kept from it meanwhile.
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
	// the ack timeouts and heartbeat verdicts are driven by time alone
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
	m.quiet.Store(m.live && len(m.sched.tasks) == 0 && len(m.sched.unrouted) == 0 && len(m.sched.waits.ready) == 0)
	m.hasWorkers.Store(len(m.sched.workers) > 0)
}

// applyInbound applies what the loop was handed and reports whether a pass is due.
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
	m.log(m.l.Info()).Int64("horizon", m.horizon).Int("tasks", len(m.sched.tasks)).Int("workers", len(m.sched.workers)).Msg("v2 scheduler: namespace live")
}

// log tags an event with the loop's namespace.
func (m *namespaceManager) log(e *zerolog.Event) *zerolog.Event {
	return e.Str("tenant_id", m.ns.TenantID.String()).Str("namespace", m.ns.Namespace)
}

// pass decides, writes the decisions, and applies the events the write returns. It returns when
// the next pass is due, zero for the next tick.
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
			m.log(m.l.Warn()).Err(err).Msg("v2 scheduler: pass failed, its decisions are decided again")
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
			m.log(m.l.Warn()).Str("topic_id", e.TopicID.String()).Msg(msg)
		}
	}
}

func (m *namespaceManager) write(ctx context.Context, now time.Time, d repov2.Decisions) (repov2.Written, error) {
	place, err := m.repo.Partitions().Resolve(ctx, m.ns.TenantID, m.ns.Namespace)

	if err != nil {
		return repov2.Written{}, err
	}

	pc := repov2.PassContext{Placement: place, Namespace: m.ns, ProcessID: m.processID, Grant: m.grant, Now: now}

	if len(d.Assignments) <= splitAssignments {
		return m.writer.write(ctx, repov2.PassWrite{Pass: pc, Decisions: d})
	}

	return m.writeSplit(ctx, pc, d)
}

// writeSplit writes the pass's assignments in chunks of splitAssignments, the other decisions with
// the first, all at once. A pass decides each task once, so the writes touch different rows. A
// chunk that fails, the first included, leaves its decisions unwritten, and the next pass decides
// them again; what the other chunks committed is still applied, or a worker's report on one of
// those assignments would move the task's pointer past a TASK_ASSIGNED never applied.
func (m *namespaceManager) writeSplit(ctx context.Context, pc repov2.PassContext, d repov2.Decisions) (repov2.Written, error) {
	var parts []repov2.Decisions

	for chunk := range slices.Chunk(d.Assignments, splitAssignments) {
		parts = append(parts, repov2.Decisions{Assignments: chunk})
	}

	first := d
	first.Assignments = parts[0].Assignments
	parts[0] = first

	results := make([]repov2.Written, len(parts))
	errs := make([]error, len(parts))

	var wg sync.WaitGroup

	for i, part := range parts {
		wg.Go(func() { results[i], errs[i] = m.writer.write(ctx, repov2.PassWrite{Pass: pc, Decisions: part}) })
	}

	wg.Wait()

	var written repov2.Written
	failed := 0

	for i, r := range results {
		if errs[i] != nil {
			failed++

			if ctx.Err() == nil {
				m.log(m.l.Warn()).Err(errs[i]).Msg("v2 scheduler: a write of the pass failed, its decisions are decided again")
			}

			continue
		}

		written.Events = append(written.Events, r.Events...)
	}

	// nothing was written: the pass failed as a whole
	if failed == len(results) {
		return repov2.Written{}, errs[0]
	}

	slices.SortFunc(written.Events, func(a, b repov2.EventRow) int { return cmp.Compare(a.ID, b.ID) })

	return written, nil
}
