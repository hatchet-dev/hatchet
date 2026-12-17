package v2

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

var versionA = id(4, 1)

func createdOf(eventID int64, task, version uuid.UUID) repov2.EventRow {
	return row(eventID, task, repov2.EventKindTaskCreated, map[string]any{"task_version_id": version, "action_id": "a", "queue": "a", "priority": 1, "slot_type": repov2.SlotTypeDefault})
}

func versionPaused(eventID int64, paused bool, at time.Time, ttl time.Duration, versions ...uuid.UUID) repov2.EventRow {
	return row(eventID, id(9, int(eventID)), repov2.EventKindTaskVersionPaused, map[string]any{"version_ids": versions, "paused": paused, "at": at, "queue_ttl": ttl})
}

func TestPausedVersionHoldsItsTasksUntilResumed(t *testing.T) {
	s := withWorker()
	other := id(4, 2)

	s.apply(versionPaused(5, true, t0, 0, versionA))
	s.apply(createdOf(10, taskID(1), versionA))
	s.apply(createdOf(11, taskID(2), other))

	d := s.pass(t0)
	require.Equal(t, []uuid.UUID{taskID(2)}, assignedTasks(d))
	require.Empty(t, d.Cancels, "no queue TTL: the held task waits however long")

	s.apply(versionPaused(20, false, t0, 0, versionA))
	require.Equal(t, []uuid.UUID{taskID(1)}, assignedTasks(s.pass(t0)))
}

func TestPauseEventsApplyInAnyOrder(t *testing.T) {
	s := withWorker()

	// the resume is newer than the pause, so reading the pause after it changes nothing
	s.apply(versionPaused(20, false, t0, 0, versionA))
	s.apply(versionPaused(5, true, t0, 0, versionA))
	s.apply(createdOf(10, taskID(1), versionA))

	require.Equal(t, []uuid.UUID{taskID(1)}, assignedTasks(s.pass(t0)))
}

func TestPausedTaskIsCancelledPastTheQueueTTL(t *testing.T) {
	s := withWorker()

	s.apply(versionPaused(5, true, t0, time.Second, versionA))
	s.apply(createdOf(10, taskID(1), versionA))

	d := s.pass(t0)
	require.Empty(t, d.Assignments)
	require.Empty(t, d.Cancels)
	require.Equal(t, t0.Add(time.Second), d.wakeAt, "the pass wakes when the TTL runs out")

	d = s.pass(t0.Add(time.Second))
	require.Equal(t, []uuid.UUID{taskID(1)}, cancelledTasks(d))
	require.Equal(t, CancelReasonPausedQueueTTL, d.Cancels[0].Reason)
}

func TestSnapshotPausesHoldUntilANewerResume(t *testing.T) {
	s := withWorker()
	s.loadPauses([]repov2.PausedTaskVersion{{ID: versionA, PausedAt: t0}})
	s.apply(createdOf(10, taskID(1), versionA))

	require.Empty(t, s.pass(t0).Assignments)

	s.apply(versionPaused(1, false, t0, 0, versionA))
	require.Equal(t, []uuid.UUID{taskID(1)}, assignedTasks(s.pass(t0)))
}
