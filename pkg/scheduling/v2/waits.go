package v2

import (
	"bytes"
	"cmp"
	"container/heap"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/internal/enumerables"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// Durable waits on sleeps and user events. A wait is held in memory from its registration (or the
// snapshot) until its DURABLE_ENTRY_SATISFIED is read back. A wait on sleeps alone stays in the
// database until its first sleep is within the horizon.

// actionCreate is what a durable wait's result is keyed under, as in v1.
const actionCreate = string(sqlcv2.V2WaitActionCREATE)

func compareWaitKeys(a, b waitKey) int {
	return cmp.Or(bytes.Compare(a.task[:], b.task[:]), cmp.Compare(a.node, b.node))
}

func newWait(k waitKey, registeredBy int64, conditions []repov2.WaitCondition) *wait {
	return &wait{
		key:          k,
		registeredBy: registeredBy,
		conditions:   enumerables.Map(conditions, func(c repov2.WaitCondition) *waitCondition { return &waitCondition{WaitCondition: c} }),
	}
}

func (s *scheduler) waitOf(k waitKey) *wait {
	return s.waits[k.task][k.node]
}

// holdWait takes a wait into memory unless it is held already, was satisfied, or only sleeps past
// the horizon.
func (s *scheduler) holdWait(w *wait) {
	if s.waitOf(w.key) != nil {
		return
	}

	// a node registered again after its satisfaction is a durable task reset running it anew
	if satisfiedBy, done := s.waitTombstones[w.key]; done {
		if satisfiedBy > w.registeredBy {
			return
		}

		delete(s.waitTombstones, w.key)
	}

	if w.sleeping() && !w.firstSleep().Before(s.waitsUntil) {
		return
	}

	if s.waits[w.key.task] == nil {
		s.waits[w.key.task] = make(map[int64]*wait)
	}

	s.waits[w.key.task][w.key.node] = w

	for i, c := range w.conditions {
		if c.Matched != nil {
			c.satisfied, c.event, c.recorded = true, c.Matched, true
		}

		if c.SleepUntil != nil {
			heap.Push(&s.timers, timer{until: *c.SleepUntil, key: w.key, condition: i})
		}

		if c.Kind == sqlcv2.V2WaitKindUSEREVENT {
			if s.eventWaits[c.EventKey] == nil {
				s.eventWaits[c.EventKey] = make(map[waitKey]struct{})
			}

			s.eventWaits[c.EventKey][w.key] = struct{}{}
		}
	}

	s.markIfReady(w)
}

func (s *scheduler) dropWait(k waitKey) {
	if w := s.waitOf(k); w != nil {
		for _, c := range w.conditions {
			if c.Kind != sqlcv2.V2WaitKindUSEREVENT {
				continue
			}

			delete(s.eventWaits[c.EventKey], k)

			if len(s.eventWaits[c.EventKey]) == 0 {
				delete(s.eventWaits, c.EventKey)
			}
		}
	}

	delete(s.ready, k)
	delete(s.unrecorded, k)

	if nodes, ok := s.waits[k.task]; ok {
		delete(nodes, k.node)

		if len(nodes) == 0 {
			delete(s.waits, k.task)
		}
	}
}

// dropWaits forgets a final task's waits: its final event deleted their conditions.
func (s *scheduler) dropWaits(task uuid.UUID) {
	for node := range s.waits[task] {
		s.dropWait(waitKey{task: task, node: node})
	}
}

// markIfReady queues the wait for satisfyWaits once each of its or-groups has a satisfied
// condition.
func (s *scheduler) markIfReady(w *wait) {
	satisfied := make(map[uuid.UUID]bool)

	for _, c := range w.conditions {
		satisfied[c.OrGroupID] = satisfied[c.OrGroupID] || c.satisfied
	}

	if !slices.Contains(slices.Collect(maps.Values(satisfied)), false) {
		s.ready[w.key] = w
	}
}

// userEvent satisfies the conditions on the event's key of every wait held: a wait registered
// after the event is not held yet.
func (s *scheduler) userEvent(row repov2.EventRow, h repov2.UserEventHeader) {
	for _, k := range slices.SortedFunc(maps.Keys(s.eventWaits[h.Key]), compareWaitKeys) {
		w := s.waitOf(k)

		if w == nil || w.satisfying {
			continue
		}

		for _, c := range w.conditions {
			if c.Kind != sqlcv2.V2WaitKindUSEREVENT || c.EventKey != h.Key || c.satisfied {
				continue
			}

			if c.EventScope != "" && c.EventScope != scopeOf(h.Scope) {
				continue
			}

			// the header carries the payload when a wait filtering the key existed at ingest
			if c.Expression != "" && (h.Payload == nil || !repov2.EventMatches(context.Background(), c.Expression, h.Payload)) {
				continue
			}

			c.satisfied = true
			c.event = &repov2.WaitEvent{Action: actionCreate, ReadableDataKey: c.ReadableDataKey, ChunkID: row.ChunkID, TopicID: row.TopicID, EventID: row.ID}
			s.unrecorded[k] = w
		}

		s.markIfReady(w)
	}
}

// satisfyWaits fires the sleeps that are due and decides on every ready wait not decided on yet.
func (s *scheduler) satisfyWaits(now time.Time, d *decisions) {
	for len(s.timers) > 0 && !s.timers[0].until.After(now) {
		t := heap.Pop(&s.timers).(timer)

		if w := s.waitOf(t.key); w != nil {
			w.conditions[t.condition].satisfied = true
			s.markIfReady(w)
		}
	}

	for _, k := range slices.SortedFunc(maps.Keys(s.ready), compareWaitKeys) {
		w := s.ready[k]

		if w.satisfying {
			continue
		}

		w.satisfying = true
		d.Waits = append(d.Waits, repov2.WaitSatisfied{TaskID: k.task, NodeID: k.node, Result: w.result(), Events: w.events()})
	}

	// a satisfied wait's write deletes its rows, so only a wait that stays open records a match
	for _, k := range slices.SortedFunc(maps.Keys(s.unrecorded), compareWaitKeys) {
		if _, ready := s.ready[k]; ready {
			continue
		}

		s.recordMatches(s.unrecorded[k], d)
	}
}

// recordMatches decides a WAIT_CONDITION_MATCHED for each or-group of the wait that a user event
// satisfied and the database has no match for: a scheduler taking over replays only from its
// checkpoint, past the event, and would otherwise hold the group open forever.
func (s *scheduler) recordMatches(w *wait, d *decisions) {
	inDB := make(map[uuid.UUID]bool)
	deciding := make(map[uuid.UUID]bool)

	for _, c := range w.conditions {
		inDB[c.OrGroupID] = inDB[c.OrGroupID] || c.recorded
		deciding[c.OrGroupID] = deciding[c.OrGroupID] || c.recording
	}

	for _, c := range w.conditions {
		if !c.satisfied || c.event == nil || c.Kind != sqlcv2.V2WaitKindUSEREVENT || inDB[c.OrGroupID] || deciding[c.OrGroupID] {
			continue
		}

		c.recording = true
		deciding[c.OrGroupID] = true

		d.Matches = append(d.Matches, repov2.WaitMatched{
			TaskID:          w.key.task,
			NodeID:          w.key.node,
			OrGroupID:       c.OrGroupID,
			Action:          cmp.Or(c.Action, actionCreate),
			ReadableDataKey: c.ReadableDataKey,
			EventKey:        c.EventKey,
			Event:           *c.event,
		})
	}

	if !slices.ContainsFunc(w.conditions, func(c *waitCondition) bool {
		return c.satisfied && c.event != nil && c.Kind == sqlcv2.V2WaitKindUSEREVENT && !inDB[c.OrGroupID]
	}) {
		delete(s.unrecorded, w.key)
	}
}

// conditionMatched reads back a WAIT_CONDITION_MATCHED: the database has the group's match.
func (s *scheduler) conditionMatched(row repov2.EventRow, h repov2.WaitConditionMatchedHeader) {
	w := s.waitOf(waitKey{task: row.TopicID, node: h.NodeID})

	if w == nil {
		return
	}

	for _, c := range w.conditions {
		if c.OrGroupID == h.OrGroupID && c.event != nil && c.event.EventID == h.EventID {
			c.recorded, c.recording = true, false
		}
	}
}

// nextSleep is when the earliest held sleep ends, zero for none.
func (s *scheduler) nextSleep() time.Time {
	if len(s.timers) == 0 {
		return time.Time{}
	}

	return s.timers[0].until
}

// events are the user events that satisfied conditions of the wait.
func (w *wait) events() []repov2.WaitEvent {
	var out []repov2.WaitEvent

	for _, c := range w.conditions {
		if c.satisfied && c.event != nil {
			out = append(out, *c.event)
		}
	}

	return out
}

// result is what the worker gets, in v1's shape: each satisfied sleep's data under its readable
// key.
func (w *wait) result() []byte {
	byKey := make(map[string][]map[string]any)

	for _, c := range w.conditions {
		if c.satisfied && c.Kind == sqlcv2.V2WaitKindSLEEP {
			byKey[c.ReadableDataKey] = append(byKey[c.ReadableDataKey], map[string]any{"sleep_duration": c.SleepFor})
		}
	}

	out := map[string]any{}

	if len(byKey) > 0 {
		out[actionCreate] = byKey
	}

	body, _ := json.Marshal(out)

	return body
}

// sleeping: every condition is a sleep.
func (w *wait) sleeping() bool {
	return !slices.ContainsFunc(w.conditions, func(c *waitCondition) bool { return c.Kind != sqlcv2.V2WaitKindSLEEP })
}

func (w *wait) firstSleep() time.Time {
	var first time.Time

	for _, c := range w.conditions {
		if c.SleepUntil != nil {
			first = earliest(first, *c.SleepUntil)
		}
	}

	return first
}

// Loading waits from the database.

func waitRowOf(row *sqlcv2.ListWaitConditionsByNamespaceRow) waitRow {
	return waitRow{
		task:         row.TaskID,
		node:         row.DurableNodeID.Int64,
		kind:         row.Kind,
		action:       string(row.Action),
		orGroupID:    row.OrGroupID,
		key:          row.ReadableDataKey,
		expression:   row.Expression.String,
		eventKey:     row.EventKey.String,
		eventScope:   row.EventScope.String,
		matched:      matchedOf(row.MatchedChunkID, row.MatchedTopicID, row.MatchedEventID, string(row.Action), row.ReadableDataKey),
		sleepUntil:   timePtr(row.SleepUntil),
		registeredAt: row.RegisteredAt.Time,
		lastEventID:  row.LastEventID,
	}
}

// matchedOf is the past event a lookback satisfied the condition with, if any.
func matchedOf(chunkID pgtype.Int8, topicID *uuid.UUID, eventID pgtype.Int8, action, key string) *repov2.WaitEvent {
	if !chunkID.Valid || topicID == nil || !eventID.Valid {
		return nil
	}

	return &repov2.WaitEvent{Action: action, ReadableDataKey: key, ChunkID: chunkID.Int64, TopicID: *topicID, EventID: eventID.Int64}
}

// loadWaits takes the waits of the rows into memory, a wait's conditions in row order.
func (s *scheduler) loadWaits(rows []waitRow) {
	var order []waitKey

	byKey := make(map[waitKey]*wait)

	for _, r := range rows {
		k := waitKey{task: r.task, node: r.node}
		w, ok := byKey[k]

		if !ok {
			w = &wait{key: k, registeredBy: r.lastEventID}
			byKey[k] = w
			order = append(order, k)
		}

		c := repov2.WaitCondition{Kind: r.kind, Action: r.action, ReadableDataKey: r.key, OrGroupID: r.orGroupID, Expression: r.expression, EventKey: r.eventKey, EventScope: r.eventScope, Matched: r.matched, SleepUntil: r.sleepUntil}

		if r.sleepUntil != nil {
			// the duration as v1 reports it; the worker's own spelling is in the registering event
			c.SleepFor = fmt.Sprintf("%ds", int64(r.sleepUntil.Sub(r.registeredAt).Round(time.Second)/time.Second))
		}

		w.conditions = append(w.conditions, &waitCondition{WaitCondition: c})
	}

	for _, k := range order {
		s.holdWait(byKey[k])
	}
}

// waitsDue is the window of sleeps to read into memory, once the horizon has moved on by half its
// length since the last read.
func (s *scheduler) waitsDue(now time.Time) (from, until time.Time, due bool) {
	if s.waitHorizon <= 0 || now.Add(s.waitHorizon/2).Before(s.waitsUntil) {
		return time.Time{}, time.Time{}, false
	}

	return s.waitsUntil, now.Add(s.waitHorizon), true
}

// extendWaits takes in the waits read for [waitsUntil, until). The caller reads and applies them
// with no event applied in between, so a wait registered meanwhile is in the rows or after them.
func (s *scheduler) extendWaits(rows []waitRow, until time.Time) {
	s.waitsUntil = until
	s.loadWaits(rows)
}

// timers is a heap ordered by deadline, then by wait.

func (h timers) Len() int { return len(h) }
func (h timers) Less(i, j int) bool {
	if !h[i].until.Equal(h[j].until) {
		return h[i].until.Before(h[j].until)
	}

	return compareWaitKeys(h[i].key, h[j].key) < 0
}
func (h timers) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *timers) Push(x any)   { *h = append(*h, x.(timer)) }
func (h *timers) Pop() any {
	old := *h
	t := old[len(old)-1]
	*h = old[:len(old)-1]

	return t
}

// scopeOf is the scope a user event was pushed with, "" for none.
func scopeOf(scope *string) string {
	if scope == nil {
		return ""
	}

	return *scope
}
