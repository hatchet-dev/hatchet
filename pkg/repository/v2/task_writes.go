package v2

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

// The writes to a task's lifecycle, as ops (write.go). A worker's report, the API and the
// scheduler's pass all build them here, and their guards all come from taskRules.

// finalWrite is the rule a final event is checked against: a worker's report applies only while
// the task is with a worker, anything else in whatever status the task is in.
func finalWrite(opts FinalizeTaskOpts) taskWrite {
	if opts.FromWorker {
		return taskReport
	}

	return taskFinalize
}

// reportWorker is the worker a final event must come from: a worker's report that names its worker.
func reportWorker(opts FinalizeTaskOpts) *uuid.UUID {
	if !opts.FromWorker {
		return nil
	}

	return opts.WorkerID
}

// finalizeOp writes the task's final event and its projections, and satisfies its waiter's entry
// in the same batch, so there is no state in which the task is final and the entry is not. The
// entry is filled in once the batch has run; delivery says whether the caller delivers it.
func (r *viewController) finalizeOp(ctx context.Context, tenantID uuid.UUID, place Placement, opts FinalizeTaskOpts) (*writeOp, *SatisfiedEntry, error) {
	opts, err := finalOpts(opts)

	if err != nil {
		return nil, nil, err
	}

	op := &writeOp{locks: locks{tasks: []uuid.UUID{opts.TaskID}, durables: []uuid.UUID{opts.TaskID}}}

	if opts.Waiter != nil {
		op.locks.durables = append(op.locks.durables, opts.Waiter.TaskID)

		if opts.Waiter.DAG {
			// a step's end writes its run's row (MarkDAGRunStepEnded)
			op.locks.tasks = append(op.locks.tasks, opts.Waiter.TaskID)
		}
	}

	// the carried start, unless the task's start is already written
	var started bool

	op.guard = func(s *lockedRows) error {
		t, ok := s.tasks[opts.TaskID]
		started = opts.StartedAt != nil && ok && t.status == sqlcv2.V2RunActiveStatusASSIGNED

		if err := s.assignedTo(opts.TaskID, reportWorker(opts)); err != nil {
			return err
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
		satisfied, err = r.queueFinal(ctx, s, p, w, place, opts, started)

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

// finalOpts checks the final status and strips what a text column would reject.
func finalOpts(opts FinalizeTaskOpts) (FinalizeTaskOpts, error) {
	if _, ok := finalEventKinds[opts.Status]; !ok {
		return opts, fmt.Errorf("no event kind for final status %s", opts.Status)
	}

	// a NUL in the worker's error message is rejected by a text column and would fail the whole
	// batch (v1 strips it too since #5774)
	if opts.ErrorMessage != nil && strings.ContainsRune(*opts.ErrorMessage, 0) {
		msg := strings.ReplaceAll(*opts.ErrorMessage, "\x00", "")
		opts.ErrorMessage = &msg
	}

	return opts, nil
}

// finalizeStandaloneOp is finalizeOp for a standalone task: one that is not durable and that
// nothing waits on, so its final status touches no row but its own and one statement checks and
// writes it (FinalizeTaskGuarded).
func (r *viewController) finalizeStandaloneOp(ctx context.Context, place Placement, opts FinalizeTaskOpts) (*writeOp, error) {
	opts, err := finalOpts(opts)

	if err != nil {
		return nil, err
	}

	op := &writeOp{locks: locks{tasks: []uuid.UUID{opts.TaskID}}}

	var (
		final, started *AppendedEvent
		rows           []*sqlcv2.FinalizeTaskGuardedRow
	)

	op.queue = func(_ *lockedRows, p *Pipeline, w *wakeup) error {
		kind := finalEventKinds[opts.Status]
		header := ReportHeader{Attempt: opts.Attempt, At: time.Now(), Reason: cmp.Or(opts.Reason, "worker_report"), Error: opts.ErrorMessage, StepErrors: opts.StepErrors}
		payload, err := Frame(header, opts.Payload)

		if err != nil {
			return err
		}

		params := sqlcv2.FinalizeTaskGuardedParams{
			ID:                opts.TaskID,
			TenantID:          w.tenantID,
			FromWorker:        opts.FromWorker,
			Attempt:           nullInt4(opts.Attempt),
			WorkerID:          reportWorker(opts),
			StartedKind:       int16(EventKindTaskStarted),
			Kind:              int16(kind),
			Payload:           payload,
			TenantNamespaceID: place.TenantNamespaceID,
			Status:            sqlcv2.V2RunFinalStatus(opts.Status),
			StartedAt:         nullTimestamptz(opts.StartedAt),
			ErrorMessage:      nullTextPtr(opts.ErrorMessage),
			ChunkID:           place.ChunkID,
		}

		if opts.StartedAt != nil {
			if params.StartedPayload, err = Frame(ReportHeader{Attempt: opts.Attempt, At: *opts.StartedAt}, nil); err != nil {
				return err
			}

			started = newAppendedEvent(place, opts.TaskID, EventKindTaskStarted, params.StartedPayload)
		}

		final = newAppendedEvent(place, opts.TaskID, kind, payload)

		p.takeTransactionID()
		res := r.queries.FinalizeTaskGuarded(ctx, p.GenericChunk(place.ChunkID), []sqlcv2.FinalizeTaskGuardedParams{params})

		// the statement's one result is read with the first event, the other looks its own up in it
		var (
			read    bool
			readErr error
		)

		for _, e := range []*AppendedEvent{started, final} {
			if e == nil {
				continue
			}

			e.guarded = func(e *AppendedEvent) (bool, error) {
				if !read {
					read = true
					readErr = readMany(res.Query, func(row *sqlcv2.FinalizeTaskGuardedRow) { rows = append(rows, row) })
				}

				for _, row := range rows {
					if row.EventID != 0 && EventKind(row.EventKind) == e.Kind {
						e.ID, e.InsertedAt = row.EventID, row.InsertedAt.Time
						return true, readErr
					}
				}

				return false, readErr
			}

			w.events = append(w.events, e)
		}

		return nil
	}

	op.read = func() error {
		if final.missing {
			op.events = nil
			var found *lockedTask

			if len(rows) > 0 {
				found = &lockedTask{status: rows[0].Status, attempt: rows[0].Attempt, worker: rows[0].WorkerID}
			}

			op.err = refusal(opts.TaskID, finalWrite(opts), opts.Attempt, reportWorker(opts), found)

			return nil
		}

		op.events = slices.DeleteFunc(op.events, func(e *AppendedEvent) bool { return e.missing })

		return nil
	}

	return op, nil
}

// refusal is a guard in SQL's verdict, as the guard in Go (taskRules) would give it on the row the
// statement found (nil: none).
func refusal(id uuid.UUID, write taskWrite, attempt *int32, worker *uuid.UUID, found *lockedTask) error {
	s := &lockedRows{tasks: map[uuid.UUID]*lockedTask{}}

	if found != nil {
		s.tasks[id] = found
	}

	if err := s.assignedTo(id, worker); err != nil {
		return err
	}

	if err := s.task(id, write, attempt); err != nil {
		return err
	}

	return refused(codeTaskNotActive, "task %s was not written", id)
}

// queueFinal queues the task's final event and its projections, on rows the batch has locked:
// the task's own, its durable log row, and its waiter's. started writes the carried start ahead of
// the final event. It returns the waiter's satisfied update when there is a live waiter.
func (r *viewController) queueFinal(ctx context.Context, s *lockedRows, p *Pipeline, w *wakeup, place Placement, opts FinalizeTaskOpts, started bool) (*sqlcv2.UpdateDurableTaskEntrySatisfiedBatchResults, error) {
	kind, ok := finalEventKinds[opts.Status]

	if !ok {
		return nil, fmt.Errorf("no event kind for final status %s", opts.Status)
	}

	if started {
		// the row leaves with this batch, so the start has no projection of its own: the
		// finalized row takes started_at below
		if err := w.append(ctx, r.log, p, opts.TaskID, EventKindTaskStarted, ReportHeader{Attempt: opts.Attempt, At: *opts.StartedAt}, nil); err != nil {
			return nil, err
		}
	}

	header := ReportHeader{Attempt: opts.Attempt, At: time.Now(), Reason: cmp.Or(opts.Reason, "worker_report"), Error: opts.ErrorMessage, StepErrors: opts.StepErrors}

	// a waiter that is already final has no log row, and its entry no order
	var order int64

	if opts.Waiter != nil {
		order = s.nextSatisfiedOrder(opts.Waiter.TaskID)
		header.SatisfiedWaiter = &SatisfiedWaiter{Waiter: *opts.Waiter, DeliveredBy: opts.DeliveredBy, Order: order}
	}

	if err := w.append(ctx, r.log, p, opts.TaskID, kind, header, opts.Payload); err != nil {
		return nil, err
	}

	// a key claimed under the STATUS method is released by the final status (v1's
	// ReleaseIdempotencyKeys): while the active row, which holds the key, is still there
	r.queries.ReleaseIdempotencyKey(ctx, p.GenericDB(), []uuid.UUID{opts.TaskID})

	var startedAt *time.Time

	if started {
		startedAt = opts.StartedAt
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

	if opts.Waiter == nil {
		return nil, nil
	}

	if opts.Waiter.DAG {
		r.queries.MarkDAGRunStepEnded(ctx, p.DB(), []sqlcv2.MarkDAGRunStepEndedParams{{ID: opts.Waiter.TaskID, At: pgtype.Timestamptz{Time: time.Now(), Valid: true}}})
	}

	// a waiter that is already final has no log row: nothing is appended to its topic, so its
	// final event stays its last
	if !s.hasDurable(opts.Waiter.TaskID) {
		return nil, nil
	}

	entry := DurableEntryHeader{NodeID: opts.Waiter.NodeID, Order: order, TaskID: opts.TaskID, Status: string(opts.Status), ChunkID: place.ChunkID, DAG: opts.Waiter.DAG}

	var body []byte

	if opts.Waiter.DAG {
		// a DAG run is moved on from its own topic alone: the step's output and error go with it
		entry.Error = opts.ErrorMessage
		body = opts.Payload
	}

	if err := w.append(ctx, r.log, p, opts.Waiter.TaskID, EventKindDurableEntrySatisfied, entry, body); err != nil {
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
	if !op.applied() || opts.DeliveredBy == nil || entry == nil || entry.TaskID == uuid.Nil {
		return nil
	}

	return entry
}

// retryOp ends a failed attempt with TASK_REQUEUED: the task is queued again on its next attempt,
// held back until retryAt when it has one. Only the attempt that failed can retry the task.
func (r *viewController) retryOp(ctx context.Context, place Placement, opts FinalizeTaskOpts, attempt int32, retryAt *time.Time) *writeOp {
	if opts.ErrorMessage != nil && strings.ContainsRune(*opts.ErrorMessage, 0) {
		msg := strings.ReplaceAll(*opts.ErrorMessage, "\x00", "")
		opts.ErrorMessage = &msg
	}

	op := &writeOp{locks: locks{tasks: []uuid.UUID{opts.TaskID}}}

	var started bool

	op.guard = func(s *lockedRows) error {
		t, ok := s.tasks[opts.TaskID]
		started = opts.StartedAt != nil && ok && t.status == sqlcv2.V2RunActiveStatusASSIGNED

		if err := s.assignedTo(opts.TaskID, reportWorker(opts)); err != nil {
			return err
		}

		return s.task(opts.TaskID, taskRetry, &attempt)
	}

	op.queue = func(_ *lockedRows, p *Pipeline, w *wakeup) error {
		if started {
			if err := w.append(ctx, r.log, p, opts.TaskID, EventKindTaskStarted, ReportHeader{Attempt: &attempt, At: *opts.StartedAt}, nil); err != nil {
				return err
			}

			r.queries.UpdateActiveTaskStarted(ctx, p.GenericDB(), []sqlcv2.UpdateActiveTaskStartedParams{{
				StartedAt:     pgtype.Timestamptz{Time: *opts.StartedAt, Valid: true},
				EventSequence: place.EventSequence,
				ChunkID:       place.ChunkID,
				ID:            opts.TaskID,
			}})
		}

		header := TaskRequeuedHeader{AbandonedAttempt: attempt, Reason: RequeueRetry, At: time.Now(), RetryAt: retryAt, Error: opts.ErrorMessage, Requested: opts.RetryAfter != nil}

		if err := w.append(ctx, r.log, p, opts.TaskID, EventKindTaskRequeued, header, nil); err != nil {
			return err
		}

		r.queries.UpdateActiveTaskRetried(ctx, p.DB(), []sqlcv2.UpdateActiveTaskRetriedParams{{
			RetryAfter:    nullTimestamptz(retryAt),
			EventSequence: place.EventSequence,
			ChunkID:       place.ChunkID,
			ID:            opts.TaskID,
		}})

		return nil
	}

	return op
}

// failOp is FailTask's op: a retry while the task has one left and retryable, else the final
// FAILED. The retry state is read ahead of the batch; the attempt the op is guarded on is what
// keeps a stale read from applying.
func (r *viewController) failOp(ctx context.Context, tenantID uuid.UUID, place Placement, opts FinalizeTaskOpts, attempt int32, retryable bool) (*writeOp, *SatisfiedEntry, bool, error) {
	if retryable {
		retryAt, ok, err := r.retryDue(ctx, tenantID, opts.TaskID, opts.RetryAfter)

		if err != nil {
			return nil, nil, false, err
		}

		if ok {
			return r.retryOp(ctx, place, opts, attempt, retryAt), nil, true, nil
		}
	}

	op, entry, err := r.finalizeOp(ctx, tenantID, place, opts)

	return op, entry, false, err
}

// startOp writes a worker's start report: TASK_STARTED, once, while the task is assigned, checked
// and written by one statement (StartTaskGuarded). A start that is reported twice, or carried by a later request
// after it was written, adds nothing.
func (r *viewController) startOp(ctx context.Context, place Placement, taskID uuid.UUID, attempt *int32, worker *uuid.UUID, at time.Time) *writeOp {
	op := &writeOp{locks: locks{tasks: []uuid.UUID{taskID}, dagSteps: []uuid.UUID{taskID}}}

	var (
		event *AppendedEvent
		row   *sqlcv2.StartTaskGuardedRow
	)

	op.queue = func(_ *lockedRows, p *Pipeline, w *wakeup) error {
		payload, err := Frame(ReportHeader{Attempt: attempt, At: at}, nil)

		if err != nil {
			return err
		}

		p.takeTransactionID()

		event = newAppendedEvent(place, taskID, EventKindTaskStarted, payload)
		res := r.queries.StartTaskGuarded(ctx, p.GenericChunk(place.ChunkID), []sqlcv2.StartTaskGuardedParams{{
			ID:                taskID,
			TenantID:          w.tenantID,
			Attempt:           nullInt4(attempt),
			WorkerID:          worker,
			TenantNamespaceID: place.TenantNamespaceID,
			Kind:              int16(EventKindTaskStarted),
			Payload:           payload,
			StartedAt:         pgtype.Timestamptz{Time: at, Valid: true},
			ChunkID:           place.ChunkID,
		}})
		event.guarded = func(e *AppendedEvent) (bool, error) {
			err := readMany(res.Query, func(r *sqlcv2.StartTaskGuardedRow) { row = r })

			if row == nil || row.EventID == 0 {
				return false, err
			}

			e.ID, e.InsertedAt = row.EventID, row.InsertedAt.Time

			return true, err
		}
		w.events = append(w.events, event)

		return nil
	}

	op.read = func() error {
		if !event.missing {
			return nil
		}

		op.events = nil

		if row != nil && row.Status == sqlcv2.V2RunActiveStatusRUNNING && (attempt == nil || row.Attempt == *attempt) && (worker == nil || (row.WorkerID != nil && *row.WorkerID == *worker)) {
			// already started on this attempt, by this worker
			return nil
		}

		var found *lockedTask

		if row != nil {
			found = &lockedTask{status: row.Status, attempt: row.Attempt, worker: row.WorkerID}
		}

		op.err = refusal(taskID, taskStart, attempt, worker, found)

		return nil
	}

	return op
}

// queueTaskStarted queues TASK_STARTED and its projections; started_at is the time in the event's
// header, and the task's DAG run takes it as its first step's start.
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

	r.queries.MarkDAGRunStepStarted(ctx, p.GenericDB(), []sqlcv2.MarkDAGRunStepStartedParams{{
		StartedAt: pgtype.Timestamptz{Time: at, Valid: true},
		ID:        taskID,
	}})

	return nil
}

// refreshTimeoutOp moves the deadline of the task's running attempt on by increment; timeoutAt is
// the new deadline once the batch has run, nil when the attempt has none.
func (r *viewController) refreshTimeoutOp(ctx context.Context, place Placement, taskID uuid.UUID, attempt int32, increment time.Duration) (*writeOp, **time.Time) {
	op := &writeOp{locks: locks{tasks: []uuid.UUID{taskID}}}
	timeoutAt := new(*time.Time)

	op.guard = func(s *lockedRows) error {
		return s.task(taskID, taskRefreshTimeout, &attempt)
	}

	var res *sqlcv2.UpdateActiveTaskTimeoutRefreshedBatchResults

	op.queue = func(_ *lockedRows, p *Pipeline, w *wakeup) error {
		if err := w.append(ctx, r.log, p, taskID, EventKindTaskTimeoutRefreshed, TimeoutRefreshedHeader{Attempt: attempt, Increment: increment, At: time.Now()}, nil); err != nil {
			return err
		}

		res = r.queries.UpdateActiveTaskTimeoutRefreshed(ctx, p.DB(), []sqlcv2.UpdateActiveTaskTimeoutRefreshedParams{{
			IncrementSeconds: increment.Seconds(),
			EventSequence:    place.EventSequence,
			ChunkID:          place.ChunkID,
			ID:               taskID,
		}})

		return nil
	}

	op.read = func() error {
		var err error

		res.QueryRow(func(_ int, at pgtype.Timestamptz, rowErr error) {
			if rowErr != nil && !errors.Is(rowErr, pgx.ErrNoRows) {
				err = rowErr
				return
			}

			*timeoutAt = timestamptzPtr(at)
		})

		return err
	}

	return op, timeoutAt
}

// extendLocks is what an op extending a durable task's log locks: its log row, and its active row
// when the op carries the task's start report.
func extendLocks(parent DurableSpawn) locks {
	l := locks{durables: []uuid.UUID{parent.TaskID}}

	if parent.StartedAt != nil {
		l.tasks = []uuid.UUID{parent.TaskID}
		l.dagSteps = []uuid.UUID{parent.TaskID}
	}

	return l
}

// extend checks an op that extends the parent's log at latestNode with entries up to node: the
// current invocation, at the log's end. started reports whether a start report the op carries is
// still to be written (the task has not started yet).
func (s *lockedRows) extend(parent DurableSpawn, latestNode, node int64) (started bool, err error) {
	if parent.StartedAt != nil {
		// a worker's held start applies to a task with a worker; a DAG run's is the operator's
		write := taskSpawnFromWorker

		if parent.DAG {
			write = taskSpawnFrom
		}

		if err := s.task(parent.TaskID, write, parent.Attempt); err != nil {
			return false, err
		}
	}

	if err := s.durable(parent.TaskID, durableExtend, parent.InvocationCount, latestNode, node); err != nil {
		return false, err
	}

	if parent.StartedAt != nil {
		if t := s.tasks[parent.TaskID]; t.status == sqlcv2.V2RunActiveStatusASSIGNED {
			t.status = sqlcv2.V2RunActiveStatusRUNNING
			return true, nil
		}
	}

	return false, nil
}

// queueEntry queues a DURABLE_ENTRY_CREATED on the parent's log, after its start when started.
func (r *viewController) queueEntry(ctx context.Context, p *Pipeline, w *wakeup, place Placement, parent DurableSpawn, latestNode int64, entry DurableEntryHeader, started bool) error {
	if started {
		if err := r.queueTaskStarted(ctx, p, w, place, parent.TaskID, parent.Attempt, *parent.StartedAt); err != nil {
			return err
		}
	}

	if err := w.append(ctx, r.log, p, parent.TaskID, EventKindDurableEntryCreated, entry, nil); err != nil {
		return err
	}

	r.queries.UpdateDurableTaskEntryCreated(ctx, p.DB(), []sqlcv2.UpdateDurableTaskEntryCreatedParams{{
		NodeID:        max(entry.NodeID, latestNode),
		EventSequence: place.EventSequence,
		ChunkID:       place.ChunkID,
		TaskID:        parent.TaskID,
	}})

	return nil
}
