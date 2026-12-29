package dispatcher

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
)

func deliverSatisfiedEntry(t *testing.T, d *DispatcherServiceImpl, tenantId, taskId uuid.UUID, nodeId, satisfiedOrder int64) {
	t.Helper()
	require.NoError(t, d.DeliverSatisfiedDurableEventLogEntry(tenantId, taskId, 1, 0, nodeId, []byte("{}"), &satisfiedOrder, false, nil))
}

func TestOrderedReleaseResumesAfterStreamReconnect(t *testing.T) {
	d := newTestDispatcher()
	tenantId, taskId := uuid.New(), uuid.New()
	key := durableInvocationsKey{tenantId: tenantId, taskId: taskId}
	releaseKey := orderedReleaseKey{taskExternalId: taskId, invocationCount: 1}

	var delivered []int64
	newSession := func() *durableTaskInvocation {
		return &durableTaskInvocation{
			tenantId: tenantId,
			l:        d.l,
			sendFn: func(resp *contracts.DurableTaskResponse) error {
				delivered = append(delivered, resp.GetEntryCompleted().GetRef().GetNodeId())
				return nil
			},
		}
	}

	d.durableInvocations.Store(key, newSession())
	deliverSatisfiedEntry(t, d, tenantId, taskId, 1, 1)
	require.Equal(t, []int64{1}, delivered)

	reconnected := newSession()
	d.durableInvocations.Store(key, reconnected)

	deliverSatisfiedEntry(t, d, tenantId, taskId, 3, 3)
	deliverSatisfiedEntry(t, d, tenantId, taskId, 2, 2)
	require.Equal(t, []int64{1}, delivered)

	require.NoError(t, reconnected.resumeOrderedRelease(releaseKey, 1))
	require.Equal(t, []int64{1, 2, 3}, delivered)
	require.Empty(t, reconnected.timedOutOrderedReleases(0))

	require.NoError(t, reconnected.resumeOrderedRelease(releaseKey, 2))
	deliverSatisfiedEntry(t, d, tenantId, taskId, 4, 4)
	require.Equal(t, []int64{1, 2, 3, 4}, delivered)
}

func TestIdleReleasesArePrunedAndPurgesAreThrottled(t *testing.T) {
	d := newTestDispatcher()
	tenantId, taskId := uuid.New(), uuid.New()
	session := &durableTaskInvocation{tenantId: tenantId, l: d.l, sendFn: func(*contracts.DurableTaskResponse) error { return nil }}
	d.durableInvocations.Store(durableInvocationsKey{tenantId: tenantId, taskId: taskId}, session)

	// a finished invocation never announces itself, so its release has to age out
	deliverSatisfiedEntry(t, d, tenantId, taskId, 1, 1)
	require.Len(t, session.releases, 1)
	makeReleasesIdle := func() {
		for _, rel := range session.releases {
			rel.lastActivityAt = time.Now().Add(-durableReleaseIdleTTL - time.Second)
		}
	}

	// a task that waits longer than the TTL must keep its place in the satisfied order
	makeReleasesIdle()
	session.keepReleaseOfWaitingTask(orderedReleaseKey{taskExternalId: taskId, invocationCount: 1})
	session.pruneIdleReleases(durableReleaseIdleTTL)
	deliverSatisfiedEntry(t, d, tenantId, taskId, 2, 2)
	require.Empty(t, session.timedOutOrderedReleases(0))

	makeReleasesIdle()
	session.pruneIdleReleases(durableReleaseIdleTTL)
	require.Empty(t, session.releases)

	// worker_status arrives on every callback registration; purge at most once per interval
	require.True(t, session.releasePurgeDue())
	require.False(t, session.releasePurgeDue())
	session.lastPurgeAt = time.Now().Add(-durableReleasePurgeInterval)
	require.True(t, session.releasePurgeDue())
}

func TestOrderedReleaseHoldTimeoutRestartsOnEveryRelease(t *testing.T) {
	d := newTestDispatcher()
	tenantId, taskId := uuid.New(), uuid.New()
	session := &durableTaskInvocation{tenantId: tenantId, l: d.l, sendFn: func(*contracts.DurableTaskResponse) error { return nil }}
	d.durableInvocations.Store(durableInvocationsKey{tenantId: tenantId, taskId: taskId}, session)

	const timeout = time.Minute
	holdStartedBeforeTimeout := func() {
		for _, rel := range session.releases {
			rel.waitingForNextOrderSince = time.Now().Add(-timeout - time.Second)
		}
	}

	deliverSatisfiedEntry(t, d, tenantId, taskId, 1, 1)
	deliverSatisfiedEntry(t, d, tenantId, taskId, 50, 50)

	holdStartedBeforeTimeout()
	deliverSatisfiedEntry(t, d, tenantId, taskId, 2, 2)
	require.Empty(t, session.timedOutOrderedReleases(timeout), "an in-order release must restart the hold timeout")

	holdStartedBeforeTimeout()
	require.Len(t, session.timedOutOrderedReleases(timeout), 1, "a gap with no releases must still time out")
}
