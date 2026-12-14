package v2

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// MaxInlineInput is the largest task input that rides in the assignment message; a larger one is
// read from the log by the dispatcher.
const MaxInlineInput = 4096

// Assignment is one scheduling decision: the task goes to the worker, through the process that
// holds the worker's stream.
type Assignment struct {
	TaskID    uuid.UUID
	WorkerID  uuid.UUID
	ProcessID uuid.UUID
	// Attempt is the attempt the task is on; Bump is one when this assignment moves it on by one
	// more (the first assignment of a task found QUEUED in a snapshot, see AssignTaskGuarded)
	Attempt   int32
	Bump      int32
	IsDurable bool
	// InvocationCount is the invocation this assignment starts (durable tasks)
	InvocationCount int32
	// the task's TASK_CREATED event, which holds its input
	CreatedChunkID int64
	CreatedEventID int64
	Waiter         *Waiter
	Trace          map[string]string
	// the concurrency slots the assignment holds and the rate-limit units it consumes
	ConcurrencyHeld []HeldSlot
	RateLimits      []AdmittedUnits
	// ExecutionTimeout is how long the assignment may run, zero for no limit
	ExecutionTimeout time.Duration
}

// Fail fails an assignment as a worker's failure would: one that ran past its execution deadline,
// retried while the task has a retry left, or one whose worker died once the task had used up its
// reassignments, not retried. A worker running it is told to stop.
type Fail struct {
	Assignment
	Message   string
	Reason    string
	Retryable bool
}

// Cancel is the scheduler cancelling a task its concurrency strategy turned away: the task is
// finalized CANCELLED on the attempt it was decided on, and a worker running it is told to stop.
type Cancel struct {
	TaskID    uuid.UUID
	Attempt   int32
	IsDurable bool
	Waiter    *Waiter
	Reason    string
	// WorkerID and ProcessID are set when the task is assigned
	WorkerID  uuid.UUID
	ProcessID uuid.UUID
}

// Requeue gives up on a task's assignment: the attempt it abandons and why.
type Requeue struct {
	TaskID  uuid.UUID
	Attempt int32
	Reason  RequeueReason
}

// WorkerDown is the scheduler's liveness verdict on a worker UP on the process.
type WorkerDown struct {
	WorkerID  uuid.UUID
	ProcessID uuid.UUID
	Reason    WorkerDownReason
	// LastHeartbeatAt is set for a heartbeat_timeout verdict
	LastHeartbeatAt time.Time
}

// WaitSatisfied is the scheduler satisfying a durable task's wait on sleeps and user events: Result
// is the body of its DURABLE_ENTRY_SATISFIED, what the worker gets.
type WaitSatisfied struct {
	TaskID uuid.UUID
	NodeID int64
	Result []byte
	// Events are the user events that satisfied conditions, whose payloads the result gets
	Events []WaitEvent
}

// WaitEvent is a user event that satisfied a wait's condition.
type WaitEvent struct {
	Action          string
	ReadableDataKey string
	ChunkID         int64
	TopicID         uuid.UUID
	EventID         int64
}

// Decisions is one pass of a namespace's scheduler, in the order it is written.
type Decisions struct {
	Verdicts    []WorkerDown
	Lost        []Assignment
	Requeues    []Requeue
	Waits       []WaitSatisfied
	Assignments []Assignment
	Cancels     []Cancel
	Fails       []Fail
}

func (d Decisions) Len() int {
	return len(d.Verdicts) + len(d.Lost) + len(d.Requeues) + len(d.Waits) + len(d.Assignments) + len(d.Cancels) + len(d.Fails)
}

// onlyAssigns: a pass that only assigns commits without waiting for its WAL flush (design 3.4: the
// worker's first report flushes it; lost in a crash before that, the task is QUEUED again and
// reassigned under a new attempt). One that requeues, marks a delivery lost or downs a worker
// waits for the flush.
func (d Decisions) onlyAssigns() bool {
	return d.Len()-len(d.Cancels)-len(d.Fails) == len(d.Assignments)
}

// PassContext is where and for whom a pass writes. Now is the instant its decisions were made for:
// the `at` of every event it appends, so the deadlines the scheduler derives from those events do
// not depend on when the pass ran.
type PassContext struct {
	Placement Placement
	Namespace Namespace
	// ProcessID and Grant are the partition's owner and its claim, which the pass is fenced on
	ProcessID uuid.UUID
	Grant     Grant
	Now       time.Time
}

// Written is what a pass wrote: the events of the decisions written in its batch and the
// cancels, and the tasks whose decision committed in a transaction of its own,
// whose events are read back from the log.
type Written struct {
	Events    []EventRow
	Committed []uuid.UUID
}

// WriteDecisions writes a pass (design 3.1) as one batch: the ownership assertion, then one guarded
// statement per decision that locks the task or worker, appends the decision's event and projects it
// only while the resource is still in the state the decision was made for. A stale decision writes
// nothing and the rest of the pass goes on: the scheduler is never refused, and learns what was
// written, like everything else, from the log. Once the batch has committed, the dispatchers are
// told about what it wrote. An error is the pass's own (the fence, the connection), and then none of
// its decisions was written.
func (r *schedulerRepository) WriteDecisions(ctx context.Context, pc PassContext, d Decisions) (Written, error) {
	events, err := r.buildPass(ctx, pc, d).commit(ctx)

	// the chunk table an assignment read its task's input from is gone (06-offload.md: the exporter
	// drops a chunk after the hot retention whether or not a live run points at it), so the batch's
	// transaction aborted and nothing was written. Learn which of the assignments' chunks are gone
	// and write the pass again: those assignments' messages carry no input, and the dispatcher reads
	// it from the object store.
	if err != nil && isMissingTable(err) {
		// the assignments and the resends of assignments in doubt both read their task's input
		learned, learnErr := r.learnDroppedChunks(ctx, pc.Placement.ChunkID, slices.Concat(d.Assignments, d.Lost))

		if learnErr != nil {
			return Written{}, fmt.Errorf("%w (and the chunk states could not be read: %v)", err, learnErr)
		}

		if learned == 0 {
			return Written{}, err
		}

		r.l.Warn().Int("chunks", learned).Str("namespace", pc.Namespace.Namespace).Msg("v2 scheduler: a pass read a dropped chunk; writing it again without the inline input")

		events, err = r.buildPass(ctx, pc, d).commit(ctx)
	}

	if err != nil {
		return Written{}, err
	}

	events = append(events, r.cancel(ctx, pc, d.Cancels)...)

	return Written{Events: events, Committed: r.fail(ctx, pc, d.Fails)}, nil
}

// buildPass queues the pass's statements: the fence, then the decisions in order.
func (r *schedulerRepository) buildPass(ctx context.Context, pc PassContext, d Decisions) *pass {
	ps := &pass{PassContext: pc, r: r, p: NewPipeline(), messages: make(map[uuid.UUID][]*DispatchMessage)}
	ps.then(r.queueFence(ctx, ps.p, pc.Grant, pc.ProcessID))

	for _, v := range d.Verdicts {
		ps.workerDown(ctx, v)
	}

	for _, a := range d.Lost {
		ps.assignmentLost(ctx, a)
	}

	for _, q := range d.Requeues {
		ps.requeue(ctx, q)
	}

	for _, ws := range d.Waits {
		ps.satisfyWait(ctx, ws)
	}

	for _, a := range d.Assignments {
		ps.assign(ctx, a)
	}

	if d.onlyAssigns() {
		// local to the batch's implicit transaction, and read at commit: its place does not matter
		async := r.queries.SetSynchronousCommit(ctx, ps.p.DB(), []string{"off"})
		ps.then(func() error { return execResult(async.Exec) })
	}

	// the cancels and failures follow the batch (WriteDecisions), so a pass refused by the fence
	// writes none of them
	return ps
}

// fail fails each assignment on its own, guarded on its attempt: one the worker has reported on
// since is refused and the rest go on. It returns the tasks it failed or retried, whose events reach
// the scheduler through the log.
func (r *schedulerRepository) fail(ctx context.Context, pc PassContext, fails []Fail) []uuid.UUID {
	var failed []uuid.UUID

	for _, t := range fails {
		msg := t.Message
		attempt := t.Attempt

		_, _, err := r.views.FailTask(ctx, pc.Namespace.TenantID, pc.Namespace.Namespace, FinalizeTaskOpts{
			TaskID:       t.TaskID,
			Status:       TaskFinalStatusFailed,
			Payload:      []byte(msg),
			ErrorMessage: &msg,
			IsDurable:    t.IsDurable,
			Waiter:       t.Waiter,
			Attempt:      &attempt,
			Reason:       t.Reason,
		}, attempt, t.Retryable)

		if err != nil {
			if !IsTaskNotActive(err) {
				r.l.Error().Err(err).Str("task_id", t.TaskID.String()).Str("reason", t.Reason).Msg("v2 scheduler: could not fail task")
			}

			continue
		}

		failed = append(failed, t.TaskID)

		if t.ProcessID == uuid.Nil {
			continue
		}

		r.push(ctx, t.ProcessID, pc.Namespace.TenantID, []*DispatchMessage{{
			Kind:              DispatchMessageCancel,
			TenantID:          pc.Namespace.TenantID,
			Namespace:         pc.Namespace.Namespace,
			TenantNamespaceID: pc.Placement.TenantNamespaceID,
			TaskID:            t.TaskID,
			WorkerID:          t.WorkerID,
			Attempt:           attempt,
		}})
	}

	return failed
}

// cancel finalizes each task on its own, as a worker's report would: a task that is no longer
// active on the attempt is refused and the rest go on. A worker running a cancelled task is told
// once its event has committed.
func (r *schedulerRepository) cancel(ctx context.Context, pc PassContext, cancels []Cancel) []EventRow {
	vc := r.views

	var events []EventRow

	for _, c := range cancels {
		_, rows, err := vc.finalize(ctx, pc.Namespace.TenantID, pc.Placement, FinalizeTaskOpts{
			TaskID:    c.TaskID,
			Status:    TaskFinalStatusCancelled,
			IsDurable: c.IsDurable,
			Waiter:    c.Waiter,
			Attempt:   &c.Attempt,
			Reason:    c.Reason,
		})

		if err != nil {
			if !IsTaskNotActive(err) {
				r.l.Error().Err(err).Str("task_id", c.TaskID.String()).Msg("v2 scheduler: could not cancel task")
			}

			continue
		}

		events = append(events, rows...)

		if c.ProcessID != uuid.Nil {
			r.push(ctx, c.ProcessID, pc.Namespace.TenantID, []*DispatchMessage{{
				Kind:              DispatchMessageCancel,
				TenantID:          pc.Namespace.TenantID,
				Namespace:         pc.Namespace.Namespace,
				TenantNamespaceID: pc.Placement.TenantNamespaceID,
				TaskID:            c.TaskID,
				WorkerID:          c.WorkerID,
				Attempt:           c.Attempt,
			}})
		}
	}

	return events
}

// pass is one batch being built by WriteDecisions.
type pass struct {
	PassContext
	r *schedulerRepository
	p *Pipeline
	// reads consume the batch's results in the order their statements were queued
	reads    []func() error
	events   []EventRow
	messages map[uuid.UUID][]*DispatchMessage
	// err is the first decision that could not be queued
	err error
}

func (ps *pass) then(read func() error) {
	ps.reads = append(ps.reads, read)
}

// ifApplied queues f for once the batch is read, to run only if the decision's guard held.
func (ps *pass) ifApplied(applied *bool, f func() error) {
	ps.then(func() error {
		if !*applied {
			return nil
		}

		return f()
	})
}

func (ps *pass) push(processID uuid.UUID, msg *DispatchMessage) {
	ps.messages[processID] = append(ps.messages[processID], msg)
}

// event is a decision's event, framed, before its statement appends it.
type event struct {
	topic   uuid.UUID
	kind    EventKind
	payload []byte
}

func (ps *pass) event(topic uuid.UUID, kind EventKind, header any) (event, bool) {
	payload, err := Frame(header, nil)

	if err != nil {
		ps.err = cmp.Or(ps.err, err)
		return event{}, false
	}

	return event{topic: topic, kind: kind, payload: payload}, true
}

// appendedRow is what every guarded statement returns: the event it appended.
type appendedRow struct {
	ID         int64
	InsertedAt pgtype.Timestamptz
}

// guardedRow is the row type sqlc generates for each guarded statement. They are all appendedRow
// under another name, and convert to it.
type guardedRow interface {
	sqlcv2.AssignTaskGuardedRow | sqlcv2.RequeueTaskGuardedRow | sqlcv2.MarkAssignmentLostGuardedRow | sqlcv2.DeactivateWorkerGuardedRow | sqlcv2.SatisfyWaitGuardedRow
}

// guard queues the read of a guarded statement: the event it appended, or no row when the guard
// did not hold and nothing was written. The returned flag says which once the batch is read.
func guard[R guardedRow](ps *pass, ev event, queryRow func(func(int, *R, error))) *bool {
	applied := new(bool)

	ps.then(func() error {
		var err error

		queryRow(func(_ int, row *R, rowErr error) {
			switch {
			case errors.Is(rowErr, pgx.ErrNoRows):
			case rowErr != nil:
				err = rowErr
			default:
				*applied = true
				ps.events = append(ps.events, ps.appended(ev, appendedRow(*row)))
			}
		})

		return err
	})

	return applied
}

func (ps *pass) appended(ev event, row appendedRow) EventRow {
	header, _ := HeaderOf(ev.payload)

	return EventRow{
		ID:                row.ID,
		TenantNamespaceID: ps.Placement.TenantNamespaceID,
		TopicID:           ev.topic,
		Kind:              ev.kind,
		InsertedAt:        row.InsertedAt.Time,
		Header:            header,
		ChunkID:           ps.Placement.ChunkID,
	}
}

func (ps *pass) assign(ctx context.Context, a Assignment) {
	var timeoutAt *time.Time

	if a.ExecutionTimeout > 0 {
		at := ps.Now.Add(a.ExecutionTimeout)
		timeoutAt = &at
	}

	ev, ok := ps.event(a.TaskID, EventKindTaskAssigned, TaskAssignedHeader{
		WorkerID:        a.WorkerID,
		ProcessID:       a.ProcessID,
		Attempt:         a.Attempt + a.Bump,
		At:              ps.Now,
		InvocationCount: a.InvocationCount,
		TimeoutAt:       timeoutAt,
		ConcurrencyHeld: nonNil(a.ConcurrencyHeld),
		RateLimits:      nonNil(a.RateLimits),
	})

	if !ok {
		return
	}

	res := ps.r.queries.AssignTaskGuarded(ctx, ps.p.Chunk(ps.Placement.ChunkID), []sqlcv2.AssignTaskGuardedParams{{
		ID:                a.TaskID,
		TenantID:          ps.Namespace.TenantID,
		Attempt:           a.Attempt,
		WorkerID:          a.WorkerID,
		Bump:              a.Bump,
		TimeoutAt:         nullTimestamptz(timeoutAt),
		IsDurable:         a.IsDurable,
		TenantNamespaceID: ps.Placement.TenantNamespaceID,
		Kind:              int16(ev.kind),
		Payload:           ev.payload,
		ChunkID:           ps.Placement.ChunkID,
	}})

	applied := guard(ps, ev, res.QueryRow)

	for _, u := range a.RateLimits {
		admitted := ps.r.queries.ProjectAdmission(ctx, ps.p.Chunk(ps.Placement.ChunkID), []sqlcv2.ProjectAdmissionParams{{
			WindowStart:   pgtype.Timestamptz{Time: u.WindowStart, Valid: true},
			Units:         u.Units,
			EventSequence: ps.Placement.EventSequence,
			ChunkID:       ps.Placement.ChunkID,
			TenantID:      ps.Namespace.TenantID,
			Namespace:     ps.Namespace.Namespace,
			Key:           u.Key,
			TaskID:        a.TaskID,
		}})
		ps.then(func() error { return execResult(admitted.Exec) })
	}

	ps.sendAssignment(ctx, a, applied)
}

// assignmentLost records that the delivery of the assignment is in doubt, and pushes it once more.
func (ps *pass) assignmentLost(ctx context.Context, a Assignment) {
	ev, ok := ps.event(a.TaskID, EventKindTaskAssignmentLost, AssignmentLostHeader{Attempt: a.Attempt, WorkerID: a.WorkerID, ProcessID: a.ProcessID, At: ps.Now})

	if !ok {
		return
	}

	res := ps.r.queries.MarkAssignmentLostGuarded(ctx, ps.p.Chunk(ps.Placement.ChunkID), []sqlcv2.MarkAssignmentLostGuardedParams{{
		ID:                a.TaskID,
		TenantID:          ps.Namespace.TenantID,
		Attempt:           a.Attempt,
		TenantNamespaceID: ps.Placement.TenantNamespaceID,
		Kind:              int16(ev.kind),
		Payload:           ev.payload,
		ChunkID:           ps.Placement.ChunkID,
	}})

	ps.sendAssignment(ctx, a, guard(ps, ev, res.QueryRow))
}

func (ps *pass) requeue(ctx context.Context, q Requeue) {
	ev, ok := ps.event(q.TaskID, EventKindTaskRequeued, TaskRequeuedHeader{AbandonedAttempt: q.Attempt, Reason: q.Reason, At: ps.Now})

	if !ok {
		return
	}

	// an unacknowledged assignment is given up on only while no worker has reported on it; a dead
	// worker's, whatever it reported
	statuses := []string{string(sqlcv2.V2RunActiveStatusASSIGNED)}

	if q.Reason == RequeueWorkerDown {
		statuses = append(statuses, string(sqlcv2.V2RunActiveStatusRUNNING))
	}

	res := ps.r.queries.RequeueTaskGuarded(ctx, ps.p.Chunk(ps.Placement.ChunkID), []sqlcv2.RequeueTaskGuardedParams{{
		ID:                q.TaskID,
		TenantID:          ps.Namespace.TenantID,
		Statuses:          statuses,
		Attempt:           q.Attempt,
		TenantNamespaceID: ps.Placement.TenantNamespaceID,
		Kind:              int16(ev.kind),
		Payload:           ev.payload,
		ChunkID:           ps.Placement.ChunkID,
	}})

	guard(ps, ev, res.QueryRow)
}

// satisfyWait writes the wait's DURABLE_ENTRY_SATISFIED, which holds only while its conditions are
// still there: the task is not final and the wait was not satisfied already. The worker is told
// once the scheduler has read the event back.
func (ps *pass) satisfyWait(ctx context.Context, ws WaitSatisfied) {
	result, err := ps.waitResult(ctx, ws)

	if err != nil {
		ps.err = cmp.Or(ps.err, err)
		return
	}

	header := DurableEntryHeader{NodeID: ws.NodeID, Kind: DurableEntryKindWait, TaskID: ws.TaskID, Status: string(TaskFinalStatusCompleted), ChunkID: ps.Placement.ChunkID}

	payload, err := Frame(header, result)

	if err != nil {
		ps.err = cmp.Or(ps.err, err)
		return
	}

	ev := event{topic: ws.TaskID, kind: EventKindDurableEntrySatisfied, payload: payload}

	res := ps.r.queries.SatisfyWaitGuarded(ctx, ps.p.Chunk(ps.Placement.ChunkID), []sqlcv2.SatisfyWaitGuardedParams{{
		ChunkID:           ps.Placement.ChunkID,
		TaskID:            ws.TaskID,
		TenantID:          ps.Namespace.TenantID,
		NodeID:            ws.NodeID,
		TenantNamespaceID: ps.Placement.TenantNamespaceID,
		Kind:              int16(ev.kind),
		Payload:           ev.payload,
	}})

	guard(ps, ev, res.QueryRow)
}

// waitResult is the wait's result with the payload of each user event that satisfied it, in v1's
// shape: under the condition's action and readable key.
func (ps *pass) waitResult(ctx context.Context, ws WaitSatisfied) ([]byte, error) {
	if len(ws.Events) == 0 {
		return ws.Result, nil
	}

	out := make(map[string]map[string][]json.RawMessage)

	if len(ws.Result) > 0 {
		if err := json.Unmarshal(ws.Result, &out); err != nil {
			return nil, err
		}
	}

	for _, ev := range ws.Events {
		_, body, err := ps.r.views.ReadEvent(ctx, ps.Placement.TenantNamespaceID, []int64{ev.ChunkID}, ev.TopicID, ev.EventID)

		if err != nil {
			return nil, err
		}

		if len(body) == 0 {
			body = []byte("{}")
		}

		if out[ev.Action] == nil {
			out[ev.Action] = make(map[string][]json.RawMessage)
		}

		out[ev.Action][ev.ReadableDataKey] = append(out[ev.Action][ev.ReadableDataKey], body)
	}

	return json.Marshal(out)
}

// workerDown writes the verdict, which holds only while the worker is still UP on the process.
func (ps *pass) workerDown(ctx context.Context, w WorkerDown) {
	header := WorkerHeader{At: ps.Now, ProcessID: &w.ProcessID, Reason: w.Reason}

	if !w.LastHeartbeatAt.IsZero() {
		header.LastHeartbeatAt = &w.LastHeartbeatAt
	}

	ev, ok := ps.event(w.WorkerID, EventKindWorkerDown, header)

	if !ok {
		return
	}

	res := ps.r.queries.DeactivateWorkerGuarded(ctx, ps.p.Chunk(ps.Placement.ChunkID), []sqlcv2.DeactivateWorkerGuardedParams{{
		ID:                w.WorkerID,
		TenantID:          ps.Namespace.TenantID,
		ProcessID:         w.ProcessID,
		TenantNamespaceID: ps.Placement.TenantNamespaceID,
		Kind:              int16(ev.kind),
		Payload:           ev.payload,
		ChunkID:           ps.Placement.ChunkID,
	}})

	// the dispatcher holding the stream closes it, unless the stream is newer than the verdict
	ps.ifApplied(guard(ps, ev, res.QueryRow), func() error {
		ps.push(w.ProcessID, &DispatchMessage{
			Kind:              DispatchMessageWorkerDown,
			TenantID:          ps.Namespace.TenantID,
			Namespace:         ps.Namespace.Namespace,
			TenantNamespaceID: ps.Placement.TenantNamespaceID,
			WorkerID:          w.WorkerID,
			At:                &ps.Now,
		})

		return nil
	})
}

// sendAssignment queues the read that builds the assignment's dispatch message: the row as the
// statements before it left it, and the input from the chunk that holds the task's TASK_CREATED
// event, read by its key (tenant_namespace_id, task id, created_event_id). It is read, and the message
// sent, only if the assignment's guard held.
func (ps *pass) sendAssignment(ctx context.Context, a Assignment, applied *bool) {
	// a chunk without a Postgres copy is not read in the batch: the message carries no input and the
	// dispatcher reads it from the object store (06-offload.md)
	if ps.r.chunkDropped(a.CreatedChunkID) {
		build := ps.r.queries.BuildDispatchMessageWithoutInput(ctx, ps.p.DB(), []uuid.UUID{a.TaskID})

		ps.ifApplied(applied, func() error {
			var err error

			build.QueryRow(func(_ int, row *sqlcv2.BuildDispatchMessageWithoutInputRow, rowErr error) {
				if rowErr != nil {
					err = rowErr
					return
				}

				var msg *DispatchMessage

				if msg, err = ps.assignMessage(a, row.Task, nil, row.InvocationCount, row.LatestNodeID); err == nil {
					ps.push(a.ProcessID, msg)
				}
			})

			return err
		})

		return
	}

	build := ps.r.queries.BuildDispatchMessage(ctx, ps.p.Chunk(a.CreatedChunkID), []sqlcv2.BuildDispatchMessageParams{{TenantNamespaceID: ps.Placement.TenantNamespaceID, MaxInlineInput: MaxInlineInput, TaskID: a.TaskID}})

	ps.ifApplied(applied, func() error {
		var err error

		build.QueryRow(func(_ int, row *sqlcv2.BuildDispatchMessageRow, rowErr error) {
			if rowErr != nil {
				err = rowErr
				return
			}

			var msg *DispatchMessage

			if msg, err = ps.assignMessage(a, row.Task, row.Input, row.InvocationCount, row.LatestNodeID); err == nil {
				ps.push(a.ProcessID, msg)
			}
		})

		return err
	})
}

// assignMessage is the dispatch message of an assignment: the row as the batch left it, the framed
// TASK_CREATED payload when it was read (nil otherwise), and a durable task's position.
func (ps *pass) assignMessage(a Assignment, task, input []byte, invocation pgtype.Int4, latestNode pgtype.Int8) (*DispatchMessage, error) {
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
		Attempt:           a.Attempt + a.Bump,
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
	}

	return msg, nil
}

// commit sends the batch, reads it and, once it has committed, pushes its dispatch messages.
func (ps *pass) commit(ctx context.Context) ([]EventRow, error) {
	if ps.err != nil {
		return nil, ps.err
	}

	if err := ps.p.Send(ctx, ps.r.pool); err != nil {
		return nil, err
	}

	var readErr error

	for _, read := range ps.reads {
		if readErr = read(); readErr != nil {
			break
		}
	}

	// Close is the batch's verdict: the implicit transaction committed if and only if it is nil
	if err := ps.p.Close(); err != nil {
		return nil, cmp.Or(readErr, err)
	}

	if readErr != nil {
		// committed, but a result could not be decoded: a bug in a query or its reader, never a
		// transient condition. The decisions are in the log; the dispatcher hears of an assignment
		// whose message is missing through the acknowledgement timeout.
		ps.r.l.Error().Err(readErr).Msg("v2 scheduler: pass committed but its results could not be read")
	}

	for processID, msgs := range ps.messages {
		ps.r.push(ctx, processID, ps.Namespace.TenantID, msgs)
	}

	return ps.events, nil
}

// nonNil: the header's lists are written as [] when empty, never null.
func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}

	return s
}

func execResult(exec func(func(int, error))) error {
	var err error
	exec(func(_ int, e error) { err = e })

	return err
}
