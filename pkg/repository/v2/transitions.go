package v2

import (
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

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

func (e *guardError) Error() string {
	return fmt.Sprintf("%s (SQLSTATE %s)", e.msg, e.code)
}

func refused(code, format string, args ...any) error {
	return &guardError{code: code, msg: fmt.Sprintf(format, args...)}
}

// assignedTo refuses a worker's report when the task is assigned to another worker; a nil worker
// (the report named none) is not checked. A task that is not active is left to task to refuse.
func (s *lockedRows) assignedTo(id uuid.UUID, worker *uuid.UUID) error {
	t, ok := s.tasks[id]

	if worker == nil || !ok {
		return nil
	}

	if t.worker == nil || *t.worker != *worker {
		return refused(codeTaskOtherWorker, "task %s is not assigned to worker %s", id, worker)
	}

	return nil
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
