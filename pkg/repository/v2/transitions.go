package v2

import (
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// taskWrite is a write to a task's active row. Which ones are valid in which status, and what each
// leaves the row in, is taskRules: every writer checks it on the locked row (write.go), and nothing
// else decides whether a task's event may be appended.
type taskWrite string

const (
	// the scheduler's decisions
	taskAssign            taskWrite = "assign"
	taskAssignmentLost    taskWrite = "assignment_lost"
	taskRequeueUnacked    taskWrite = "requeue_unacked"
	taskRequeueWorkerDown taskWrite = "requeue_worker_down"
	// a worker's reports
	taskStart          taskWrite = "start"
	taskRefreshTimeout taskWrite = "refresh_timeout"
	taskReport         taskWrite = "report"
	// a failed attempt queued again on its next attempt, by its worker's report or the scheduler's timeout
	taskRetry taskWrite = "retry"
	// a final status that is not a worker's report: a cancel, a timeout, a schedule timeout
	taskFinalize taskWrite = "finalize"
	// a spawn carrying its parent's start report: the parent must still be with its worker, on the
	// attempt; a DAG run, which the operator runs, in whatever status it is in
	taskSpawnFromWorker taskWrite = "spawn_from_worker"
	taskSpawnFrom       taskWrite = "spawn_from"
	// a durable task's worker gives it up while it waits, and it is queued again once restored
	taskEvict   taskWrite = "evict"
	taskRestore taskWrite = "restore"
)

// taskTo is what a write leaves the active row in.
type taskTo int

const (
	toSame taskTo = iota
	toAssigned
	toRunning
	// queued on the next attempt
	toQueuedNext
	// removed from the active rows: finalized
	toFinal
	toEvicted
)

type taskRule struct {
	// from is the statuses the write is valid in; nil is any active status
	from []sqlcv2.V2RunActiveStatus
	to   taskTo
}

var (
	queued   = []sqlcv2.V2RunActiveStatus{sqlcv2.V2RunActiveStatusQUEUED}
	assigned = []sqlcv2.V2RunActiveStatus{sqlcv2.V2RunActiveStatusASSIGNED}
	// withWorker: a worker's report applies only while the task is assigned to a worker. A task
	// queued again (its assignment lost, or requeued) refuses the report of the worker that still runs it.
	withWorker = []sqlcv2.V2RunActiveStatus{sqlcv2.V2RunActiveStatusASSIGNED, sqlcv2.V2RunActiveStatusRUNNING}
	evicted    = []sqlcv2.V2RunActiveStatus{sqlcv2.V2RunActiveStatusEVICTED}
)

var taskRules = map[taskWrite]taskRule{
	taskAssign:            {from: queued, to: toAssigned},
	taskAssignmentLost:    {from: assigned, to: toSame},
	taskRequeueUnacked:    {from: assigned, to: toQueuedNext},
	taskRequeueWorkerDown: {from: withWorker, to: toQueuedNext},
	taskStart:             {from: assigned, to: toRunning},
	taskRefreshTimeout:    {from: withWorker, to: toSame},
	taskReport:            {from: withWorker, to: toFinal},
	taskRetry:             {to: toQueuedNext},
	taskFinalize:          {to: toFinal},
	taskSpawnFromWorker:   {from: withWorker, to: toSame},
	taskSpawnFrom:         {to: toSame},
	taskEvict:             {from: withWorker, to: toEvicted},
	taskRestore:           {from: evicted, to: toQueuedNext},
}

// guardError is a write that its guard refused: the row is not in a state the write is valid in.
// The codes are the ones callers tell apart (IsTaskNotActive, IsStaleInvocation, ...).
type guardError struct {
	code string
	msg  string
}

func (e *guardError) Error() string {
	return fmt.Sprintf("%s (SQLSTATE %s)", e.msg, e.code)
}

func refused(code, format string, args ...any) error {
	return &guardError{code: code, msg: fmt.Sprintf(format, args...)}
}

// lockedTask is an active row as the write's first round trip read it, moved on by the ops the
// write has accepted so far.
type lockedTask struct {
	status  sqlcv2.V2RunActiveStatus
	attempt int32
}

// task checks a write to the task against taskRules and, when it is valid, moves the row on. A
// write that names an attempt applies only to that attempt.
func (s *lockedRows) task(id uuid.UUID, write taskWrite, attempt *int32) error {
	rule, ok := taskRules[write]

	if !ok {
		return fmt.Errorf("no rule for task write %s", write)
	}

	t, ok := s.tasks[id]

	if !ok {
		return refused(codeTaskNotActive, "task %s is not active", id)
	}

	if rule.from != nil && !slices.Contains(rule.from, t.status) {
		return refused(codeTaskOtherStatus, "task %s is %s", id, t.status)
	}

	if attempt != nil && t.attempt != *attempt {
		return refused(codeTaskOtherAttempt, "task %s is on attempt %d, not %d", id, t.attempt, *attempt)
	}

	switch rule.to {
	case toSame:
	case toAssigned:
		t.status = sqlcv2.V2RunActiveStatusASSIGNED
	case toRunning:
		t.status = sqlcv2.V2RunActiveStatusRUNNING
	case toQueuedNext:
		t.status = sqlcv2.V2RunActiveStatusQUEUED
		t.attempt++
	case toFinal:
		delete(s.tasks, id)
	case toEvicted:
		t.status = sqlcv2.V2RunActiveStatusEVICTED
	}

	return nil
}

// durableWrite is a write to a durable task's log row.
type durableWrite string

const (
	// the current invocation appends the entry after latestNode, the log's end
	durableExtend durableWrite = "extend"
	// the current invocation completes an entry of its log, wherever the log ends
	durableComplete durableWrite = "complete"
	// an assignment starts the task's next invocation
	durableInvoke durableWrite = "invoke"
	// an entry of the log is satisfied; a log that is gone (the task is final) takes nothing
)

// lockedDurable is a durable log row as the write read it, moved on by the ops accepted so far.
type lockedDurable struct {
	invocation int32
	latestNode int64
	// satisfiedOrder is the order of the log's last satisfied entry, moved on by the batch's own
	satisfiedOrder int64
}

// nextSatisfiedOrder is the order the task's entry satisfied next is released to its worker in,
// as UpdateDurableTaskEntrySatisfied counts it; zero with no durable log row locked.
func (s *lockedRows) nextSatisfiedOrder(id uuid.UUID) int64 {
	d, ok := s.durables[id]

	if !ok {
		return 0
	}

	d.satisfiedOrder++

	return d.satisfiedOrder
}

// durable checks a write to the task's durable log row. invocation and latestNode are the caller's
// view of the log, for the writes that check them; node is the entry the write appends.
func (s *lockedRows) durable(id uuid.UUID, write durableWrite, invocation int32, latestNode, node int64) error {
	d, ok := s.durables[id]

	if !ok {
		return refused(codeTaskNotActive, "durable task %s is not active", id)
	}

	switch write {
	case durableExtend, durableComplete:
		if d.invocation != invocation {
			return refused(codeStaleInvocation, "durable task %s is on invocation %d, not %d", id, d.invocation, invocation)
		}

		if write == durableExtend {
			if d.latestNode != latestNode {
				return refused(codeDurableLogMoved, "durable task %s log is at node %d, not %d", id, d.latestNode, latestNode)
			}

			d.latestNode = max(node, latestNode)
		}
	case durableInvoke:
		d.invocation++
	default:
		return fmt.Errorf("no rule for durable write %s", write)
	}

	return nil
}

// satisfyWait checks the scheduler's satisfaction of a wait: valid while the wait still has its
// conditions, which the satisfaction deletes.
func (s *lockedRows) satisfyWait(id uuid.UUID, node int64) error {
	if _, ok := s.durables[id]; !ok {
		return refused(codeTaskNotActive, "durable task %s is not active", id)
	}

	k := waitNode{taskID: id, nodeID: node}

	if !s.waits[k] {
		return refused(codeTaskNotActive, "durable task %s has no wait at node %d", id, node)
	}

	delete(s.waits, k)

	return nil
}

// matchWait checks a WAIT_CONDITION_MATCHED: valid while the wait has conditions. Unlike
// satisfyWait it leaves them, since a wait has one match per or-group.
func (s *lockedRows) matchWait(id uuid.UUID, node int64) error {
	if _, ok := s.durables[id]; !ok {
		return refused(codeTaskNotActive, "durable task %s is not active", id)
	}

	if !s.waits[waitNode{taskID: id, nodeID: node}] {
		return refused(codeTaskNotActive, "durable task %s has no wait at node %d", id, node)
	}

	return nil
}

// workerDown checks a WORKER_DOWN: valid while the worker is up on the process whose stream the
// write closes.
func (s *lockedRows) workerDown(id, processID uuid.UUID) error {
	w, ok := s.workers[id]

	if !ok || !w.IsActive || w.ProcessID == nil || *w.ProcessID != processID {
		return refused(codeTaskNotActive, "worker %s is not up on process %s", id, processID)
	}

	w.IsActive = false

	return nil
}

// replay checks the replay of a finalized run: valid once, while the run is final. The run is then
// active again, queued on attempt.
func (s *lockedRows) replay(id uuid.UUID, attempt int32) error {
	if !s.finals[id] {
		return refused(codeTaskNotFinal, "task %s is not final", id)
	}

	delete(s.finals, id)
	s.tasks[id] = &lockedTask{status: sqlcv2.V2RunActiveStatusQUEUED, attempt: attempt}

	return nil
}
