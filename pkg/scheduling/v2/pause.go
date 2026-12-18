package v2

import (
	"time"

	"github.com/google/uuid"

	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// CancelReasonPausedQueueTTL: the task stayed queued under a paused definition past the pause's
// queue TTL.
const CancelReasonPausedQueueTTL = "paused_queue_ttl"

// versionPause is a definition version's pause state as of the log event that last set it. A
// snapshot's state is as of event 0, so every event read after it is newer.
type versionPause struct {
	eventID int64
	paused  bool
	at      time.Time
	ttl     time.Duration
}

// setPause keeps the newer of the state the version has and p: pause events apply in any order.
func (s *scheduler) setPause(versionID uuid.UUID, p versionPause) {
	if cur, ok := s.pauses[versionID]; ok && p.eventID <= cur.eventID {
		return
	}

	if s.pauses == nil {
		s.pauses = make(map[uuid.UUID]versionPause)
	}

	s.pauses[versionID] = p
}

func (s *scheduler) loadPauses(paused []repov2.PausedTaskVersion) {
	for _, v := range paused {
		s.setPause(v.ID, versionPause{paused: true, at: v.PausedAt, ttl: v.QueueTTL})
	}
}

func (s *scheduler) taskVersionPaused(row repov2.EventRow, h repov2.TaskVersionPausedHeader) {
	for _, id := range h.VersionIDs {
		s.setPause(id, versionPause{eventID: row.ID, paused: h.Paused, at: h.At, ttl: h.QueueTTL})
	}
}

// held: the task's definition is paused, so it stays queued.
func (s *scheduler) held(t *task) bool {
	return s.pauses[t.versionID].paused
}

// pausedExpired cancels the queued tasks of paused definitions that have been queued past the
// pause's queue TTL, counted from the later of the task's creation and the pause. It returns when
// the next of the others expires.
func (s *scheduler) pausedExpired(now time.Time) ([]repov2.Cancel, time.Time) {
	// no paused version has a queue TTL: nothing can expire, and the walk below is over every task
	// in memory, so it is not worth starting
	if !s.pauseExpires() {
		return nil, time.Time{}
	}

	var out []repov2.Cancel
	var wakeAt time.Time

	expiring := func(t *task) bool {
		return t.state == taskQueued && t.pending == nil && s.held(t) && s.pauses[t.versionID].ttl > 0
	}

	for _, t := range inOrder(s.tasks, expiring) {
		p := s.pauses[t.versionID]
		deadline := later(p.at, idTime(t.id)).Add(p.ttl)

		if now.Before(deadline) {
			wakeAt = earliest(wakeAt, deadline)
			continue
		}

		out = append(out, s.cancelFor(t, CancelReasonPausedQueueTTL))
	}

	return out, wakeAt
}

// pauseExpires: some version is paused with a queue TTL, so a queued task of it can expire.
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

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}

	return b
}
