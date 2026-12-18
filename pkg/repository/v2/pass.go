package v2

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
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
	// Attempt is the attempt the task is on
	Attempt   int32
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

// WaitSatisfied is the scheduler satisfying one or-group of a durable task's wait on sleeps and
// user events: a condition of OrGroupID fired. Complete is the scheduler's view that the group is
// the node's last open one, so the wait is done; the write decides from the rows, and the event it
// appends says which. Result and Events are the contributions the scheduler holds in memory: the
// group's for a group that leaves others open, every group it holds for a complete one, which are
// Groups. A wait may have groups whose contribution the scheduler never held (HistoryInLog): one
// held from the rows of a snapshot after a group was satisfied, or one whose group's event was
// read back without its firing. Their contributions are in the log alone, the DURABLE_ENTRY_SATISFIED
// events on the task's topic above the registering event, RegisteredBy in RegisteredChunkID,
// which the write reads when the wait completes.
type WaitSatisfied struct {
	TaskID    uuid.UUID
	NodeID    int64
	OrGroupID uuid.UUID
	Complete  bool
	Result    []byte
	// Events are the user events that satisfied conditions, whose payloads the result gets
	Events []WaitEvent
	Groups []uuid.UUID

	HistoryInLog      bool
	RegisteredBy      int64
	RegisteredChunkID int64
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

	// OneTrip: the pass's assignments guard themselves in SQL and the write goes in one round trip
	// when nothing else in it guards in Go (writeFence.oneTrip)
	OneTrip bool
}

// Written is what a pass wrote: the events of its decisions that were written, in id order.
type Written struct {
	Events []EventRow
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

// PassWrite is one namespace's pass in a WriteDecisionsMany.
type PassWrite struct {
	Pass      PassContext
	Decisions Decisions
}

// WriteDecisionsMany writes the passes of several namespaces of one partition as one write,
// fenced once on the partition's claim (they must share it), and returns what each pass wrote, in
// order. Each pass's decisions are guarded as WriteDecisions guards them; an error is the write's
// own, and then no pass wrote anything.
func (r *schedulerRepository) WriteDecisionsMany(ctx context.Context, writes []PassWrite) ([]Written, error) {
	if len(writes) == 0 {
		return nil, nil
	}

	first := writes[0].Pass
	passes := make([]*pass, len(writes))
	groups := make([]*writeGroup, len(writes))

	for i, pw := range writes {
		if pw.Pass.Grant != first.Grant || pw.Pass.ProcessID != first.ProcessID || pw.Pass.OneTrip != first.OneTrip {
			return nil, errors.New("the passes of one write must share their partition's claim")
		}

		ps, ops, err := r.passOps(ctx, pw.Pass, pw.Decisions)

		if err != nil {
			return nil, err
		}

		passes[i] = ps
		groups[i] = &writeGroup{tenantID: pw.Pass.Namespace.TenantID, place: pw.Pass.Placement, ops: ops}
	}

	fence := &writeFence{grant: first.Grant, processID: first.ProcessID, oneTrip: first.OneTrip}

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
		if pc.OneTrip {
			ops = append(ops, ps.assignmentLostGuarded(ctx, a))
		} else {
			ops = append(ops, ps.assignmentLost(ctx, a))
		}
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

	for _, a := range d.Assignments {
		if pc.OneTrip && len(a.RateLimits) == 0 {
			ops = append(ops, ps.assignGuarded(ctx, a))
		} else {
			ops = append(ops, ps.assign(ctx, a))
		}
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

// pass is one write being built by WriteDecisions.
type pass struct {
	PassContext
	r  *schedulerRepository
	vc *viewController
	// sends build each applied op's dispatch messages once the write has committed
	sends    []func()
	messages map[uuid.UUID][]*DispatchMessage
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
	var timeoutAt *time.Time

	if a.ExecutionTimeout > 0 {
		at := ps.Now.Add(a.ExecutionTimeout)
		timeoutAt = &at
	}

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

	var build *sqlcv2.BuildDispatchMessageBatchResults

	op.queue = func(_ *lockedRows, p *Pipeline, w *wakeup) error {
		err := w.append(ctx, ps.vc.log, p, a.TaskID, EventKindTaskAssigned, TaskAssignedHeader{
			WorkerID:        a.WorkerID,
			ProcessID:       a.ProcessID,
			Attempt:         a.Attempt,
			At:              ps.Now,
			InvocationCount: a.InvocationCount,
			TimeoutAt:       timeoutAt,
			ConcurrencyHeld: nonNil(a.ConcurrencyHeld),
			RateLimits:      nonNil(a.RateLimits),
		}, nil)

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

// assignmentLost records that the delivery of the assignment is in doubt, and pushes it once more.
func (ps *pass) assignmentLost(ctx context.Context, a Assignment) *writeOp {
	op := &writeOp{locks: locks{tasks: []uuid.UUID{a.TaskID}}, quiet: true}

	op.guard = func(s *lockedRows) error {
		return s.task(a.TaskID, taskAssignmentLost, &a.Attempt)
	}

	var build *sqlcv2.BuildDispatchMessageBatchResults

	op.queue = func(_ *lockedRows, p *Pipeline, w *wakeup) error {
		header := AssignmentLostHeader{Attempt: a.Attempt, WorkerID: a.WorkerID, ProcessID: a.ProcessID, At: ps.Now}

		if err := w.append(ctx, ps.vc.log, p, a.TaskID, EventKindTaskAssignmentLost, header, nil); err != nil {
			return err
		}

		ps.r.queries.UpdateActiveTaskPointer(ctx, p.DB(), []sqlcv2.UpdateActiveTaskPointerParams{{
			EventSequence: ps.Placement.EventSequence,
			ChunkID:       ps.Placement.ChunkID,
			ID:            a.TaskID,
		}})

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

// satisfyWait writes the DURABLE_ENTRY_SATISFIED of one or-group of the wait and deletes the
// group's conditions, which holds only while they are still there: the task is not final and the
// group was not satisfied already. The event of the node's last open group completes the wait,
// with the whole result as its body; the worker is told once the scheduler has read it back.
func (ps *pass) satisfyWait(ctx context.Context, ws WaitSatisfied) (*writeOp, error) {
	result, err := ps.waitResult(ctx, ws)

	if err != nil {
		return nil, err
	}

	group := waitGroup{taskID: ws.TaskID, nodeID: ws.NodeID, orGroupID: ws.OrGroupID}
	op := &writeOp{locks: locks{durables: []uuid.UUID{ws.TaskID}, waits: []waitGroup{group}}, quiet: true}

	var (
		complete bool
		deleted  *sqlcv2.DeleteWaitGroupBatchResults
	)

	op.guard = func(s *lockedRows) error {
		var err error

		if complete, err = s.satisfyWait(ws.TaskID, ws.NodeID, ws.OrGroupID); err != nil {
			return err
		}

		// the rows decide; the scheduler's memory agreeing with them is the invariant this write keeps
		if complete != ws.Complete {
			ps.r.views.l.Error().Str("task_id", ws.TaskID.String()).Int64("node_id", ws.NodeID).Str("or_group_id", ws.OrGroupID.String()).Bool("rows_complete", complete).Msg("v2: a wait's open groups in memory differ from its rows")
		}

		return nil
	}

	op.queue = func(s *lockedRows, p *Pipeline, w *wakeup) error {
		header := DurableEntryHeader{NodeID: ws.NodeID, OrGroupID: ws.OrGroupID, Complete: complete, Kind: DurableEntryKindWait, TaskID: ws.TaskID, ChunkID: ps.Placement.ChunkID}

		if complete {
			header.Order, header.Status = s.nextSatisfiedOrder(ws.TaskID), string(TaskFinalStatusCompleted)
		}

		if err := w.append(ctx, ps.vc.log, p, ws.TaskID, EventKindDurableEntrySatisfied, header, result); err != nil {
			return err
		}

		if complete {
			// its returned order is the header's, which the scheduler reads from the event
			ps.r.queries.UpdateDurableTaskEntrySatisfied(ctx, p.DB(), []sqlcv2.UpdateDurableTaskEntrySatisfiedParams{{
				EventSequence: ps.Placement.EventSequence,
				ChunkID:       ps.Placement.ChunkID,
				TaskID:        ws.TaskID,
			}})
		} else {
			ps.r.queries.UpdateDurableTaskPointer(ctx, p.DB(), []sqlcv2.UpdateDurableTaskPointerParams{{
				EventSequence: ps.Placement.EventSequence,
				ChunkID:       ps.Placement.ChunkID,
				TaskID:        ws.TaskID,
			}})
		}

		deleted = ps.r.queries.DeleteWaitGroup(ctx, p.DB(), []sqlcv2.DeleteWaitGroupParams{{TaskID: ws.TaskID, NodeID: ws.NodeID, OrGroupID: ws.OrGroupID}})

		return nil
	}

	// the delete's counts say the same as the guard did from the locked rows: deleted = 0 would be
	// a group gone since, before = deleted the node's last group
	op.read = func() error {
		var err error

		deleted.QueryRow(func(_ int, row *sqlcv2.DeleteWaitGroupRow, rowErr error) {
			if rowErr != nil {
				err = rowErr
				return
			}

			if row.Deleted == 0 || (row.Before == row.Deleted) != complete {
				ps.r.views.l.Error().Str("task_id", ws.TaskID.String()).Int64("node_id", ws.NodeID).Str("or_group_id", ws.OrGroupID.String()).Int32("deleted", row.Deleted).Int32("before", row.Before).Bool("complete", complete).Msg("v2: a wait group's delete disagrees with its guard")
			}
		})

		return err
	}

	return op, nil
}

// waitResultMap is a wait's result in v1's shape: the data of each satisfied condition under its
// action and readable key.
type waitResultMap map[string]map[string][]json.RawMessage

func (m waitResultMap) add(action, key string, body json.RawMessage) {
	if m[action] == nil {
		m[action] = make(map[string][]json.RawMessage)
	}

	m[action][key] = append(m[action][key], body)
}

// fold adds another result's entries to m.
func (m waitResultMap) fold(body []byte) error {
	if len(body) == 0 {
		return nil
	}

	var other waitResultMap

	if err := json.Unmarshal(body, &other); err != nil {
		return err
	}

	for action, byKey := range other {
		for key, bodies := range byKey {
			for _, b := range bodies {
				m.add(action, key, b)
			}
		}
	}

	return nil
}

// waitResult is the group's or the wait's result with the payload of each user event that
// satisfied it, in v1's shape: under the condition's action and readable key. For a complete wait
// with groups the scheduler never held the contribution of, those are read from their events on
// the task's topic.
func (ps *pass) waitResult(ctx context.Context, ws WaitSatisfied) ([]byte, error) {
	if len(ws.Events) == 0 && !(ws.Complete && ws.HistoryInLog) {
		return ws.Result, nil
	}

	out := make(waitResultMap)

	if err := out.fold(ws.Result); err != nil {
		return nil, err
	}

	for _, ev := range ws.Events {
		_, body, err := ps.r.views.ReadEvent(ctx, ps.Placement.TenantNamespaceID, []int64{ev.ChunkID}, ev.TopicID, ev.EventID)

		if err != nil {
			return nil, err
		}

		if len(body) == 0 {
			body = []byte("{}")
		}

		out.add(ev.Action, ev.ReadableDataKey, body)
	}

	if ws.Complete && ws.HistoryInLog {
		if err := ps.foldEarlierGroups(ctx, ws, out); err != nil {
			return nil, err
		}
	}

	return json.Marshal(out)
}

// foldEarlierGroups adds to out what the or-groups the scheduler holds no contribution of
// contributed. The registering event lists every group; the ones not in Groups were satisfied by
// events on the task's topic above it, each with its contribution as the body. One read per
// completion of a wait with such a group (HistoryInLog).
func (ps *pass) foldEarlierGroups(ctx context.Context, ws WaitSatisfied, out waitResultMap) error {
	header, _, err := ps.r.views.ReadEvent(ctx, ps.Placement.TenantNamespaceID, []int64{ws.RegisteredChunkID}, ws.TaskID, ws.RegisteredBy)

	if err != nil {
		return fmt.Errorf("could not read the event registering the wait of task %s at node %d: %w", ws.TaskID, ws.NodeID, err)
	}

	var registered DurableEntryHeader

	if err := json.Unmarshal(header, &registered); err != nil {
		return err
	}

	held := make(map[uuid.UUID]bool, len(ws.Groups))

	for _, g := range ws.Groups {
		held[g] = true
	}

	missing := make(map[uuid.UUID]bool)

	for _, c := range registered.Conditions {
		if !held[c.OrGroupID] {
			missing[c.OrGroupID] = true
		}
	}

	if len(missing) == 0 {
		return nil
	}

	// the chunks the task's log was written to, the registering event's and later: an event may
	// be placed in the chunk before the writer's (the sealing grace), so the row's ranges rather
	// than a count from the registering chunk, and the id bound does the rest
	ranges, err := ps.r.queries.GetDurableTaskChunks(ctx, ps.r.views.pool, ws.TaskID)

	if err != nil {
		return fmt.Errorf("could not read the chunks of durable task %s: %w", ws.TaskID, err)
	}

	chunks := durableChunks(ranges)

	if n := len(chunks); n == 0 || chunks[n-1] < ps.Placement.ChunkID {
		chunks = append(chunks, ps.Placement.ChunkID)
	}

	for _, chunk := range chunks {
		if chunk < ws.RegisteredChunkID-1 || len(missing) == 0 {
			continue
		}

		rows, err := ps.r.queries.ListTopicEventsOfKindAfter(ctx, sqlcv2.ChunkDB(ps.r.views.pool, chunk), sqlcv2.ListTopicEventsOfKindAfterParams{
			TenantNamespaceID: ps.Placement.TenantNamespaceID,
			TopicID:           ws.TaskID,
			Kind:              int16(EventKindDurableEntrySatisfied),
			AfterID:           ws.RegisteredBy,
		})

		if err != nil {
			return fmt.Errorf("could not read the satisfied groups of task %s at node %d: %w", ws.TaskID, ws.NodeID, err)
		}

		for _, row := range rows {
			h, err := HeaderOf(row.Payload)

			if err != nil {
				return err
			}

			var entry DurableEntryHeader

			if err := json.Unmarshal(h, &entry); err != nil {
				return err
			}

			if entry.NodeID != ws.NodeID || !entry.PartialWait() || !missing[entry.OrGroupID] {
				continue
			}

			body, err := BodyOf(row.Payload)

			if err != nil {
				return err
			}

			if err := out.fold(body); err != nil {
				return err
			}

			// the groups' events are in id order; a group has one
			delete(missing, entry.OrGroupID)
		}
	}

	return nil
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
// event, read by its key (tenant_namespace_id, task id, created_event_id).
func (ps *pass) queueDispatch(ctx context.Context, p *Pipeline, a Assignment) *sqlcv2.BuildDispatchMessageBatchResults {
	return ps.r.queries.BuildDispatchMessage(ctx, p.Chunk(a.CreatedChunkID), []sqlcv2.BuildDispatchMessageParams{{TenantNamespaceID: ps.Placement.TenantNamespaceID, MaxInlineInput: MaxInlineInput, TaskID: a.TaskID}})
}

// readDispatch reads the message queueDispatch built, for sending once the write has committed.
func (ps *pass) readDispatch(a Assignment, build **sqlcv2.BuildDispatchMessageBatchResults) func() error {
	return ps.readDispatchIf(a, build, nil)
}

// readDispatchIf is readDispatch for an op whose statements may have written nothing: the result is
// read, as results are read in queue order, and the message kept only if keep reports so.
func (ps *pass) readDispatchIf(a Assignment, build **sqlcv2.BuildDispatchMessageBatchResults, keep func() bool) func() error {
	return func() error {
		var err error

		(*build).QueryRow(func(_ int, row *sqlcv2.BuildDispatchMessageRow, rowErr error) {
			if keep != nil && !keep() {
				return
			}

			if rowErr != nil {
				err = rowErr
				return
			}

			var msg *DispatchMessage

			if msg, err = ps.assignMessage(a, row); err == nil {
				ps.sends = append(ps.sends, func() { ps.push(a.ProcessID, msg) })
			}
		})

		return err
	}
}

func (ps *pass) assignMessage(a Assignment, row *sqlcv2.BuildDispatchMessageRow) (*DispatchMessage, error) {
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

	if err := json.Unmarshal(row.Task, msg.Task); err != nil {
		return nil, err
	}

	if row.Input != nil {
		body, err := BodyOf(row.Input)

		if err != nil {
			return nil, err
		}

		input := base64.StdEncoding.EncodeToString(body)
		msg.Input = &input
	}

	if row.InvocationCount.Valid {
		msg.InvocationCount = &row.InvocationCount.Int32
		msg.LatestNodeID = &row.LatestNodeID.Int64
		msg.LatestSatisfiedOrder = &row.LatestSatisfiedOrder.Int64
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

// assignGuarded is assign for a write sent in one round trip (PassContext.OneTrip): no guard runs
// in Go, the statement guards itself against the row the write has locked earlier in the batch,
// and an assignment that finds its task moved on is refused once the batch has run.
func (ps *pass) assignGuarded(ctx context.Context, a Assignment) *writeOp {
	var timeoutAt *time.Time

	if a.ExecutionTimeout > 0 {
		at := ps.Now.Add(a.ExecutionTimeout)
		timeoutAt = &at
	}

	op := &writeOp{locks: locks{tasks: []uuid.UUID{a.TaskID}}, quiet: true}

	if a.IsDurable {
		op.locks.durables = []uuid.UUID{a.TaskID}
	}

	var (
		event *AppendedEvent
		build *sqlcv2.BuildDispatchMessageBatchResults
	)

	op.queue = func(_ *lockedRows, p *Pipeline, w *wakeup) error {
		payload, err := Frame(TaskAssignedHeader{
			WorkerID:        a.WorkerID,
			ProcessID:       a.ProcessID,
			Attempt:         a.Attempt,
			At:              ps.Now,
			InvocationCount: a.InvocationCount,
			TimeoutAt:       timeoutAt,
			ConcurrencyHeld: nonNil(a.ConcurrencyHeld),
			RateLimits:      nonNil(a.RateLimits),
		}, nil)

		if err != nil {
			return err
		}

		p.takeTransactionID()

		event = newAppendedEvent(ps.Placement, a.TaskID, EventKindTaskAssigned, payload)
		res := ps.r.queries.AssignTaskGuarded(ctx, p.Chunk(ps.Placement.ChunkID), []sqlcv2.AssignTaskGuardedParams{{
			WorkerID:          a.WorkerID,
			TimeoutAt:         nullTimestamptz(timeoutAt),
			ChunkID:           ps.Placement.ChunkID,
			ID:                a.TaskID,
			TenantID:          ps.Namespace.TenantID,
			Attempt:           a.Attempt,
			IsDurable:         a.IsDurable,
			TenantNamespaceID: ps.Placement.TenantNamespaceID,
			Kind:              int16(EventKindTaskAssigned),
			Payload:           payload,
		}})
		event.guarded = func(e *AppendedEvent) (found bool, err error) {
			err = readMany(res.Query, func(row *sqlcv2.AssignTaskGuardedRow) {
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
			op.err = refused(codeTaskNotActive, "task %s is no longer queued on attempt %d", a.TaskID, a.Attempt)
		}

		return err
	}

	return op
}

// assignmentLostGuarded is assignmentLost for a write sent in one round trip (assignGuarded).
func (ps *pass) assignmentLostGuarded(ctx context.Context, a Assignment) *writeOp {
	op := &writeOp{locks: locks{tasks: []uuid.UUID{a.TaskID}}, quiet: true}

	var (
		event *AppendedEvent
		build *sqlcv2.BuildDispatchMessageBatchResults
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
