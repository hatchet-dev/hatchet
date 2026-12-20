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
//
// The scheduler reaches the waits only through the waitTable methods in this file: register,
// satisfied, dropTask, the event handlers, decide, release and prune, plus load and extend for
// what is read from the database.

func newWaitTable(horizon time.Duration) *waitTable {
	return &waitTable{
		byTask:     make(map[uuid.UUID]map[int64]*wait),
		until:      noHorizon,
		horizon:    horizon,
		ready:      make(map[waitKey]*wait),
		unrecorded: make(map[waitKey]*wait),
		tombstones: make(map[waitKey]int64),
		byEventKey: make(map[string]map[waitKey]struct{}),
	}
}

// waitsLoadUntil is how far ahead a snapshot loads the sleeps.
func waitsLoadUntil(now time.Time, horizon time.Duration) time.Time {
	if horizon <= 0 {
		return noHorizon
	}

	return now.Add(horizon)
}

// onWaits is a handler of an event that only the waits care about.
func onWaits[H any](f func(*waitTable, repov2.EventRow, H)) handler {
	return on(func(s *scheduler, row repov2.EventRow, h H) { f(s.waits, row, h) })
}

// register holds a wait its DURABLE_ENTRY_CREATED registered.
func (wt *waitTable) register(k waitKey, registeredBy int64, conditions []repov2.WaitCondition) {
	wt.hold(newWait(k, registeredBy, conditions))
}

// satisfied reads back a wait's DURABLE_ENTRY_SATISFIED.
func (wt *waitTable) satisfied(k waitKey, eventID int64) {
	wt.drop(k)
	wt.tombstones[k] = max(wt.tombstones[k], eventID)
}

// prune forgets the tombstones no event can contradict any more.
func (wt *waitTable) prune(applied int64) {
	dropAtOrBelow(wt.tombstones, applied)
}

// release ends the decisions of a pass that were not written, to be decided again.
func (wt *waitTable) release() {
	for _, w := range wt.ready {
		w.satisfying = false
	}

	for _, w := range wt.unrecorded {
		for _, c := range w.conditions {
			c.recording = false
		}
	}
}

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

func (wt *waitTable) waitOf(k waitKey) *wait {
	return wt.byTask[k.task][k.node]
}

// hold takes a wait into memory unless it is held already, was satisfied, or only sleeps past
// the horizon.
func (wt *waitTable) hold(w *wait) {
	if wt.waitOf(w.key) != nil {
		return
	}

	// a node registered again after its satisfaction is a durable task reset running it anew
	if satisfiedBy, done := wt.tombstones[w.key]; done {
		if satisfiedBy > w.registeredBy {
			return
		}

		delete(wt.tombstones, w.key)
	}

	if w.sleeping() && !w.firstSleep().Before(wt.until) {
		return
	}

	if wt.byTask[w.key.task] == nil {
		wt.byTask[w.key.task] = make(map[int64]*wait)
	}

	wt.byTask[w.key.task][w.key.node] = w

	for i, c := range w.conditions {
		if c.Matched != nil {
			c.satisfied, c.event, c.recorded = true, c.Matched, true
		}

		if c.SleepUntil != nil {
			heap.Push(&wt.timers, timer{until: *c.SleepUntil, key: w.key, condition: i})
		}

		if c.Kind == sqlcv2.V2WaitKindUSEREVENT {
			if wt.byEventKey[c.EventKey] == nil {
				wt.byEventKey[c.EventKey] = make(map[waitKey]struct{})
			}

			wt.byEventKey[c.EventKey][w.key] = struct{}{}
		}
	}

	wt.markIfReady(w)
}

func (wt *waitTable) drop(k waitKey) {
	if w := wt.waitOf(k); w != nil {
		for _, c := range w.conditions {
			if c.Kind != sqlcv2.V2WaitKindUSEREVENT {
				continue
			}

			delete(wt.byEventKey[c.EventKey], k)

			if len(wt.byEventKey[c.EventKey]) == 0 {
				delete(wt.byEventKey, c.EventKey)
			}
		}
	}

	delete(wt.ready, k)
	delete(wt.unrecorded, k)

	if nodes, ok := wt.byTask[k.task]; ok {
		delete(nodes, k.node)

		if len(nodes) == 0 {
			delete(wt.byTask, k.task)
		}
	}
}

// dropTask forgets a final task's waits: its final event deleted their conditions.
func (wt *waitTable) dropTask(task uuid.UUID) {
	for node := range wt.byTask[task] {
		wt.drop(waitKey{task: task, node: node})
	}
}

// markIfReady queues the wait for decide once each of its or-groups has a satisfied
// condition.
func (wt *waitTable) markIfReady(w *wait) {
	satisfied := make(map[uuid.UUID]bool)

	for _, c := range w.conditions {
		satisfied[c.OrGroupID] = satisfied[c.OrGroupID] || c.satisfied
	}

	if !slices.Contains(slices.Collect(maps.Values(satisfied)), false) {
		wt.ready[w.key] = w
	}
}

// userEvent satisfies the conditions on the event's key of every wait held: a wait registered
// after the event is not held yet.
func (wt *waitTable) userEvent(row repov2.EventRow, h repov2.UserEventHeader) {
	for _, k := range slices.SortedFunc(maps.Keys(wt.byEventKey[h.Key]), compareWaitKeys) {
		w := wt.waitOf(k)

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
			wt.unrecorded[k] = w
		}

		wt.markIfReady(w)
	}
}

// decide fires the sleeps that are due and decides on every ready wait not decided on yet.
func (wt *waitTable) decide(now time.Time, d *decisions) {
	for len(wt.timers) > 0 && !wt.timers[0].until.After(now) {
		t := heap.Pop(&wt.timers).(timer)

		if w := wt.waitOf(t.key); w != nil {
			w.conditions[t.condition].satisfied = true
			wt.markIfReady(w)
		}
	}

	for _, k := range slices.SortedFunc(maps.Keys(wt.ready), compareWaitKeys) {
		w := wt.ready[k]

		if w.satisfying {
			continue
		}

		w.satisfying = true
		d.Waits = append(d.Waits, repov2.WaitSatisfied{TaskID: k.task, NodeID: k.node, Result: w.result(), Events: w.events()})
	}

	// a satisfied wait's write deletes its rows, so only a wait that stays open records a match
	for _, k := range slices.SortedFunc(maps.Keys(wt.unrecorded), compareWaitKeys) {
		if _, ready := wt.ready[k]; ready {
			continue
		}

		wt.recordMatches(wt.unrecorded[k], d)
	}

	d.wakeBy(wt.nextSleep())
}

// recordMatches decides a WAIT_CONDITION_MATCHED for each or-group of the wait that a user event
// satisfied and the database has no match for: a scheduler taking over replays only from its
// checkpoint, past the event, and would otherwise hold the group open forever.
func (wt *waitTable) recordMatches(w *wait, d *decisions) {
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
		delete(wt.unrecorded, w.key)
	}
}

// conditionMatched reads back a WAIT_CONDITION_MATCHED: the database has the group's match.
func (wt *waitTable) conditionMatched(row repov2.EventRow, h repov2.WaitConditionMatchedHeader) {
	w := wt.waitOf(waitKey{task: row.TopicID, node: h.NodeID})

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
func (wt *waitTable) nextSleep() time.Time {
	if len(wt.timers) == 0 {
		return time.Time{}
	}

	return wt.timers[0].until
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

// load takes the waits of the rows into memory, a wait's conditions in row order.
func (wt *waitTable) load(rows []waitRow) {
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
		wt.hold(byKey[k])
	}
}

// due is the window of sleeps to read into memory, once the horizon has moved on by half its
// length since the last read.
func (wt *waitTable) due(now time.Time) (from, until time.Time, due bool) {
	if wt.horizon <= 0 || now.Add(wt.horizon/2).Before(wt.until) {
		return time.Time{}, time.Time{}, false
	}

	return wt.until, now.Add(wt.horizon), true
}

// extend takes in the waits read for [until, the new until). The caller reads and applies them
// with no event applied in between, so a wait registered meanwhile is in the rows or after them.
func (wt *waitTable) extend(rows []waitRow, until time.Time) {
	wt.until = until
	wt.load(rows)
}

// extendWaits reads the waits the horizon has reached; on failure the next pass reads again.
func (m *namespaceManager) extendWaits(ctx context.Context, now time.Time) {
	from, until, due := m.sched.waits.due(now)

	if !due {
		return
	}

	rows, err := m.repo.Scheduler().ListWaitsDue(ctx, m.ns, from, until)

	if err != nil {
		if ctx.Err() == nil {
			m.log(m.l.Warn()).Err(err).Msg("v2 scheduler: could not read the waits due")
		}

		return
	}

	m.sched.waits.extend(enumerables.Map(rows, func(row *sqlcv2.ListWaitsDueRow) waitRow {
		return waitRowOf((*sqlcv2.ListWaitConditionsByNamespaceRow)(row))
	}), until)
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
