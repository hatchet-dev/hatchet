package v2

import (
	"context"
	"errors"
	"fmt"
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
	// kick asks the partition's reader for a poll now (a refused pass: memory is behind the log)
	kick func()
	// processes is the pool's view of the gRPC processes: every process it has listed, alive or
	// since expired
	processes func() map[uuid.UUID]bool
	// registered is set once the process's OWNER consumer row for the namespace exists
	registered bool
	// applied is the reader's confirmed position as of the last batch this loop has applied: what
	// the checkpoint writes into the consumer row (every event at or below it is in memory)
	applied atomic.Int64

	cancel context.CancelFunc
	done   chan struct{}
}

func newNamespaceManager(ns repov2.Namespace, processID uuid.UUID, repo repov2.Repository, l *zerolog.Logger, opts PoolOpts, kick func(), processes func() map[uuid.UUID]bool) *namespaceManager {
	return &namespaceManager{
		ns:        ns,
		processID: processID,
		repo:      repo,
		l:         l,
		opts:      opts,
		sched:     newScheduler(ns.TenantID, ns.Namespace, ns.ID, opts.AckTimeout, opts.HeartbeatTimeout),
		in:        make(chan inbound, 256),
		kick:      kick,
		processes: processes,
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
			// the rows are the loop's to apply and the reader has moved past them: a failure
			// (a read the finalized check needs) is retried, never skipped
			for m.apply(ctx, b) != nil {
				select {
				case <-ctx.Done():
					return
				case <-time.After(200 * time.Millisecond):
				}
			}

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

// apply replays one batch of the namespace's rows into memory. A TASK_CREATED at or below the
// horizon for a task memory does not hold is either a task whose creation was in flight at the
// snapshot (apply it) or one created and finalized before it (its row is in the finalized view:
// skip it, and with it every later event of its topic).
func (m *namespaceManager) apply(ctx context.Context, b inbound) error {
	var unknown []uuid.UUID

	for _, row := range b.rows {
		if row.Kind == repov2.EventKindTaskCreated && row.ID <= m.horizon {
			if _, ok := m.sched.tasks[row.TopicID]; !ok {
				unknown = append(unknown, row.TopicID)
			}
		}
	}

	var skip map[uuid.UUID]struct{}

	if len(unknown) > 0 {
		finalized, err := m.repo.Scheduler().ListFinalized(ctx, unknown)

		if err != nil {
			if ctx.Err() == nil {
				m.l.Error().Err(err).Str("tenant_id", m.ns.TenantID.String()).Str("namespace", m.ns.Namespace).Msg("v2 scheduler: could not check finalized runs")
			}

			return err
		}

		skip = finalized
	}

	now := time.Now()

	for _, row := range b.rows {
		m.sched.apply(row, now, skip)
	}

	return nil
}

// pass is one decision cycle (design 3.1): the liveness verdicts and the acknowledgement timeouts
// due at this tick, then the assignments, in one fenced batch, then the pushes once it has
// committed. Assignments are taken in memory as they are decided and taken back if the batch is
// refused; everything else is applied to memory once it is written. Satisfied entries to route are
// pushed first: their events are committed already and do not depend on the batch.
func (m *namespaceManager) pass(ctx context.Context) {
	ctx, span := telemetry.NewSpan(ctx, "v2-schedule-namespace")
	defer span.End()

	now := time.Now()
	processes := m.processes()
	verdicts := m.sched.verdicts(now, processes)
	downing := make(map[uuid.UUID]struct{}, len(verdicts))

	for _, v := range verdicts {
		downing[v.WorkerID] = struct{}{}
	}

	lost, requeues, err := m.timeouts(ctx, now, processes)

	if err != nil {
		m.l.Error().Err(err).Str("tenant_id", m.ns.TenantID.String()).Msg("v2 scheduler: could not check acknowledgement timeouts")
		return
	}

	assignments, deliveries := m.sched.decide(now, downing)

	for processID, msgs := range deliveries {
		m.repo.Scheduler().Push(ctx, processID, m.ns.TenantID, msgs)
	}

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "tenant.id", Value: m.ns.TenantID},
		telemetry.AttributeKV{Key: "v2.namespace", Value: m.ns.Namespace},
		telemetry.AttributeKV{Key: "v2.decisions", Value: len(assignments)},
		telemetry.AttributeKV{Key: "v2.requeues", Value: len(requeues)},
		telemetry.AttributeKV{Key: "v2.lost", Value: len(lost)},
		telemetry.AttributeKV{Key: "v2.verdicts", Value: len(verdicts)},
	)

	if len(verdicts)+len(lost)+len(requeues)+len(assignments) > 0 {
		if err := m.write(ctx, now, verdicts, lost, requeues, assignments); err != nil {
			m.sched.undo(assignments)

			var refused *repov2.DecisionError

			if errors.As(err, &refused) && repov2.IsTaskFinal(err) {
				// final in the database: the views have let go of a task memory still holds (its
				// TASK_CREATED was re-read after its end), and no event will say so
				m.sched.drop(refused.TaskID)
			}

			if ctx.Err() == nil {
				m.l.Warn().Err(err).Str("tenant_id", m.ns.TenantID.String()).Str("namespace", m.ns.Namespace).Msg("v2 scheduler: pass refused, re-reading the log")
			}

			// memory is behind the log: read on from the applied position
			m.kick()
		}
	}
}

// write is the pass's one fenced batch and what memory takes from it once it has committed.
func (m *namespaceManager) write(ctx context.Context, now time.Time, verdicts []repov2.WorkerDown, lost []repov2.Assignment, requeues []repov2.Requeue, assignments []repov2.Assignment) error {
	place, err := m.repo.Partitions().Resolve(ctx, m.ns.TenantID, m.ns.Namespace)

	if err != nil {
		return err
	}

	ps := m.repo.Scheduler().NewPass(ctx, place, m.ns, m.processID)

	for _, v := range verdicts {
		if err := ps.WorkerDown(ctx, v); err != nil {
			return err
		}
	}

	for _, l := range lost {
		if err := ps.AssignmentLost(ctx, l); err != nil {
			return err
		}
	}

	for _, q := range requeues {
		if err := ps.Requeue(ctx, q); err != nil {
			return err
		}
	}

	for _, a := range assignments {
		if err := ps.Assign(ctx, a); err != nil {
			return err
		}
	}

	events, err := ps.Commit(ctx)

	if err != nil {
		return err
	}

	// a verdict whose guard found the worker already down wrote nothing and changes nothing
	for _, e := range events {
		if e.Kind == repov2.EventKindWorkerDown {
			for _, v := range verdicts {
				if v.WorkerID == e.TopicID {
					m.sched.workerDown(v.WorkerID, v.ProcessID, e.ID)
					m.l.Warn().Str("tenant_id", m.ns.TenantID.String()).Str("worker_id", v.WorkerID.String()).Str("reason", string(v.Reason)).Msg("v2 scheduler: worker down")
				}
			}
		}
	}

	for _, l := range lost {
		m.sched.lost(l.TaskID, now)
	}

	for _, q := range requeues {
		m.sched.requeue(q.TaskID)
	}

	if len(requeues) > 0 {
		m.l.Warn().Str("tenant_id", m.ns.TenantID.String()).Int("tasks", len(requeues)).Msg("v2 scheduler: requeued assignments no worker acknowledged")
	}

	m.sched.pointers(events)

	return nil
}

// timeouts finds the assignments whose window has passed without any report from the worker and
// says what to write for each. The scheduler does not hear worker reports, so "acknowledged" is
// read from the task's row: the gRPC layer moves it to RUNNING with the first thing the worker
// says about the assignment, and a finished task has no row.
func (m *namespaceManager) timeouts(ctx context.Context, now time.Time, processes map[uuid.UUID]bool) ([]repov2.Assignment, []repov2.Requeue, error) {
	overdue := m.sched.overdue(now)

	if len(overdue) == 0 {
		return nil, nil, nil
	}

	unacked, err := m.repo.Scheduler().ListUnacked(ctx, overdue)

	if err != nil {
		return nil, nil, fmt.Errorf("could not read unacknowledged assignments: %w", err)
	}

	var lost []repov2.Assignment
	var requeues []repov2.Requeue

	for _, id := range overdue {
		attempt, stillAssigned := unacked[id]

		if !stillAssigned || attempt != m.sched.tasks[id].attempt {
			// past ASSIGNED, or on an attempt this loop has not applied yet: the log says
			m.sched.acknowledged(id)
			continue
		}

		l, q := m.sched.timeout(id, now, processes)

		if l != nil {
			lost = append(lost, *l)
		}

		if q != nil {
			requeues = append(requeues, *q)
		}
	}

	return lost, requeues, nil
}
