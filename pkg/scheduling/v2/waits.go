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
// or-groups has a satisfied condition. The groups are satisfied one at a time: a condition that
// fires decides its group, whose DURABLE_ENTRY_SATISFIED deletes the group's conditions from the
// database, so that a row exists iff its group is open and a scheduler loading the rows holds the
// wait with its open groups alone. The event of the last open group completes the wait.
type wait struct {
	key        waitKey
	conditions []*waitCondition
	// registeredBy is the event that registered it: a wait satisfied after that is done. For a
	// wait held from the rows, the rows' pointer, in chunk
	registeredBy int64
	chunk        int64
	// historyInLog: a group's contribution is in the log alone, which the pass reads on
	// completion: the wait was held from the database's rows after a group was satisfied, or a
	// group's event was read back without the firing that produced it (a rearm's copy)
	historyInLog bool
	// done are the groups whose DURABLE_ENTRY_SATISFIED was read back; pending the groups decided
	// on, until their event is read back
	done    map[uuid.UUID]bool
	pending map[uuid.UUID]*pending
}

func newWait(key waitKey, registeredBy int64) *wait {
	return &wait{key: key, registeredBy: registeredBy, done: make(map[uuid.UUID]bool), pending: make(map[uuid.UUID]*pending)}
}

// ready: every or-group held has a satisfied condition, so the next group decided completes the
// wait.
func (w *wait) ready() bool {
	return everyGroupSatisfied(w.conditions, w.done)
}

// everyGroupSatisfied: each or-group of the conditions has a satisfied condition, or is done.
func everyGroupSatisfied(conds []*waitCondition, done map[uuid.UUID]bool) bool {
	satisfied := enumerables.ToSet(enumerables.Filter(conds, func(c *waitCondition) bool { return c.satisfied }), orGroupOf)

	return !slices.ContainsFunc(conds, func(c *waitCondition) bool { return !done[c.OrGroupID] && !enumerables.HasKey(satisfied, c.OrGroupID) })
}

func orGroupOf(c *waitCondition) uuid.UUID {
	return c.OrGroupID
}

// groupSatisfied: the group has a satisfied condition or is done.
func (w *wait) groupSatisfied(g uuid.UUID) bool {
	return w.done[g] || slices.ContainsFunc(w.conditions, func(c *waitCondition) bool { return c.OrGroupID == g && c.satisfied })
}

// open: a condition of the group can still fire.
func (w *wait) open(g uuid.UUID) bool {
	return !w.groupSatisfied(g)
}

// groups are the or-groups held, in condition order.
func (w *wait) groups() []uuid.UUID {
	var out []uuid.UUID

	for _, c := range w.conditions {
		if !slices.Contains(out, c.OrGroupID) {
			out = append(out, c.OrGroupID)
		}
	}

	return out
}

// satisfiedGroups are the or-groups with a satisfied condition in memory: those whose
// contribution result and events carry.
func (w *wait) satisfiedGroups() []uuid.UUID {
	return enumerables.Filter(w.groups(), func(g uuid.UUID) bool {
		return slices.ContainsFunc(w.conditions, func(c *waitCondition) bool { return c.OrGroupID == g && c.satisfied })
	})
}

// decidable are the groups with a satisfied condition whose event is neither decided on nor read
// back, in condition order.
func (w *wait) decidable() []uuid.UUID {
	return enumerables.Filter(w.groups(), func(g uuid.UUID) bool {
		return !w.done[g] && w.pending[g] == nil && w.groupSatisfied(g)
	})
}

// events are the user events that satisfied conditions of the wait: of the group named, or of
// every group with nil.
func (w *wait) events(group *uuid.UUID) []repov2.WaitEvent {
	matched := enumerables.Filter(w.conditions, func(c *waitCondition) bool {
		return c.satisfied && c.event != nil && (group == nil || c.OrGroupID == *group)
	})

	if len(matched) == 0 {
		return nil
	}

	return enumerables.Map(matched, func(c *waitCondition) repov2.WaitEvent { return *c.event })
}

// result is what the worker gets, v1's shape: the data of each satisfied condition under its
// readable key; of the group named, or of every group with nil.
func (w *wait) result(group *uuid.UUID) []byte {
	byKey := make(map[string][]map[string]any)

	for _, c := range w.conditions {
		if c.satisfied && c.Kind == sqlcv2.V2WaitKindSLEEP && (group == nil || c.OrGroupID == *group) {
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
		if c.Matched != nil && w.open(c.OrGroupID) {
			c.satisfied, c.event = true, c.Matched
		}
	}

	if len(w.decidable()) > 0 {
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

			s.forgetEventKey(c.EventKey, k)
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

func (s *scheduler) forgetEventKey(key string, k waitKey) {
	delete(s.eventWaits[key], k)

	if len(s.eventWaits[key]) == 0 {
		delete(s.eventWaits, key)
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

	w := newWait(waitKey{task: row.TopicID, node: h.NodeID}, row.ID)
	w.chunk = row.ChunkID
	w.conditions = enumerables.Map(h.Conditions, func(c repov2.WaitCondition) *waitCondition { return &waitCondition{WaitCondition: c} })

	s.holdWait(w)
}

// entrySatisfied reads back a wait's satisfaction. One of its or-groups is done, with others still
// open: the group can fire nothing more. The last group's: the wait is done, and its worker is told.
func (s *scheduler) entrySatisfied(row repov2.EventRow, h repov2.DurableEntryHeader) {
	if h.PartialWait() {
		s.groupDone(waitKey{task: row.TopicID, node: h.NodeID}, h.OrGroupID, row.ID)
		return
	}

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

// groupDone marks an or-group of a held wait done: its conditions are gone from the database, and
// the keys only it listened on are forgotten. A group of a wait not held is nothing: the wait was
// loaded without the group's rows, or is done. An event below the wait's registration is an
// earlier registration's (a reset ran the node anew) and nothing to this one.
func (s *scheduler) groupDone(k waitKey, g uuid.UUID, eventID int64) {
	w := s.waitOf(k)

	if w == nil || eventID < w.registeredBy {
		return
	}

	// the group's data is in the event alone when this scheduler saw no condition of it fire
	if !slices.Contains(w.satisfiedGroups(), g) {
		w.historyInLog = true
	}

	w.done[g] = true
	delete(w.pending, g)

	for _, c := range w.conditions {
		if c.Kind != sqlcv2.V2WaitKindUSEREVENT || c.OrGroupID != g {
			continue
		}

		shared := slices.ContainsFunc(w.conditions, func(o *waitCondition) bool {
			return o.Kind == sqlcv2.V2WaitKindUSEREVENT && o.EventKey == c.EventKey && !w.done[o.OrGroupID]
		})

		if !shared {
			s.forgetEventKey(c.EventKey, k)
		}
	}

	if len(w.decidable()) == 0 {
		delete(s.ready, k)
	}
}

// userEvent satisfies, in every wait held with a condition on the event's key, one condition of
// each open group that matches: the group is decided on the next pass. A wait registered after
// the event is not held yet.
func (s *scheduler) userEvent(row repov2.EventRow, h repov2.UserEventHeader) {
	for _, k := range slices.SortedFunc(maps.Keys(s.eventWaits[h.Key]), compareWaitKeys) {
		w := s.waitOf(k)

		if w == nil {
			continue
		}

		for _, c := range w.conditions {
			if c.Kind != sqlcv2.V2WaitKindUSEREVENT || c.EventKey != h.Key || !w.open(c.OrGroupID) {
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

		if len(w.decidable()) > 0 {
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
		chunkID:      row.ChunkID,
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
	// lastEventID and chunkID point at the event that registered the wait
	lastEventID int64
	chunkID     int64
}

// loadWaits takes the waits of the rows into memory, a wait's conditions in row order. The rows
// are the open groups' conditions: a group satisfied before has none, and its contribution is in
// the log, which the pass reads when the wait completes (historyInLog).
func (s *scheduler) loadWaits(rows []waitRow) {
	var order []waitKey

	byKey := make(map[waitKey]*wait)

	for _, r := range rows {
		k := waitKey{task: r.task, node: r.node}
		w, ok := byKey[k]

		if !ok {
			w = newWait(k, r.lastEventID)
			w.chunk, w.historyInLog = r.chunkID, true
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

// wake satisfies the sleeps that are due, one per open group, and decides on every satisfied group
// not decided on yet, or whose decision was not written: one decision per group, the last of a
// wait whose every group is satisfied completing it.
func (s *scheduler) wake(now time.Time) []repov2.WaitSatisfied {
	for len(s.timers) > 0 && !s.timers[0].until.After(now) {
		t := heap.Pop(&s.timers).(timer)
		w := s.waitOf(t.key)

		if w == nil {
			continue
		}

		c := w.conditions[t.condition]

		if !w.open(c.OrGroupID) {
			continue
		}

		c.satisfied = true
		s.ready[w.key] = w
	}

	keys := make([]waitKey, 0, len(s.ready))

	for k, w := range s.ready {
		if len(w.decidable()) > 0 {
			keys = append(keys, k)
		}
	}

	slices.SortFunc(keys, compareWaitKeys)

	out := make([]repov2.WaitSatisfied, 0, len(keys))

	for _, k := range keys {
		w := s.ready[k]
		groups := w.decidable()
		complete := w.ready()

		for i, g := range groups {
			w.pending[g] = &pending{kind: pendingSatisfy}

			ws := repov2.WaitSatisfied{TaskID: k.task, NodeID: k.node, OrGroupID: g, HistoryInLog: w.historyInLog, RegisteredBy: w.registeredBy, RegisteredChunkID: w.chunk}

			if complete && i == len(groups)-1 {
				// the whole result: every group whose firing this scheduler saw, the pass reads the rest
				ws.Complete, ws.Result, ws.Events, ws.Groups = true, w.result(nil), w.events(nil), w.satisfiedGroups()
			} else {
				ws.Result, ws.Events, ws.Groups = w.result(&g), w.events(&g), []uuid.UUID{g}
			}

			out = append(out, ws)
		}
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
