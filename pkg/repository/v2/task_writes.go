package v2

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

// The writes to a task's lifecycle, as ops (write.go). Their guards all come from taskRules.

// finalWrite is the rule a final event is checked against: a worker's report applies only while
// the task is with a worker, anything else in whatever status the task is in.
func finalWrite(opts FinalizeTaskOpts) taskWrite {
	if opts.FromWorker {
		return taskReport
	}

	return taskFinalize
}

// finalizeOp writes the task's final event and its projections, and satisfies its waiter's entry
// in the same batch, so there is no state in which the task is final and the entry is not. The
// entry is filled in once the batch has run; delivery says whether the caller delivers it.
func (r *viewController) finalizeOp(ctx context.Context, tenantID uuid.UUID, place Placement, opts FinalizeTaskOpts) (*writeOp, *SatisfiedEntry, error) {
	if _, ok := finalEventKinds[opts.Status]; !ok {
		return nil, nil, fmt.Errorf("no event kind for final status %s", opts.Status)
	}

	// a NUL in the worker's error message is rejected by a text column and would fail the whole
	// batch (v1 strips it too)
	if opts.ErrorMessage != nil && strings.ContainsRune(*opts.ErrorMessage, 0) {
		msg := strings.ReplaceAll(*opts.ErrorMessage, "\x00", "")
		opts.ErrorMessage = &msg
	}

	op := &writeOp{locks: locks{tasks: []uuid.UUID{opts.TaskID}, durables: []uuid.UUID{opts.TaskID}}}

	if opts.Waiter != nil {
		op.locks.durables = append(op.locks.durables, opts.Waiter.TaskID)
	}

	// the task's row before this write
	var was lockedTask

	op.guard = func(s *lockedRows) error {
		if t, ok := s.tasks[opts.TaskID]; ok {
			was = *t
		}

		if err := s.task(opts.TaskID, finalWrite(opts), opts.Attempt); err != nil {
			return err
		}

		delete(s.durables, opts.TaskID)

		return nil
	}

	var (
		satisfied *sqlcv2.UpdateDurableTaskEntrySatisfiedBatchResults
		res       = new(SatisfiedEntry)
	)

	op.queue = func(s *lockedRows, p *Pipeline, w *wakeup) error {
		var err error
		satisfied, err = r.queueFinal(ctx, s, p, w, place, opts, was)

		return err
	}

	op.read = func() error {
		if satisfied == nil {
			return nil
		}

		var err error

		satisfied.QueryRow(func(_ int, row *sqlcv2.UpdateDurableTaskEntrySatisfiedRow, rowErr error) {
			if rowErr != nil {
				err = rowErr
				return
			}

			*res = SatisfiedEntry{
				Waiter:          *opts.Waiter,
				TenantID:        tenantID,
				InvocationCount: row.InvocationCount,
				SatisfiedOrder:  row.LatestSatisfiedOrder,
				Status:          string(opts.Status),
				Payload:         opts.Payload,
				Trace:           telemetry.GetCarrier(ctx),
			}
		})

		return err
	}

	return op, res, nil
}

// queueFinal queues the task's final event and its projections, on rows the batch has locked:
// the task's own (was, before this write), its durable log row, and its waiter's. The start that opts
// carries goes ahead of the final event, unless the task's start is already written. It returns the
// waiter's satisfied update when there is a live waiter.
func (r *viewController) queueFinal(ctx context.Context, s *lockedRows, p *Pipeline, w *wakeup, place Placement, opts FinalizeTaskOpts, was lockedTask) (*sqlcv2.UpdateDurableTaskEntrySatisfiedBatchResults, error) {
	var startedAt *time.Time

	if opts.StartedAt != nil && was.status == sqlcv2.V2RunActiveStatusASSIGNED {
		// the row leaves with this batch, so the start has no projection of its own: the
		// finalized row takes started_at below
		startedAt = opts.StartedAt

		if err := w.append(ctx, r.log, p, opts.TaskID, EventKindTaskStarted, ReportHeader{Attempt: opts.Attempt, At: *startedAt}, nil); err != nil {
			return nil, err
		}
	}

	header := ReportHeader{Attempt: opts.Attempt, At: time.Now(), Reason: "worker_report", Error: opts.ErrorMessage}

	if opts.Waiter != nil {
		header.SatisfiedWaiter = &satisfiedWaiter{Waiter: *opts.Waiter, DeliveredBy: opts.DeliveredBy}
	}

	if err := w.append(ctx, r.log, p, opts.TaskID, finalEventKinds[opts.Status], header, opts.Payload); err != nil {
		return nil, err
	}

	// a key claimed under the STATUS method is released by the final status (v1's
	// ReleaseIdempotencyKeys): while the active row, which holds the key, is still there
	if was.hasIdempotencyKey {
		r.queries.ReleaseIdempotencyKey(ctx, p.DB(), []uuid.UUID{opts.TaskID})
	}

	r.queries.FinalizeTask(ctx, p.GenericDB(), []sqlcv2.FinalizeTaskParams{{
		ID:            opts.TaskID,
		Status:        sqlcv2.V2RunFinalStatus(opts.Status),
		StartedAt:     nullTimestamptz(startedAt),
		ErrorMessage:  nullTextPtr(opts.ErrorMessage),
		EventSequence: place.EventSequence,
		ChunkID:       place.ChunkID,
	}})

	if opts.IsDurable {
		r.queries.DeleteDurableTask(ctx, p.DB(), []uuid.UUID{opts.TaskID})
		r.queries.DeleteWaitConditionsForTask(ctx, p.DB(), []uuid.UUID{opts.TaskID})
	}

	// a waiter that is already final has no log row: nothing is appended to its topic, so its
	// final event stays its last
	if opts.Waiter == nil || !s.hasDurable(opts.Waiter.TaskID) {
		return nil, nil
	}

	// the entry references the task that satisfied it; the body is not copied
	entry := durableEntryHeader{NodeID: opts.Waiter.NodeID, TaskID: opts.TaskID, Status: string(opts.Status), ChunkID: place.ChunkID}

	if err := w.append(ctx, r.log, p, opts.Waiter.TaskID, EventKindDurableEntrySatisfied, entry, nil); err != nil {
		return nil, err
	}

	satisfied := r.queries.UpdateDurableTaskEntrySatisfied(ctx, p.DB(), []sqlcv2.UpdateDurableTaskEntrySatisfiedParams{{
		EventSequence: place.EventSequence,
		ChunkID:       place.ChunkID,
		TaskID:        opts.Waiter.TaskID,
	}})

	r.queries.DeleteWaitCondition(ctx, p.DB(), []sqlcv2.DeleteWaitConditionParams{{
		TaskID:        opts.Waiter.TaskID,
		DurableNodeID: opts.Waiter.NodeID,
		WaitForTaskID: opts.TaskID,
	}})

	return satisfied, nil
}

// delivery is the satisfied entry the caller delivers itself once the op has committed: nil when
// the scheduler routes it, or when the waiter was already final and nothing was satisfied.
func delivery(op *writeOp, entry *SatisfiedEntry, opts FinalizeTaskOpts) *SatisfiedEntry {
	if !op.applied() || opts.DeliveredBy == nil || entry.TaskID == uuid.Nil {
		return nil
	}

	return entry
}

// startOp writes a worker's start report: TASK_STARTED, once, while the task is assigned. A start
// that is reported twice, or carried by a later request after it was written, adds nothing.
func (r *viewController) startOp(ctx context.Context, place Placement, taskID uuid.UUID, attempt *int32, at time.Time) *writeOp {
	op := &writeOp{locks: locks{tasks: []uuid.UUID{taskID}, durables: []uuid.UUID{taskID}}}

	var started bool

	op.guard = func(s *lockedRows) error {
		t, ok := s.tasks[taskID]

		// already started on this attempt
		started = !ok || t.status != sqlcv2.V2RunActiveStatusRUNNING || (attempt != nil && t.attempt != *attempt)

		if !started {
			return nil
		}

		return s.task(taskID, taskStart, attempt)
	}

	op.queue = func(_ *lockedRows, p *Pipeline, w *wakeup) error {
		if !started {
			return nil
		}

		return r.queueTaskStarted(ctx, p, w, place, taskID, attempt, at)
	}

	return op
}

// queueTaskStarted queues TASK_STARTED and its projection; started_at is the time in the event's
// header.
func (r *viewController) queueTaskStarted(ctx context.Context, p *Pipeline, w *wakeup, place Placement, taskID uuid.UUID, attempt *int32, at time.Time) error {
	if err := w.append(ctx, r.log, p, taskID, EventKindTaskStarted, ReportHeader{Attempt: attempt, At: at}, nil); err != nil {
		return err
	}

	r.queries.UpdateActiveTaskStarted(ctx, p.GenericDB(), []sqlcv2.UpdateActiveTaskStartedParams{{
		StartedAt:     pgtype.Timestamptz{Time: at, Valid: true},
		EventSequence: place.EventSequence,
		ChunkID:       place.ChunkID,
		ID:            taskID,
	}})

	return nil
}

// extendLocks is what an op extending a durable task's log locks: its log row, and its active row
// when the op carries the task's start report.
func extendLocks(parent DurableSpawn) locks {
	l := locks{durables: []uuid.UUID{parent.TaskID}}

	if parent.StartedAt != nil {
		l.tasks = []uuid.UUID{parent.TaskID}
	}

	return l
}

// extend checks an op that extends the parent's log at latestNode with entries up to node: the
// current invocation, at the log's end. started reports whether a start report the op carries is
// still to be written (the task has not started yet).
func (s *lockedRows) extend(parent DurableSpawn, latestNode, node int64) (started bool, err error) {
	if parent.StartedAt != nil {
		if err := s.task(parent.TaskID, taskSpawnFromWorker, parent.Attempt); err != nil {
			return false, err
		}
	}

	if err := s.extendLog(parent.TaskID, parent.InvocationCount, latestNode, node); err != nil {
		return false, err
	}

	if parent.StartedAt == nil || s.tasks[parent.TaskID].status != sqlcv2.V2RunActiveStatusASSIGNED {
		return false, nil
	}

	return true, s.task(parent.TaskID, taskStart, parent.Attempt)
}
