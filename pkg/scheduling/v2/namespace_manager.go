package v2

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

// inbound is what the partition manager hands a namespace loop: the namespace's rows of one
// wake-up or one poll, and the namespace's applied position after it.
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
	ns        repov2.Namespace
	processID uuid.UUID
	repo      repov2.Repository
	l         *zerolog.Logger
	opts      PoolOpts

	sched *scheduler
	// horizon is the snapshot's last_value: no decision before the namespace's applied position
	// has reached it (design 3.3)
	horizon int64
	live    bool

	in chan inbound
	// registered is set once the process's OWNER consumer row for the namespace exists
	registered bool
	// applied is the reader's confirmed position as of the last batch this loop has applied: what
	// the checkpoint writes into the consumer row (every event at or below it is in memory)
	applied atomic.Int64

	cancel context.CancelFunc
	done   chan struct{}
}

func newNamespaceManager(ns repov2.Namespace, processID uuid.UUID, repo repov2.Repository, l *zerolog.Logger, opts PoolOpts) *namespaceManager {
	return &namespaceManager{
		ns:        ns,
		processID: processID,
		repo:      repo,
		l:         l,
		opts:      opts,
		sched:     newScheduler(ns.TenantID, ns.Namespace, ns.ID, opts.AckTimeout, opts.HeartbeatTimeout),
		in:        make(chan inbound, 256),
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

// push hands rows (and the applied position) to the loop. It blocks while the loop is behind.
func (m *namespaceManager) push(ctx context.Context, b inbound) {
	select {
	case m.in <- b:
	case <-ctx.Done():
	}
}

func (m *namespaceManager) run(ctx context.Context) {
	// time drives the acknowledgement timeouts and the liveness verdicts
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case b := <-m.in:
			for _, row := range b.rows {
				m.sched.apply(row)
			}

			m.sched.prune(b.applied)
			m.applied.Store(b.applied)

			if !m.live && b.applied >= m.horizon {
				m.live = true
				m.sched.goLive(time.Now())
				m.l.Info().Str("tenant_id", m.ns.TenantID.String()).Str("namespace", m.ns.Namespace).Int64("horizon", m.horizon).Int("tasks", len(m.sched.tasks)).Int("workers", len(m.sched.workers)).Msg("v2 scheduler: namespace live")
				m.pass(ctx)
			} else if m.live && (len(b.rows) > 0 || len(m.sched.unrouted) > 0) {
				m.pass(ctx)
			}
		case <-ticker.C:
			if m.live {
				m.pass(ctx)
			}
		}
	}
}

// pass is one decision cycle (design 3.1): the decisions are made from memory and the instant
// alone, written in one fenced batch of guarded statements, and pushed once it has committed.
// Nothing about the write goes back into memory: a decision whose guard did not hold wrote nothing,
// one that did is read back from the log, and one whose pass failed is given up on when it stays
// pending too long. Satisfied entries are routed first: their events are committed already.
func (m *namespaceManager) pass(ctx context.Context) {
	ctx, span := telemetry.NewSpan(ctx, "v2-schedule-namespace")
	defer span.End()

	now := time.Now()
	d := m.sched.pass(now)

	for processID, msgs := range d.deliveries {
		m.repo.Scheduler().Push(ctx, processID, m.ns.TenantID, msgs)
	}

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "tenant.id", Value: m.ns.TenantID},
		telemetry.AttributeKV{Key: "v2.namespace", Value: m.ns.Namespace},
		telemetry.AttributeKV{Key: "v2.decisions", Value: len(d.Assignments)},
		telemetry.AttributeKV{Key: "v2.requeues", Value: len(d.Requeues)},
		telemetry.AttributeKV{Key: "v2.lost", Value: len(d.Lost)},
		telemetry.AttributeKV{Key: "v2.verdicts", Value: len(d.Verdicts)},
	)

	if d.Len() == 0 {
		return
	}

	written, err := m.write(ctx, now, d.Decisions)

	if err != nil {
		if ctx.Err() == nil {
			m.l.Warn().Err(err).Str("tenant_id", m.ns.TenantID.String()).Str("namespace", m.ns.Namespace).Msg("v2 scheduler: pass failed, its decisions stay pending until they time out")
		}

		return
	}

	telemetry.WithAttributes(span, telemetry.AttributeKV{Key: "v2.written", Value: len(written)})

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

func (m *namespaceManager) write(ctx context.Context, now time.Time, d repov2.Decisions) ([]repov2.EventRow, error) {
	place, err := m.repo.Partitions().Resolve(ctx, m.ns.TenantID, m.ns.Namespace)

	if err != nil {
		return nil, err
	}

	return m.repo.Scheduler().WriteDecisions(ctx, repov2.PassContext{Placement: place, Namespace: m.ns, ProcessID: m.processID, Now: now}, d)
}
