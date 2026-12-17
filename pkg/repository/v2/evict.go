package v2

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// EvictTask gives up a waiting durable task's worker and slot for the invocation its worker
// evicted. It reports false for an invocation that is no longer the task's, or a task that is no
// longer with a worker: there is nothing of it left to evict. A task that waits on nothing is
// restored at once, since nothing would move its log on.
func (r *viewController) EvictTask(ctx context.Context, tenantID, taskID uuid.UUID, invocation int32, reason string) (bool, error) {
	runs, err := r.LookupRuns(ctx, tenantID, []uuid.UUID{taskID})

	if err != nil {
		return false, err
	}

	// a task past retention has nothing to give up: the worker is told it was evicted, and lets go
	if len(runs) == 0 {
		return true, nil
	}

	place, err := r.partitions.Resolve(ctx, tenantID, runs[0].Namespace)

	if err != nil {
		return false, err
	}

	header := TaskEvictedHeader{InvocationCount: invocation, Reason: reason, At: time.Now()}
	op := &writeOp{locks: locks{tasks: []uuid.UUID{taskID}, durables: []uuid.UUID{taskID}}}

	// read under the durable row's lock, which every satisfaction of the task's entries takes: a
	// satisfaction is either counted out here or comes after the eviction and restores it
	op.prepare = func(ctx context.Context, db sqlcv2.DBTX, _ *lockedRows) error {
		open, err := r.queries.CountWaitConditionsForTask(ctx, db, taskID)
		header.Restore = open == 0

		return err
	}

	op.guard = func(s *lockedRows) error {
		if err := s.durable(taskID, durableComplete, invocation, 0, 0); err != nil {
			return err
		}

		if t, ok := s.tasks[taskID]; ok {
			header.Attempt = t.attempt
		}

		return s.task(taskID, taskEvict, nil)
	}

	op.queue = func(_ *lockedRows, p *Pipeline, w *wakeup) error {
		if err := w.append(ctx, r.log, p, taskID, EventKindTaskEvicted, header, nil); err != nil {
			return err
		}

		r.queries.UpdateActiveTaskEvicted(ctx, p.DB(), []sqlcv2.UpdateActiveTaskEvictedParams{{
			EventSequence: place.EventSequence,
			ChunkID:       place.ChunkID,
			ID:            taskID,
		}})

		return nil
	}

	err = r.one(ctx, tenantID, place, op)

	if IsStaleInvocation(err) || IsTaskNotActive(err) {
		return false, nil
	}

	return err == nil, err
}

// RestoreTask queues an evicted durable task again on its next attempt, whose invocation replays
// its log. It reports false for a task that is not evicted.
func (r *viewController) RestoreTask(ctx context.Context, tenantID, taskID uuid.UUID) (bool, error) {
	runs, err := r.LookupRuns(ctx, tenantID, []uuid.UUID{taskID})

	if err != nil || len(runs) == 0 {
		return false, err
	}

	place, err := r.partitions.Resolve(ctx, tenantID, runs[0].Namespace)

	if err != nil {
		return false, err
	}

	var attempt int32

	op := &writeOp{locks: locks{tasks: []uuid.UUID{taskID}}}

	op.guard = func(s *lockedRows) error {
		if t, ok := s.tasks[taskID]; ok {
			attempt = t.attempt
		}

		return s.task(taskID, taskRestore, nil)
	}

	op.queue = func(_ *lockedRows, p *Pipeline, w *wakeup) error {
		return r.queueRestored(ctx, p, w, place, Requeue{TaskID: taskID, Attempt: attempt, Reason: RequeueEvicted}, time.Now())
	}

	err = r.one(ctx, tenantID, place, op)

	if IsTaskNotActive(err) {
		return false, nil
	}

	return err == nil, err
}

// queueRestored appends the TASK_REQUEUED that restores an evicted task, and its projection.
func (r *viewController) queueRestored(ctx context.Context, p *Pipeline, w *wakeup, place Placement, q Requeue, at time.Time) error {
	header := TaskRequeuedHeader{AbandonedAttempt: q.Attempt, Reason: RequeueEvicted, At: at}

	if err := w.append(ctx, r.log, p, q.TaskID, EventKindTaskRequeued, header, nil); err != nil {
		return err
	}

	r.queries.UpdateActiveTaskRestored(ctx, p.DB(), []sqlcv2.UpdateActiveTaskRestoredParams{{
		EventSequence: place.EventSequence,
		ChunkID:       place.ChunkID,
		ID:            q.TaskID,
	}})

	return nil
}
