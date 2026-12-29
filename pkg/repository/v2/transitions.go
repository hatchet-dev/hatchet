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
	return fmt.Sprintf("%s (%s)", e.msg, e.code)
}

func refused(code, format string, args ...any) error {
	return &guardError{code: code, msg: fmt.Sprintf(format, args...)}
}

// lockedTask is an active row as the write's first round trip read it, moved on by the ops the
// write has accepted so far.
type lockedTask struct {
	status  sqlcv2.V2RunActiveStatus
	attempt int32
	// hasIdempotencyKey: the task was created under an idempotency key, which its end may release
	hasIdempotencyKey bool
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

// lockedDurable is a durable log row as the write read it, moved on by the ops accepted so far.
type lockedDurable struct {
	invocation int32
	latestNode int64
	// satisfiedOrder is the order of the log's last satisfied entry, moved on by the batch's own
	satisfiedOrder int64
}

// onInvocation checks a write of the task's current invocation and returns its log row.
func (s *lockedRows) onInvocation(id uuid.UUID, invocation int32) (*lockedDurable, error) {
	d, ok := s.durables[id]

	if !ok {
		return nil, refused(codeTaskNotActive, "durable task %s is not active", id)
	}

	if d.invocation != invocation {
		return nil, refused(codeStaleInvocation, "durable task %s is on invocation %d, not %d", id, d.invocation, invocation)
	}

	return d, nil
}

// extendLog checks a write that appends entries to the task's durable log, up to node: the current
// invocation, after latestNode, the log's end as the caller read it. An entry registered again at
// an earlier node leaves the end where it is.
func (s *lockedRows) extendLog(id uuid.UUID, invocation int32, latestNode, node int64) error {
	d, err := s.onInvocation(id, invocation)

	if err != nil {
		return err
	}

	if d.latestNode != latestNode {
		return refused(codeDurableLogMoved, "durable task %s log is at node %d, not %d", id, d.latestNode, latestNode)
	}

	d.latestNode = max(node, latestNode)

	return nil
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

// workerDown checks a WORKER_DOWN: valid while the worker is up on the process whose stream the
// write closes.
func (s *lockedRows) workerDown(id, processID uuid.UUID) error {
	w, ok := s.workers[id]

	if !ok || !w.IsActive || w.ProcessID == nil || *w.ProcessID != processID {
		return refused(codeWorkerNotUp, "worker %s is not up on process %s", id, processID)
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
