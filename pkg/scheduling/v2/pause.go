package v2

import (
	"time"

	"github.com/google/uuid"
)

// Paused task definitions: a paused version's tasks stay queued, and are cancelled once queued
// past the pause's queue TTL.

// setPause keeps the newer of the version's state and p, so pause events apply in any order.
func (s *scheduler) setPause(versionID uuid.UUID, p versionPause) {
	if cur, ok := s.pauses[versionID]; ok && p.eventID <= cur.eventID {
		return
	}

	s.pauses[versionID] = p
}

func (s *scheduler) paused(t *task) bool {
	return s.pauses[t.versionID].paused
}

// cancelExpiredPauses cancels the tasks queued under a paused version past its queue TTL, counted
// from the later of the task's creation and the pause.
func (s *scheduler) cancelExpiredPauses(now time.Time, d *decisions) {
	// the scan below is of every task in memory, and with no pause under a TTL it finds nothing
	if !s.pauseExpires() {
		return
	}

	expiring := func(t *task) bool {
		return t.state == taskQueued && t.pending == pendingNone && s.paused(t) && s.pauses[t.versionID].ttl > 0
	}

	for _, t := range inOrder(s.tasks, expiring) {
		p := s.pauses[t.versionID]
		deadline := latest(p.at, idTime(t.id)).Add(p.ttl)

		if now.Before(deadline) {
			d.wakeBy(deadline)
			continue
		}

		d.Cancels = append(d.Cancels, s.cancel(t, CancelReasonPausedQueueTTL))
	}
}

func (s *scheduler) pauseExpires() bool {
	for _, p := range s.pauses {
		if p.paused && p.ttl > 0 {
			return true
		}
	}

	return false
}

// idTime is when a task was created: its id is a UUIDv7.
func idTime(id uuid.UUID) time.Time {
	sec, nsec := id.Time().UnixTime()

	return time.Unix(sec, nsec)
}
