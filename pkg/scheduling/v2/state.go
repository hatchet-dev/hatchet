package v2

import (
	"container/list"
	"maps"
	"time"

	"github.com/google/uuid"

	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

type taskState int

const (
	taskQueued taskState = iota
	taskAssigned
)

type pendingKind int

const (
	pendingAssign pendingKind = iota
	pendingRequeue
	pendingLost
	pendingDown
	pendingCancel
	pendingSatisfy
	pendingDAG
	pendingFail
)

// pending is a decision the scheduler has made and not yet read back from the log. While it is
// pending the resource is not decided on again; its event, or any other event of the resource,
// settles it. Past the pending timeout with no event, the decision is taken to have written
// nothing (its guard did not hold, or its pass failed) and the resource is decided on afresh. If it
// was written after all, the writer's guard turns the new decision into a no-op, and the event,
// once read, puts the resource where it is.
type pending struct {
	kind pendingKind
	at   time.Time
}

func (p *pending) due(now time.Time, timeout time.Duration) bool {
	return p != nil && !now.Before(p.at.Add(timeout))
}

func (p *pending) is(kind pendingKind) bool {
	return p != nil && p.kind == kind
}

type task struct {
	id       uuid.UUID
	actionID string
	slotType string
	priority int32
	state    taskState
	workerID uuid.UUID
	// the gRPC process the current assignment was sent through: the one that held the worker's
	// stream when the decision was made, whichever process the worker listens on now
	processID uuid.UUID
	// the task's TASK_CREATED event, which holds its input
	createdChunkID int64
	createdEventID int64
	// the durable log entry waiting on the task, handed to whoever finalizes it
	waiter *repov2.Waiter
	// which assignment of the task the current one is (retries of any kind so far)
	attempt int32
	// bump: the task was found QUEUED in a snapshot. An assignment of it may have committed
	// asynchronously and been lost after its worker received it, so the next assignment skips one
	// attempt number: whatever that worker still reports is refused.
	bump bool
	// a durable task's current invocation
	invocation int32
	// acked: a worker has reported on the current assignment
	acked bool
	// while assigned and not acked: when the assignment is given up on unless a worker has
	// reported by then. Zero until the loop is live.
	ackBy time.Time
	// execTimeout is how long an assignment may run, zero for no limit; timeoutAt is the current
	// assignment's deadline, zero for none
	execTimeout time.Duration
	timeoutAt   time.Time
	// suspect: the delivery of the current assignment may have been lost (the worker's stream
	// dropped, the assignment was found unacknowledged on takeover, or TASK_ASSIGNMENT_LOST was
	// written for it)
	suspect bool
	// position in its action queue while queued
	elem *list.Element
	// retryAt: a retried task is queued, out of its action queue, until then
	retryAt time.Time
	// the pointer: the last event of the task's topic applied to this entry
	lastEventID int64
	pending     *pending
	// slotWorker is the worker whose slot the task holds, Nil for none: the assigned worker, or the
	// target of a pending assignment
	slotWorker uuid.UUID
	// the concurrency groups the task runs in, in position order, and the rate limits it consumes
	concurrency []repov2.TaskConcurrency
	rateLimits  []repov2.TaskRateLimit
	// affinity is which workers the task may run on, and which it prefers
	affinity affinity
	// reassigns is how many times the task was given up on short of a retry (its internal
	// retries); maxReassigns is its own limit on them, nil for the server's
	reassigns    int32
	maxReassigns *int32
	// dag is set on a DAG run's gate: the run's place in its concurrency groups, never queued for
	// a worker. Held from the run's first steps to its final event.
	dag *dagRun
}

func (t *task) markPending(kind pendingKind, now time.Time) {
	t.pending = &pending{kind: kind, at: now}
}

// overdue: assigned, with no report from the worker by the end of the acknowledgement window and no
// decision on it pending.
func (t *task) overdue(now time.Time) bool {
	return t.state == taskAssigned && !t.acked && t.pending == nil && !t.ackBy.IsZero() && !now.Before(t.ackBy)
}

// current is the task's assignment as the log last recorded it.
func (t *task) current() repov2.Assignment {
	return repov2.Assignment{
		TaskID:           t.id,
		WorkerID:         t.workerID,
		ProcessID:        t.processID,
		Attempt:          t.attempt,
		IsDurable:        t.slotType == repov2.SlotTypeDurable,
		InvocationCount:  t.invocation,
		CreatedChunkID:   t.createdChunkID,
		CreatedEventID:   t.createdEventID,
		Waiter:           t.waiter,
		ExecutionTimeout: t.execTimeout,
	}
}

// next is a new assignment of the task to the worker: a durable task starts its next invocation,
// and a task found QUEUED in a snapshot skips an attempt number.
func (t *task) next(w *worker) repov2.Assignment {
	a := t.current()
	a.WorkerID, a.ProcessID = w.id, w.processID

	if a.IsDurable {
		a.InvocationCount++
	}

	if t.bump {
		a.Bump = 1
	}

	return a
}

type worker struct {
	id uuid.UUID
	// processID is the process holding the action stream, Nil while only the durable stream is up
	processID        uuid.UUID
	durableProcessID *uuid.UUID
	actions          map[string]struct{}
	// labels are by key
	labels      map[string]repov2.WorkerLabel
	max         map[string]int32
	used        map[string]int32
	lastEventID int64
	// lastHeartbeatAt is the latest inserted_at of the worker's UP and HEARTBEAT events while it is
	// UP, seeded with the instant the loop went live (design 2.2.1)
	lastHeartbeatAt time.Time
	// downing is a WORKER_DOWN verdict on the worker not yet read back: the worker gets nothing
	// and no second verdict while it is pending
	downing *pending
}

func (w *worker) free(slotType string) int32 {
	return w.max[slotType] - w.used[slotType]
}

// takes: the worker runs the action and has a free slot of the type.
func (w *worker) takes(actionID, slotType string) bool {
	_, runs := w.actions[actionID]

	return runs && w.free(slotType) > 0
}

// silent: no heartbeat for the timeout.
func (w *worker) silent(now time.Time, timeout time.Duration) bool {
	return !w.lastHeartbeatAt.IsZero() && !now.Before(w.lastHeartbeatAt.Add(timeout))
}

// heard records a heartbeat instant. max(at) is idempotent and order-free, so heartbeats need no
// pointer.
func (w *worker) heard(at time.Time) {
	if at.After(w.lastHeartbeatAt) {
		w.lastHeartbeatAt = at
	}
}

func (w *worker) setActions(actions []string) {
	w.actions = make(map[string]struct{}, len(actions))

	for _, a := range actions {
		w.actions[a] = struct{}{}
	}
}

func (w *worker) setSlots(slots map[string]int32) {
	w.max = maps.Clone(slots)
}

// durableProcess is the process holding the worker's durable task stream.
func (w *worker) durableProcess() uuid.UUID {
	if w.durableProcessID != nil {
		return *w.durableProcessID
	}

	return w.processID
}

// delivery is a satisfied durable log entry (its event is written) whose worker has not been told,
// because the process that satisfied it does not hold the waiting task's durable stream.
type delivery struct {
	repov2.Waiter
	byTask  uuid.UUID
	status  string
	chunkID int64
	eventID int64
}
