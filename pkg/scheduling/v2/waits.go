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

// waitKey is a durable task's wait: the entry of its log the wait is.
type waitKey struct {
	task uuid.UUID
	node int64
}

func compareWaitKeys(a, b waitKey) int {
	return cmp.Or(bytes.Compare(a.task[:], b.task[:]), cmp.Compare(a.node, b.node))
}

type waitCondition struct {
	repov2.WaitCondition
	satisfied bool
	// event is the user event that satisfied it, for one on a user event
	event *repov2.WaitEvent
}

// actionCreate is what a durable wait's result is keyed under, as v1's is.
const actionCreate = string(sqlcv2.V2WaitActionCREATE)

// wait is a durable task's wait on sleeps and user events. It is satisfied once each of its
// or-groups has a satisfied condition.
type wait struct {
	key        waitKey
	conditions []*waitCondition
	// registeredBy is the event that registered it: a wait satisfied after that is done
	registeredBy int64
	// pending is the decision to satisfy it, until its event is read back
	pending *pending
}

func (w *wait) ready() bool {
	return everyGroupSatisfied(w.conditions)
}

// everyGroupSatisfied: each or-group of the conditions has a satisfied condition.
func everyGroupSatisfied(conds []*waitCondition) bool {
	satisfied := enumerables.ToSet(enumerables.Filter(conds, func(c *waitCondition) bool { return c.satisfied }), orGroupOf)

	return !slices.ContainsFunc(conds, func(c *waitCondition) bool { return !enumerables.HasKey(satisfied, c.OrGroupID) })
}

func orGroupOf(c *waitCondition) uuid.UUID {
	return c.OrGroupID
}

// events are the user events that satisfied conditions of the wait.
func (w *wait) events() []repov2.WaitEvent {
	matched := enumerables.Filter(w.conditions, func(c *waitCondition) bool {
		return c.satisfied && c.event != nil
	})

	if len(matched) == 0 {
		return nil
	}

	return enumerables.Map(matched, func(c *waitCondition) repov2.WaitEvent { return *c.event })
}

// result is what the worker gets, v1's shape: the data of each satisfied condition under its
// readable key.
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

// sleeping: every condition is a sleep, so the wait can be left in the database until its first
// sleep is within the horizon.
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

// timer is a sleep condition's deadline. A timer whose wait is gone is skipped when it fires.
type timer struct {
	until     time.Time
	key       waitKey
	condition int
}

type timers []timer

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

func (s *scheduler) waitOf(k waitKey) *wait {
	return s.waits[k.task][k.node]
}

// holdWait takes a wait into memory unless it is held already, was satisfied, or only sleeps past
// the horizon (it is read from the database when the horizon reaches it).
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

	for _, c := range w.conditions {
		if c.Matched != nil {
			c.satisfied, c.event = true, c.Matched
		}
	}

	if w.ready() {
		s.ready[w.key] = w
	}

	for i, c := range w.conditions {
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

	if nodes, ok := s.waits[k.task]; ok {
		delete(nodes, k.node)

		if len(nodes) == 0 {
			delete(s.waits, k.task)
		}
	}
}

// dropWaits forgets a final task's waits: the final event deleted their conditions.
func (s *scheduler) dropWaits(task uuid.UUID) {
	for node := range s.waits[task] {
		s.dropWait(waitKey{task: task, node: node})
	}
}

func (s *scheduler) entryCreated(row repov2.EventRow, h repov2.DurableEntryHeader) {
	// the task that registered the wait is still there to have it satisfied
	if _, held := s.tasks[row.TopicID]; h.Kind != repov2.DurableEntryKindWait || !held {
		return
	}

	s.holdWait(&wait{
		key:          waitKey{task: row.TopicID, node: h.NodeID},
		registeredBy: row.ID,
		conditions:   enumerables.Map(h.Conditions, func(c repov2.WaitCondition) *waitCondition { return &waitCondition{WaitCondition: c} }),
	})
}

// entrySatisfied reads back a wait's satisfaction: the wait is done, and its worker is told.
func (s *scheduler) entrySatisfied(row repov2.EventRow, h repov2.DurableEntryHeader) {
	s.restoreOnEntry(row.TopicID)

	if h.Kind != repov2.DurableEntryKindWait {
		return
	}

	k := waitKey{task: row.TopicID, node: h.NodeID}

	s.dropWait(k)
	s.waitTombstones[k] = max(s.waitTombstones[k], row.ID)

	s.unrouted = append(s.unrouted, delivery{
		Waiter:  repov2.Waiter{TaskID: row.TopicID, NodeID: h.NodeID},
		byTask:  row.TopicID,
		status:  h.Status,
		chunkID: row.ChunkID,
		eventID: row.ID,
		order:   h.Order,
	})
}

// userEvent satisfies the conditions on the event's key of every wait held, each registered before
// it: a wait registered after is not held yet.
func (s *scheduler) userEvent(row repov2.EventRow, h repov2.UserEventHeader) {
	for _, k := range slices.SortedFunc(maps.Keys(s.eventWaits[h.Key]), compareWaitKeys) {
		w := s.waitOf(k)

		if w == nil || w.pending != nil {
			continue
		}

		for _, c := range w.conditions {
			if c.Kind != sqlcv2.V2WaitKindUSEREVENT || c.EventKey != h.Key || c.satisfied {
				continue
			}

			if c.EventScope != "" && c.EventScope != scopeOf(h.Scope) {
				continue
			}

			// the header has the payload when the event was ingested after a wait filtering its key
			if c.Expression != "" && (h.Payload == nil || !repov2.EventMatches(context.Background(), c.Expression, h.Payload)) {
				continue
			}

			c.satisfied = true
			c.event = &repov2.WaitEvent{Action: actionCreate, ReadableDataKey: c.ReadableDataKey, ChunkID: row.ChunkID, TopicID: row.TopicID, EventID: row.ID}
		}

		if w.ready() {
			s.ready[k] = w
		}
	}
}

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

// waitRow is a condition as the database has it.
type waitRow struct {
	task         uuid.UUID
	node         int64
	kind         sqlcv2.V2WaitKind
	action       string
	orGroupID    uuid.UUID
	key          string
	expression   string
	eventKey     string
	eventScope   string
	matched      *repov2.WaitEvent
	sleepUntil   *time.Time
	registeredAt time.Time
	lastEventID  int64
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

// extendWaits takes the waits read for [s.waitsUntil, until) into memory. Read and applied with no
// event applied in between, so a wait registered meanwhile is in the rows or comes after them.
func (s *scheduler) extendWaits(rows []waitRow, until time.Time) {
	s.waitsUntil = until
	s.loadWaits(rows)
}

// wake satisfies the waits whose sleeps are due and decides on every satisfied wait not decided on
// yet, or whose decision was not written.
func (s *scheduler) wake(now time.Time) []repov2.WaitSatisfied {
	for len(s.timers) > 0 && !s.timers[0].until.After(now) {
		t := heap.Pop(&s.timers).(timer)
		w := s.waitOf(t.key)

		if w == nil {
			continue
		}

		w.conditions[t.condition].satisfied = true

		if w.ready() {
			s.ready[w.key] = w
		}
	}

	keys := make([]waitKey, 0, len(s.ready))

	for k, w := range s.ready {
		if w.pending == nil {
			keys = append(keys, k)
		}
	}

	slices.SortFunc(keys, compareWaitKeys)

	out := make([]repov2.WaitSatisfied, 0, len(keys))

	for _, k := range keys {
		w := s.ready[k]
		w.pending = &pending{kind: pendingSatisfy}
		out = append(out, repov2.WaitSatisfied{TaskID: k.task, NodeID: k.node, Result: w.result(), Events: w.events()})
	}

	return out
}

// nextSleep is when the earliest held sleep ends, zero for none.
func (s *scheduler) nextSleep() time.Time {
	if len(s.timers) == 0 {
		return time.Time{}
	}

	return s.timers[0].until
}

// matchedOf is the past event a lookback satisfied the condition with, if any.
func matchedOf(chunkID pgtype.Int8, topicID *uuid.UUID, eventID pgtype.Int8, action, key string) *repov2.WaitEvent {
	if !chunkID.Valid || topicID == nil || !eventID.Valid {
		return nil
	}

	return &repov2.WaitEvent{Action: action, ReadableDataKey: key, ChunkID: chunkID.Int64, TopicID: *topicID, EventID: eventID.Int64}
}

// scopeOf is the scope a user event was pushed with, "" for none.
func scopeOf(scope *string) string {
	if scope == nil {
		return ""
	}

	return *scope
}
