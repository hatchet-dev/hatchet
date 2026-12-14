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

// action is what the condition does once its wait is satisfied: a durable wait's create, or a DAG
// step's gate's queue, skip or cancel.
func (c *waitCondition) action() string {
	return cmp.Or(c.Action, actionCreate)
}

// actionCreate is a durable wait's action, which its conditions leave unset.
const actionCreate = string(sqlcv2.V2WaitActionCREATE)

// wait is a durable task's wait on sleeps and user events, or a DAG step's condition gate. It is
// satisfied once each or-group of one of its actions has a satisfied condition.
type wait struct {
	key        waitKey
	conditions []*waitCondition
	// action is what satisfied it, once it is
	action string
	// pending is the decision to satisfy it, until its event is read back
	pending *pending
}

// waitActions are the actions a wait takes, in the order they win: a gate's whose actions are
// satisfied at once, then a durable wait's one.
var waitActions = append(slices.Clone(repov2.GateActions), actionCreate)

// ready: an action of the wait is satisfied, which becomes the wait's.
func (w *wait) ready() bool {
	byAction := enumerables.GroupBy(w.conditions, (*waitCondition).action)

	for _, action := range waitActions {
		if conds, ok := byAction[action]; ok && everyGroupSatisfied(conds) {
			w.action = action
			return true
		}
	}

	return false
}

// everyGroupSatisfied: each or-group of the conditions has a satisfied condition.
func everyGroupSatisfied(conds []*waitCondition) bool {
	satisfied := enumerables.ToSet(enumerables.Filter(conds, func(c *waitCondition) bool { return c.satisfied }), orGroupOf)

	return !slices.ContainsFunc(conds, func(c *waitCondition) bool { return !enumerables.HasKey(satisfied, c.OrGroupID) })
}

func orGroupOf(c *waitCondition) uuid.UUID {
	return c.OrGroupID
}

// events are the user events that satisfied conditions of the wait's action.
func (w *wait) events() []repov2.WaitEvent {
	matched := enumerables.Filter(w.conditions, func(c *waitCondition) bool {
		return c.satisfied && c.event != nil && c.action() == w.action
	})

	if len(matched) == 0 {
		return nil
	}

	return enumerables.Map(matched, func(c *waitCondition) repov2.WaitEvent { return *c.event })
}

// result is what the worker gets, v1's shape: the data of each satisfied condition under its
// readable key, under the action the conditions take.
func (w *wait) result() []byte {
	byKey := make(map[string][]map[string]any)

	for _, c := range w.conditions {
		if c.satisfied && c.Kind == sqlcv2.V2WaitKindSLEEP && c.action() == w.action {
			byKey[c.ReadableDataKey] = append(byKey[c.ReadableDataKey], map[string]any{"sleep_duration": c.SleepFor})
		}
	}

	out := map[string]any{}

	if len(byKey) > 0 {
		out[w.action] = byKey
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

	if _, done := s.waitTombstones[w.key]; done {
		return
	}

	if w.sleeping() && !w.firstSleep().Before(s.waitsUntil) {
		return
	}

	if s.waits[w.key.task] == nil {
		s.waits[w.key.task] = make(map[int64]*wait)
	}

	s.waits[w.key.task][w.key.node] = w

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
	if h.DAG {
		s.dagStepCreated(row, h)
	}

	if h.Kind != repov2.DurableEntryKindWait || !s.waiting(row, h) {
		return
	}

	s.holdWait(&wait{
		key:        waitKey{task: row.TopicID, node: h.NodeID},
		conditions: enumerables.Map(h.Conditions, func(c repov2.WaitCondition) *waitCondition { return &waitCondition{WaitCondition: c} }),
	})
}

// waiting: whoever registered the wait is still there to have it satisfied, a DAG run not ended
// since or a task held and not final.
func (s *scheduler) waiting(row repov2.EventRow, h repov2.DurableEntryHeader) bool {
	if h.DAG {
		return !s.finished(row.TopicID, row.ID)
	}

	_, held := s.tasks[row.TopicID]

	return held
}

// entrySatisfied reads back a wait's satisfaction: the wait is done, and its worker is told.
func (s *scheduler) entrySatisfied(row repov2.EventRow, h repov2.DurableEntryHeader) {
	if h.DAG {
		s.dagStepSatisfied(row, h)
	}

	if h.Kind != repov2.DurableEntryKindWait {
		return
	}

	k := waitKey{task: row.TopicID, node: h.NodeID}

	s.dropWait(k)
	s.waitTombstones[k] = max(s.waitTombstones[k], row.ID)

	// a gate's satisfaction moves its run, which has no worker to tell
	if h.DAG {
		return
	}

	s.unrouted = append(s.unrouted, delivery{
		Waiter:  repov2.Waiter{TaskID: row.TopicID, NodeID: h.NodeID},
		byTask:  row.TopicID,
		status:  cmp.Or(h.Status, string(repov2.TaskFinalStatusCompleted)),
		chunkID: row.ChunkID,
		eventID: row.ID,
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

			// the header has the payload when the event was ingested after a wait filtering its key
			if c.Expression != "" && (h.Payload == nil || !repov2.EventMatches(context.Background(), c.Expression, h.Payload)) {
				continue
			}

			c.satisfied = true
			c.event = &repov2.WaitEvent{Action: c.action(), ReadableDataKey: c.ReadableDataKey, ChunkID: row.ChunkID, TopicID: row.TopicID, EventID: row.ID}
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
		sleepUntil:   timePtr(row.SleepUntil),
		registeredAt: row.RegisteredAt.Time,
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
	sleepUntil   *time.Time
	registeredAt time.Time
}

// loadWaits takes the waits of the rows into memory, a wait's conditions in row order.
func (s *scheduler) loadWaits(rows []waitRow) {
	var order []waitKey

	byKey := make(map[waitKey]*wait)

	for _, r := range rows {
		k := waitKey{task: r.task, node: r.node}
		w, ok := byKey[k]

		if !ok {
			w = &wait{key: k}
			byKey[k] = w
			order = append(order, k)
		}

		c := repov2.WaitCondition{Kind: r.kind, Action: r.action, ReadableDataKey: r.key, OrGroupID: r.orGroupID, Expression: r.expression, EventKey: r.eventKey, SleepUntil: r.sleepUntil}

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
// yet, or whose decision was not read back in time.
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
		if w.pending == nil || w.pending.due(now, s.pendingTimeout) {
			keys = append(keys, k)
		}
	}

	slices.SortFunc(keys, compareWaitKeys)

	out := make([]repov2.WaitSatisfied, 0, len(keys))

	for _, k := range keys {
		w := s.ready[k]
		w.pending = &pending{kind: pendingSatisfy, at: now}
		ws := repov2.WaitSatisfied{TaskID: k.task, NodeID: k.node, Result: w.result(), Events: w.events()}

		if run, ok := s.dags[k.task]; ok {
			ws.DAG, ws.Action = true, w.action

			if g, ok := run.conds[k.node]; ok {
				ws.Step = g.step
			}
		}

		out = append(out, ws)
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
