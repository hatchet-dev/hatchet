package v2

import (
	"time"

	"github.com/google/uuid"

	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// taskEvicted gives up the slot of the invocation its worker evicted: the task waits, on no
// worker, until its log moves on.
func (s *scheduler) taskEvicted(t *task, h repov2.TaskEvictedHeader) {
	s.release(t)
	s.dequeue(t)
	t.state = taskEvicted
	// stays in s.assigned: the execution deadline still runs (TestEvictedTaskStillTimesOut)
	t.workerID, t.processID = uuid.Nil, uuid.Nil
	t.acked, t.suspect = false, false
	// the execution deadline still runs: an evicted task that would not finish in time fails then
	t.ackBy = time.Time{}

	if h.Restore {
		s.restores[t.id] = struct{}{}
	}
}

// restoreOnEntry restores an evicted task once an entry of its log is satisfied: its next
// invocation replays the log up to the entry and goes on from there.
func (s *scheduler) restoreOnEntry(task uuid.UUID) {
	if t, ok := s.tasks[task]; ok && t.state == taskEvicted {
		s.restores[task] = struct{}{}
	}
}

// restored decides on the evicted tasks to restore.
func (s *scheduler) restored() []repov2.Requeue {
	var out []repov2.Requeue

	for id := range s.restores {
		t, ok := s.tasks[id]

		if !ok || t.state != taskEvicted {
			delete(s.restores, id)
			continue
		}

		// kept until its TASK_REQUEUED is read: a restore that was not written is decided again
		if t.pending != nil {
			continue
		}

		s.markPending(t, pendingRequeue)
		out = append(out, repov2.Requeue{TaskID: id, Attempt: t.attempt, Reason: repov2.RequeueEvicted})
	}

	return out
}
