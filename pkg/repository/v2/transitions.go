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
	// a worker's reports
	taskStart  taskWrite = "start"
	taskReport taskWrite = "report"
	// a final status that is not a worker's report
	taskFinalize taskWrite = "finalize"
	// a spawn carrying its parent's start report: the parent must still be with its worker, on the
	// attempt
	taskSpawnFromWorker taskWrite = "spawn_from_worker"
)

// taskTo is what a write leaves the active row in.
type taskTo int

const (
	toSame taskTo = iota
	toRunning
	// removed from the active rows: finalized
	toFinal
)

type taskRule struct {
	// from is the statuses the write is valid in; nil is any active status
	from []sqlcv2.V2RunActiveStatus
	to   taskTo
}

var (
	assigned = []sqlcv2.V2RunActiveStatus{sqlcv2.V2RunActiveStatusASSIGNED}
	// withWorker: a worker's report applies only while the task is assigned to a worker. A task
	// queued again (its assignment lost, or requeued) refuses the report of the worker that still runs it.
	withWorker = []sqlcv2.V2RunActiveStatus{sqlcv2.V2RunActiveStatusASSIGNED, sqlcv2.V2RunActiveStatusRUNNING}
)

var taskRules = map[taskWrite]taskRule{
	taskStart:           {from: assigned, to: toRunning},
	taskReport:          {from: withWorker, to: toFinal},
	taskFinalize:        {to: toFinal},
	taskSpawnFromWorker: {from: withWorker, to: toSame},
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
	case toRunning:
		t.status = sqlcv2.V2RunActiveStatusRUNNING
	case toFinal:
		delete(s.tasks, id)
	}

	return nil
}

// lockedDurable is a durable log row as the write read it, moved on by the ops accepted so far.
type lockedDurable struct {
	invocation int32
	latestNode int64
}

// extendLog checks a write that appends entries to the task's durable log, up to node: the current
// invocation, after latestNode, the log's end as the caller read it.
func (s *lockedRows) extendLog(id uuid.UUID, invocation int32, latestNode, node int64) error {
	d, ok := s.durables[id]

	if !ok {
		return refused(codeTaskNotActive, "durable task %s is not active", id)
	}

	if d.invocation != invocation {
		return refused(codeStaleInvocation, "durable task %s is on invocation %d, not %d", id, d.invocation, invocation)
	}

	if d.latestNode != latestNode {
		return refused(codeDurableLogMoved, "durable task %s log is at node %d, not %d", id, d.latestNode, latestNode)
	}

	d.latestNode = node

	return nil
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
