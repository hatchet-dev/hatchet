package v2

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

func (d Decisions) Len() int {
	return len(d.Verdicts) + len(d.Lost) + len(d.Requeues) + len(d.Waits) + len(d.Matches) + len(d.Assignments) + len(d.Cancels) + len(d.Fails)
}

// WriteDecisions writes a pass as one write (write.go), fenced on the partition's claim. Each
// decision is an op guarded by the state it was made for: a stale one writes nothing and the rest
// of the pass goes on, and the scheduler learns what was written, like everything else, from the
// log. Once the write has committed, the dispatchers are told about what it wrote. An error is the
// pass's own (the fence, the connection), and then none of its decisions was written.
func (r *schedulerRepository) WriteDecisions(ctx context.Context, pc PassContext, d Decisions) (Written, error) {
	written, err := r.WriteDecisionsMany(ctx, []PassWrite{{Pass: pc, Decisions: d}})

	if err != nil {
		return Written{}, err
	}

	return written[0], nil
}

// WriteDecisionsMany writes the passes of several namespaces of one partition as one write,
// fenced once on the partition's claim (they must share it), and returns what each pass wrote, in
// order. Each pass's decisions are guarded as WriteDecisions guards them; an error is the write's
// own, and then no pass wrote anything.
func (r *schedulerRepository) WriteDecisionsMany(ctx context.Context, writes []PassWrite) ([]Written, error) {
	if len(writes) == 0 {
		return nil, nil
	}

	written, err := r.writeDecisionsMany(ctx, writes)

	// the chunk table an assignment read its task's input from is gone (06-offload.md: the exporter
	// drops a chunk after the hot retention whether or not a live run points at it), so the write's
	// transaction aborted and nothing was written. Learn which of the assignments' chunks are gone
	// and write the passes again: those assignments' messages carry no input, and the dispatcher
	// reads it from the object store.
	if err != nil && isMissingTable(err) {
		var assignments []Assignment

		for _, pw := range writes {
			// the assignments and the resends of assignments in doubt both read their task's input
			assignments = slices.Concat(assignments, pw.Decisions.Assignments, pw.Decisions.Lost)
		}

		learned, learnErr := r.learnDroppedChunks(ctx, writes[0].Pass.Placement.ChunkID, assignments)

		if learnErr != nil {
			return nil, fmt.Errorf("%w (and the chunk states could not be read: %v)", err, learnErr)
		}

		if learned == 0 {
			return nil, err
		}

		r.l.Warn().Int("chunks", learned).Str("namespace", writes[0].Pass.Namespace.Namespace).Int("passes", len(writes)).Msg("v2 scheduler: a pass read a dropped chunk; writing it again without the inline input")

		written, err = r.writeDecisionsMany(ctx, writes)
	}

	return written, err
}

// writeDecisionsMany builds the passes' ops, writes them and sends what was written.
func (r *schedulerRepository) writeDecisionsMany(ctx context.Context, writes []PassWrite) ([]Written, error) {
	first := writes[0].Pass
	passes := make([]*pass, len(writes))
	groups := make([]*writeGroup, len(writes))

	for i, pw := range writes {
		if pw.Pass.Grant != first.Grant || pw.Pass.ProcessID != first.ProcessID {
			return nil, errors.New("the passes of one write must share their partition's claim")
		}

		ps, ops, err := r.passOps(ctx, pw.Pass, pw.Decisions)

		if err != nil {
			return nil, err
		}

		passes[i] = ps
		groups[i] = &writeGroup{tenantID: pw.Pass.Namespace.TenantID, place: pw.Pass.Placement, ops: ops}
	}

	fence := &writeFence{grant: first.Grant, processID: first.ProcessID}

	if err := r.views.writeGroups(ctx, fence, groups); err != nil {
		return nil, err
	}

	written := make([]Written, len(writes))

	for i, ps := range passes {
		for _, op := range groups[i].ops {
			if op.applied() {
				written[i].Events = append(written[i].Events, op.rows()...)
			}
		}

		for _, send := range ps.sends {
			send()
		}

		for processID, msgs := range ps.messages {
			r.push(ctx, processID, ps.Namespace.TenantID, msgs)
		}
	}

	return written, nil
}

// passOps builds the ops of one pass's decisions.
func (r *schedulerRepository) passOps(ctx context.Context, pc PassContext, d Decisions) (*pass, []*writeOp, error) {
	ps := &pass{PassContext: pc, r: r, vc: r.views, messages: make(map[uuid.UUID][]*DispatchMessage)}

	var ops []*writeOp

	for _, v := range d.Verdicts {
		ops = append(ops, ps.workerDown(ctx, v))
	}

	for _, a := range d.Lost {
		ops = append(ops, ps.assignmentLostGuarded(ctx, a))
	}

	for _, q := range d.Requeues {
		ops = append(ops, ps.requeue(ctx, q))
	}

	for _, ws := range d.Waits {
		op, err := ps.satisfyWait(ctx, ws)

		if err != nil {
			return nil, nil, err
		}

		ops = append(ops, op)
	}

	for _, wm := range d.Matches {
		ops = append(ops, ps.matchWait(ctx, wm))
	}

	// the assignments that consume no rate limit go in one statement
	var guarded []Assignment

	for _, a := range d.Assignments {
		if len(a.RateLimits) == 0 {
			guarded = append(guarded, a)
		} else {
			ops = append(ops, ps.assign(ctx, a))
		}
	}

	// a task may appear once per statement: a repeat goes in a later statement, which finds the
	// task assigned by the earlier one and writes nothing
	for len(guarded) > 0 {
		var round, repeats []Assignment
		seen := make(map[uuid.UUID]bool, len(guarded))

		for _, a := range guarded {
			if seen[a.TaskID] {
				repeats = append(repeats, a)
			} else {
				seen[a.TaskID] = true
				round = append(round, a)
			}
		}

		ops = append(ops, ps.assignAllGuarded(ctx, round))
		guarded = repeats
	}

	for _, c := range d.Cancels {
		op, err := ps.cancel(ctx, c)

		if err != nil {
			return nil, nil, err
		}

		ops = append(ops, op)
	}

	for _, f := range d.Fails {
		op, err := ps.fail(ctx, f)

		if err != nil {
			return nil, nil, err
		}

		ops = append(ops, op)
	}

	return ps, ops, nil
}

func (ps *pass) push(processID uuid.UUID, msg *DispatchMessage) {
	ps.messages[processID] = append(ps.messages[processID], msg)
}

// ifApplied runs f once the write has committed, if op was applied.
func (ps *pass) ifApplied(op *writeOp, f func()) {
	ps.sends = append(ps.sends, func() {
		if op.applied() {
			f()
		}
	})
}

func (ps *pass) assign(ctx context.Context, a Assignment) *writeOp {
	header := ps.assignedHeader(a)
	timeoutAt := header.TimeoutAt

	op := &writeOp{locks: locks{tasks: []uuid.UUID{a.TaskID}}, quiet: true}

	if a.IsDurable {
		op.locks.durables = []uuid.UUID{a.TaskID}
	}

	op.guard = func(s *lockedRows) error {
		// a durable task is assigned with its log row: an invocation starts on it
		if a.IsDurable && !s.hasDurable(a.TaskID) {
			return refused(codeTaskNotActive, "durable task %s has no log", a.TaskID)
		}

		if err := s.task(a.TaskID, taskAssign, &a.Attempt); err != nil {
			return err
		}

		if a.IsDurable {
			return s.durable(a.TaskID, durableInvoke, 0, 0, 0)
		}

		return nil
	}

	var build *dispatchRead

	op.queue = func(_ *lockedRows, p *Pipeline, w *wakeup) error {
		err := w.append(ctx, ps.vc.log, p, a.TaskID, EventKindTaskAssigned, header, nil)

		if err != nil {
			return err
		}

		ps.r.queries.UpdateActiveTaskAssigned(ctx, p.DB(), []sqlcv2.UpdateActiveTaskAssignedParams{{
			WorkerID:      a.WorkerID,
			TimeoutAt:     nullTimestamptz(timeoutAt),
			EventSequence: ps.Placement.EventSequence,
			ChunkID:       ps.Placement.ChunkID,
			ID:            a.TaskID,
		}})

		if a.IsDurable {
			ps.r.queries.UpdateDurableTaskInvocationStarted(ctx, p.DB(), []sqlcv2.UpdateDurableTaskInvocationStartedParams{{
				EventSequence: ps.Placement.EventSequence,
				ChunkID:       ps.Placement.ChunkID,
				TaskID:        a.TaskID,
			}})
		}

		// the units the assignment consumes, counted against the window the scheduler admitted it in
		for _, u := range a.RateLimits {
			ps.r.queries.ProjectAdmission(ctx, p.DB(), []sqlcv2.ProjectAdmissionParams{{
				WindowStart:   pgtype.Timestamptz{Time: u.WindowStart, Valid: true},
				Units:         u.Units,
				EventSequence: ps.Placement.EventSequence,
				ChunkID:       ps.Placement.ChunkID,
				TenantID:      ps.Namespace.TenantID,
				Namespace:     ps.Namespace.Namespace,
				Key:           u.Key,
			}})
		}

		build = ps.queueDispatch(ctx, p, a)

		return nil
	}

	op.read = ps.readDispatch(a, &build)

	return op
}

func (ps *pass) requeue(ctx context.Context, q Requeue) *writeOp {
	op := &writeOp{locks: locks{tasks: []uuid.UUID{q.TaskID}}, quiet: true}

	// an unacknowledged assignment is given up on only while no worker has reported on it; a dead
	// worker's, whatever it reported
	write := taskRequeueUnacked

	if q.Reason == RequeueWorkerDown {
		write = taskRequeueWorkerDown
	}

	if q.Reason == RequeueEvicted {
		write = taskRestore
	}

	op.guard = func(s *lockedRows) error {
		return s.task(q.TaskID, write, &q.Attempt)
	}

	op.queue = func(_ *lockedRows, p *Pipeline, w *wakeup) error {
		if q.Reason == RequeueEvicted {
			return ps.vc.queueRestored(ctx, p, w, ps.Placement, q, ps.Now)
		}

		header := TaskRequeuedHeader{AbandonedAttempt: q.Attempt, Reason: q.Reason, At: ps.Now}

		if err := w.append(ctx, ps.vc.log, p, q.TaskID, EventKindTaskRequeued, header, nil); err != nil {
			return err
		}

		ps.r.queries.UpdateActiveTaskRequeued(ctx, p.DB(), []sqlcv2.UpdateActiveTaskRequeuedParams{{
			EventSequence: ps.Placement.EventSequence,
			ChunkID:       ps.Placement.ChunkID,
			ID:            q.TaskID,
		}})

		return nil
	}

	return op
}

// workerDown writes the verdict, which holds only while the worker is still UP on the process.
func (ps *pass) workerDown(ctx context.Context, v WorkerDown) *writeOp {
	header := WorkerHeader{At: ps.Now, ProcessID: &v.ProcessID, Reason: v.Reason}

	if !v.LastHeartbeatAt.IsZero() {
		header.LastHeartbeatAt = &v.LastHeartbeatAt
	}

	op := ps.vc.workerDownOp(ctx, ps.Placement, v.WorkerID, header)
	op.quiet = true

	// the dispatcher holding the stream closes it, unless the stream is newer than the verdict
	ps.ifApplied(op, func() {
		ps.push(v.ProcessID, &DispatchMessage{
			Kind:              DispatchMessageWorkerDown,
			TenantID:          ps.Namespace.TenantID,
			Namespace:         ps.Namespace.Namespace,
			TenantNamespaceID: ps.Placement.TenantNamespaceID,
			WorkerID:          v.WorkerID,
			At:                &ps.Now,
		})
	})

	return op
}

// cancel finalizes the task CANCELLED, as a worker's report would, on the attempt it was decided
// on. A worker running it is told once the write has committed.
func (ps *pass) cancel(ctx context.Context, c Cancel) (*writeOp, error) {
	op, _, err := ps.vc.finalizeOp(ctx, ps.Namespace.TenantID, ps.Placement, FinalizeTaskOpts{
		TaskID:    c.TaskID,
		Status:    TaskFinalStatusCancelled,
		IsDurable: c.IsDurable,
		Waiter:    c.Waiter,
		Attempt:   &c.Attempt,
		Reason:    c.Reason,
	})

	if err != nil {
		return nil, err
	}

	ps.stop(op, c.TaskID, c.WorkerID, c.ProcessID, c.Attempt)

	return op, nil
}

// fail fails the assignment as a worker's failure would: retried while the task has a retry left
// and the failure is retryable, else finalized FAILED. Guarded on its attempt: one the worker has
// reported on since is refused.
func (ps *pass) fail(ctx context.Context, f Fail) (*writeOp, error) {
	msg := f.Message
	attempt := f.Attempt

	op, _, _, err := ps.vc.failOp(ctx, ps.Namespace.TenantID, ps.Placement, FinalizeTaskOpts{
		TaskID:       f.TaskID,
		Status:       TaskFinalStatusFailed,
		Payload:      []byte(msg),
		ErrorMessage: &msg,
		IsDurable:    f.IsDurable,
		Waiter:       f.Waiter,
		Attempt:      &attempt,
		Reason:       f.Reason,
	}, attempt, f.Retryable)

	if err != nil {
		return nil, err
	}

	ps.stop(op, f.TaskID, f.WorkerID, f.ProcessID, attempt)

	return op, nil
}

// stop tells the worker running the task, if any, to stop it once op has committed.
func (ps *pass) stop(op *writeOp, taskID, workerID, processID uuid.UUID, attempt int32) {
	if processID == uuid.Nil {
		return
	}

	ps.ifApplied(op, func() {
		ps.push(processID, &DispatchMessage{
			Kind:              DispatchMessageCancel,
			TenantID:          ps.Namespace.TenantID,
			Namespace:         ps.Namespace.Namespace,
			TenantNamespaceID: ps.Placement.TenantNamespaceID,
			TaskID:            taskID,
			WorkerID:          workerID,
			Attempt:           attempt,
		})
	})
}

// queueDispatch queues the read that builds the assignment's dispatch message: the row as the
// statements before it left it, and the input from the chunk that holds the task's TASK_CREATED
// event, read by its key (tenant_namespace_id, task id, created_event_id). A chunk without a
// Postgres copy is not read: the message carries no input and the dispatcher reads it from the
// object store (06-offload.md).
func (ps *pass) queueDispatch(ctx context.Context, p *Pipeline, a Assignment) *dispatchRead {
	if ps.r.chunkDropped(a.CreatedChunkID) {
		return &dispatchRead{withoutInput: ps.r.queries.BuildDispatchMessageWithoutInput(ctx, p.GenericDB(), []uuid.UUID{a.TaskID})}
	}

	return &dispatchRead{withInput: ps.r.queries.BuildDispatchMessage(ctx, p.GenericChunk(a.CreatedChunkID), []sqlcv2.BuildDispatchMessageParams{{TenantNamespaceID: ps.Placement.TenantNamespaceID, MaxInlineInput: MaxInlineInput, TaskID: a.TaskID}})}
}

// dispatchRead is the queued read of one assignment's dispatch message: the row with the task's
// input, or without it when the chunk holding the input has no Postgres copy.
type dispatchRead struct {
	withInput    *sqlcv2.BuildDispatchMessageBatchResults
	withoutInput *sqlcv2.BuildDispatchMessageWithoutInputBatchResults
}

// queryRow reads the one row of the read: the row as the batch left it, the framed TASK_CREATED
// payload when it was read (nil otherwise), and a durable task's position.
func (d *dispatchRead) queryRow(f func(task, input []byte, invocation pgtype.Int4, latestNode, latestSatisfiedOrder pgtype.Int8, err error)) {
	if d.withoutInput != nil {
		d.withoutInput.QueryRow(func(_ int, row *sqlcv2.BuildDispatchMessageWithoutInputRow, err error) {
			if err != nil {
				f(nil, nil, pgtype.Int4{}, pgtype.Int8{}, pgtype.Int8{}, err)
				return
			}

			f(row.Task, nil, row.InvocationCount, row.LatestNodeID, row.LatestSatisfiedOrder, nil)
		})

		return
	}

	d.withInput.QueryRow(func(_ int, row *sqlcv2.BuildDispatchMessageRow, err error) {
		if err != nil {
			f(nil, nil, pgtype.Int4{}, pgtype.Int8{}, pgtype.Int8{}, err)
			return
		}

		f(row.Task, row.Input, row.InvocationCount, row.LatestNodeID, row.LatestSatisfiedOrder, nil)
	})
}

// readDispatch reads the message queueDispatch built, for sending once the write has committed.
func (ps *pass) readDispatch(a Assignment, build **dispatchRead) func() error {
	return ps.readDispatchIf(a, build, nil)
}

// readDispatchIf is readDispatch for an op whose statements may have written nothing: the result is
// read, as results are read in queue order, and the message kept only if keep reports so.
func (ps *pass) readDispatchIf(a Assignment, build **dispatchRead, keep func() bool) func() error {
	return func() error {
		var err error

		(*build).queryRow(func(task, input []byte, invocation pgtype.Int4, latestNode, latestSatisfiedOrder pgtype.Int8, rowErr error) {
			if keep != nil && !keep() {
				return
			}

			if rowErr != nil {
				err = rowErr
				return
			}

			var msg *DispatchMessage

			if msg, err = ps.assignMessage(a, task, input, invocation, latestNode, latestSatisfiedOrder); err == nil {
				ps.sends = append(ps.sends, func() { ps.push(a.ProcessID, msg) })
			}
		})

		return err
	}
}

// assignMessage is the dispatch message of an assignment: the row as the batch left it, the framed
// TASK_CREATED payload when it was read (nil otherwise), and a durable task's position.
func (ps *pass) assignMessage(a Assignment, task, input []byte, invocation pgtype.Int4, latestNode, latestSatisfiedOrder pgtype.Int8) (*DispatchMessage, error) {
	msg := &DispatchMessage{
		Kind:              DispatchMessageAssign,
		Trace:             a.Trace,
		TenantID:          ps.Namespace.TenantID,
		Namespace:         ps.Namespace.Namespace,
		TenantNamespaceID: ps.Placement.TenantNamespaceID,
		TaskID:            a.TaskID,
		WorkerID:          a.WorkerID,
		IsDurable:         a.IsDurable,
		CreatedChunkID:    a.CreatedChunkID,
		CreatedEventID:    a.CreatedEventID,
		Attempt:           a.Attempt,
		Waiter:            a.Waiter,
		Task:              &AssignedRow{},
	}

	if err := json.Unmarshal(task, msg.Task); err != nil {
		return nil, err
	}

	if input != nil {
		body, err := BodyOf(input)

		if err != nil {
			return nil, err
		}

		encoded := base64.StdEncoding.EncodeToString(body)
		msg.Input = &encoded
	}

	if invocation.Valid {
		msg.InvocationCount = &invocation.Int32
		msg.LatestNodeID = &latestNode.Int64
		msg.LatestSatisfiedOrder = &latestSatisfiedOrder.Int64
	}

	return msg, nil
}

// nonNil: the header's lists are written as [] when empty, never null.
func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}

	return s
}

// assignedHeader is the TASK_ASSIGNED of a new assignment; its deadline runs from the pass's instant.
func (ps *pass) assignedHeader(a Assignment) TaskAssignedHeader {
	h := TaskAssignedHeader{
		WorkerID:        a.WorkerID,
		ProcessID:       a.ProcessID,
		Attempt:         a.Attempt,
		At:              ps.Now,
		InvocationCount: a.InvocationCount,
		ConcurrencyHeld: nonNil(a.ConcurrencyHeld),
		RateLimits:      nonNil(a.RateLimits),
	}

	if a.ExecutionTimeout > 0 {
		at := ps.Now.Add(a.ExecutionTimeout)
		h.TimeoutAt = &at
	}

	return h
}

// assignAllGuarded is assign for a write sent in one round trip: every
// assignment goes in one statement (AssignTasksGuarded) that guards itself against the rows the
// write locked earlier in the batch, so no guard runs in Go and the pass is planned and executed
// once. An assignment whose guard did not hold appends nothing, sends nothing and is left out of
// what the pass wrote.
func (ps *pass) assignAllGuarded(ctx context.Context, as []Assignment) *writeOp {
	op := &writeOp{quiet: true}

	for _, a := range as {
		op.locks.tasks = append(op.locks.tasks, a.TaskID)

		if a.IsDurable {
			op.locks.durables = append(op.locks.durables, a.TaskID)
		}
	}

	events := make([]*AppendedEvent, len(as))
	builds := make([]*dispatchRead, len(as))

	op.queue = func(_ *lockedRows, p *Pipeline, w *wakeup) error {
		params := sqlcv2.AssignTasksGuardedParams{
			TenantID:          ps.Namespace.TenantID,
			TenantNamespaceID: ps.Placement.TenantNamespaceID,
			Kind:              int16(EventKindTaskAssigned),
			ChunkID:           ps.Placement.ChunkID,
		}

		for i, a := range as {
			header := ps.assignedHeader(a)
			payload, err := Frame(header, nil)

			if err != nil {
				return err
			}

			params.Ids = append(params.Ids, a.TaskID)
			params.Attempts = append(params.Attempts, a.Attempt)
			params.IsDurables = append(params.IsDurables, a.IsDurable)
			params.WorkerIds = append(params.WorkerIds, a.WorkerID)
			params.TimeoutAts = append(params.TimeoutAts, nullTimestamptz(header.TimeoutAt))
			params.Payloads = append(params.Payloads, payload)
			events[i] = newAppendedEvent(ps.Placement, a.TaskID, EventKindTaskAssigned, payload)
		}

		p.takeTransactionID()
		res := ps.r.queries.AssignTasksGuarded(ctx, p.GenericChunk(ps.Placement.ChunkID), []sqlcv2.AssignTasksGuardedParams{params})

		// the statement's one result is read with the first event, the rest look theirs up in it
		var written map[uuid.UUID]*sqlcv2.AssignTasksGuardedRow

		for _, e := range events {
			e.guarded = func(e *AppendedEvent) (bool, error) {
				var err error

				if written == nil {
					written = make(map[uuid.UUID]*sqlcv2.AssignTasksGuardedRow, len(events))
					err = readMany(res.Query, func(row *sqlcv2.AssignTasksGuardedRow) { written[row.TopicID] = row })
				}

				row, ok := written[e.TopicID]

				if ok {
					e.ID, e.InsertedAt = row.ID, row.InsertedAt.Time
				}

				return ok, err
			}
		}

		w.events = append(w.events, events...)

		for i, a := range as {
			builds[i] = ps.queueDispatch(ctx, p, a)
		}

		return nil
	}

	op.read = func() error {
		var err error

		for i, a := range as {
			e := events[i]
			err = firstErr(err, ps.readDispatchIf(a, &builds[i], func() bool { return !e.missing })())
		}

		// what the pass wrote is what it applies, in id order
		op.events = slices.DeleteFunc(op.events, func(e *AppendedEvent) bool { return e.missing })
		slices.SortFunc(op.events, func(a, b *AppendedEvent) int { return cmp.Compare(a.ID, b.ID) })

		return err
	}

	return op
}

// assignmentLostGuarded records that the delivery of the assignment is in doubt, and pushes it once
// more. The statement guards itself in SQL, so the write can go in one round trip (assignAllGuarded).
func (ps *pass) assignmentLostGuarded(ctx context.Context, a Assignment) *writeOp {
	op := &writeOp{locks: locks{tasks: []uuid.UUID{a.TaskID}}, quiet: true}

	var (
		event *AppendedEvent
		build *dispatchRead
	)

	op.queue = func(_ *lockedRows, p *Pipeline, w *wakeup) error {
		payload, err := Frame(AssignmentLostHeader{Attempt: a.Attempt, WorkerID: a.WorkerID, ProcessID: a.ProcessID, At: ps.Now}, nil)

		if err != nil {
			return err
		}

		p.takeTransactionID()

		event = newAppendedEvent(ps.Placement, a.TaskID, EventKindTaskAssignmentLost, payload)
		res := ps.r.queries.AssignmentLostGuarded(ctx, p.Chunk(ps.Placement.ChunkID), []sqlcv2.AssignmentLostGuardedParams{{
			ChunkID:           ps.Placement.ChunkID,
			ID:                a.TaskID,
			TenantID:          ps.Namespace.TenantID,
			Attempt:           a.Attempt,
			TenantNamespaceID: ps.Placement.TenantNamespaceID,
			Kind:              int16(EventKindTaskAssignmentLost),
			Payload:           payload,
		}})
		event.guarded = func(e *AppendedEvent) (found bool, err error) {
			err = readMany(res.Query, func(row *sqlcv2.AssignmentLostGuardedRow) {
				e.ID, e.InsertedAt, found = row.ID, row.InsertedAt.Time, true
			})

			return found, err
		}
		w.events = append(w.events, event)

		build = ps.queueDispatch(ctx, p, a)

		return nil
	}

	dispatch := ps.readDispatchIf(a, &build, func() bool { return !event.missing })

	op.read = func() error {
		err := dispatch()

		if event.missing {
			op.err = refused(codeTaskNotActive, "task %s is no longer assigned on attempt %d", a.TaskID, a.Attempt)
		}

		return err
	}

	return op
}
