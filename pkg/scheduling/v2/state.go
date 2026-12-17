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
	// taskEvicted: a durable task its worker gave up while it waits, on no worker and no slot
	taskEvicted
)

type pendingKind int

const (
	pendingAssign pendingKind = iota
	pendingRequeue
	pendingLost
	pendingDown
	pendingCancel
	pendingSatisfy
	pendingFail
)

// pending is a decision the scheduler has made and not yet read back from the log. While it is
// pending the resource is not decided on again; its event, or any other event of the resource,
// settles it. One its pass did not write (its guard did not hold, or the pass failed) is released
// once the write returns, and the next pass decides on the resource afresh: if it was written
// after all, the writer's guard turns the repeat into a no-op, and the event, once read, puts the
// resource where it is.
type pending struct {
	kind pendingKind
}

// unwritten: a decision of the pass that just wrote whose event was not applied.
func (p *pending) unwritten() bool {
	return p != nil
}

func (p *pending) is(kind pendingKind) bool {
	return p != nil && p.kind == kind
}

type task struct {
	id uuid.UUID
	// versionID is the task's definition version, which a pause holds
	versionID uuid.UUID
	actionID  string
	// slots is what the task needs free on its worker: units by slot type (the version's slot
	// request rows); durable: the task keeps a durable log
	slots    map[string]int32
	durable  bool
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
}

func (t *task) markPending(kind pendingKind) {
	t.pending = &pending{kind: kind}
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
		IsDurable:        t.durable,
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

	return a
}

type worker struct {
	// id is the worker's public handle (v2_worker.id): what assignments, the views and the
	// dispatcher name. topic is its topic in the log (v2_worker.topic_id): what its events arrive
	// under. The scheduler keeps the worker under both (scheduler.workers, scheduler.byID).
	id    uuid.UUID
	topic uuid.UUID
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
	// UP, seeded with the instant the loop went live (design 2.2.1), or a timeout before it for a
	// worker loaded UP on a dead process (stale), which the first pass then downs
	lastHeartbeatAt time.Time
	stale           bool
	// downing is a WORKER_DOWN verdict on the worker not yet read back: the worker gets nothing
	// and no second verdict while it is pending
	downing *pending
}

func (w *worker) free(slotType string) int32 {
	return w.max[slotType] - w.used[slotType]
}

// takes: the worker runs the action and has the units free of every slot type the task requests.
// A type the worker has no config for has no free units.
func (w *worker) takes(actionID string, slots map[string]int32) bool {
	if _, runs := w.actions[actionID]; !runs {
		return false
	}

	for slotType, units := range slots {
		if w.free(slotType) < units {
			return false
		}
	}

	return true
}

// room is how many units the worker has free over the slot types the task requests: the tiebreak
// among the workers that take it.
func (w *worker) room(slots map[string]int32) int64 {
	var free int64

	for slotType := range slots {
		free += int64(w.free(slotType))
	}

	return free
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
	// order is the entry's satisfied order, which its worker gets it in
	order int64
}
