package v2

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

// lookbackCandidates bounds the past events read for a condition with an expression, each of whose
// payloads is read to evaluate it.
const lookbackCandidates = 100

// WaitSatisfied is the scheduler satisfying a durable task's wait on sleeps and user events: Result
// is the body of its DURABLE_ENTRY_SATISFIED, what the worker gets.
type WaitSatisfied struct {
	TaskID uuid.UUID
	NodeID int64
	Result []byte
	// Events are the user events that satisfied conditions, whose payloads the result gets
	Events []WaitEvent
}

// WaitMatched is the scheduler recording that a user event satisfied a condition of a wait that
// stays open, so a scheduler taking over has the condition's or-group satisfied.
type WaitMatched struct {
	TaskID    uuid.UUID
	NodeID    int64
	OrGroupID uuid.UUID
	// Action, ReadableDataKey and EventKey are the condition's, which the row is found by
	Action          string
	ReadableDataKey string
	EventKey        string
	Event           WaitEvent
}

// WaitEvent is a user event that satisfied a wait's condition.
type WaitEvent struct {
	Action          string
	ReadableDataKey string
	ChunkID         int64
	TopicID         uuid.UUID
	EventID         int64
}

// Durable waits on sleeps and user events, as the database keeps them: registering a wait, the
// scheduler's two writes on it (satisfied, condition matched) with their guards, and the read of
// the sleeps a scheduler's horizon reaches.

func (r *viewController) RegisterWait(ctx context.Context, tenantID uuid.UUID, namespace string, parent DurableSpawn, nodeID int64, conditions []WaitCondition, at time.Time) error {
	return r.registerWait(ctx, tenantID, namespace, parent, nodeID, nodeID-1, conditions, at)
}

// RearmWait registers again a wait of the task's log that a replaying invocation found
// unsatisfied, with its original conditions and deadlines; the log does not move.
func (r *viewController) RearmWait(ctx context.Context, tenantID uuid.UUID, namespace string, parent DurableSpawn, nodeID, latestNode int64, conditions []WaitCondition, at time.Time) error {
	return r.registerWait(ctx, tenantID, namespace, parent, nodeID, latestNode, conditions, at)
}

func (r *viewController) registerWait(ctx context.Context, tenantID uuid.UUID, namespace string, parent DurableSpawn, nodeID, latestNode int64, conditions []WaitCondition, at time.Time) error {
	entry := DurableEntryHeader{NodeID: nodeID, InvocationCount: parent.InvocationCount, Kind: DurableEntryKindWait, TaskID: parent.TaskID, Conditions: conditions, Key: WaitEntryKey(conditions)}

	return r.registerWaitEntry(ctx, tenantID, namespace, parent, latestNode, entry, at)
}

func (r *viewController) registerWaitEntry(ctx context.Context, tenantID uuid.UUID, namespace string, parent DurableSpawn, latestNode int64, entry DurableEntryHeader, at time.Time) error {
	ctx, span := telemetry.NewSpan(ctx, "v2-ingest-register-wait")
	defer span.End()

	if len(entry.Conditions) == 0 {
		return errors.New("a wait needs at least one condition")
	}

	place, err := r.partitions.Resolve(ctx, tenantID, namespace)

	if err != nil {
		return err
	}

	// the entry's key was computed without the matches, so a replay of the wait still finds it
	if entry.Conditions, err = r.lookBack(ctx, place, entry.Conditions); err != nil {
		return err
	}

	op := &writeOp{locks: extendLocks(parent)}

	var started bool

	op.guard = func(s *lockedRows) error {
		var err error
		started, err = s.extend(parent, latestNode, entry.NodeID)

		return err
	}

	op.queue = func(_ *lockedRows, p *Pipeline, w *wakeup) error {
		if err := r.queueEntry(ctx, p, w, place, parent, latestNode, entry, started); err != nil {
			return err
		}

		rows := make([]sqlcv2.InsertWaitConditionOfParams, 0, len(entry.Conditions))

		for _, c := range entry.Conditions {
			row := sqlcv2.InsertWaitConditionOfParams{
				TenantID:          tenantID,
				TenantNamespaceID: place.TenantNamespaceID,
				TaskID:            parent.TaskID,
				DurableNodeID:     entry.NodeID,
				Kind:              c.Kind,
				Action:            sqlcv2.V2WaitAction(cmp.Or(c.Action, string(sqlcv2.V2WaitActionCREATE))),
				OrGroupID:         c.OrGroupID,
				ReadableDataKey:   c.ReadableDataKey,
				RegisteredAt:      pgtype.Timestamptz{Time: at, Valid: true},
				EventSequence:     place.EventSequence,
				ChunkID:           place.ChunkID,
			}

			if c.Expression != "" {
				row.Expression = pgtype.Text{String: c.Expression, Valid: true}
			}

			if c.EventKey != "" {
				row.EventKey = pgtype.Text{String: c.EventKey, Valid: true}
			}

			if c.EventScope != "" {
				row.EventScope = pgtype.Text{String: c.EventScope, Valid: true}
			}

			if m := c.Matched; m != nil {
				row.MatchedChunkID = pgtype.Int8{Int64: m.ChunkID, Valid: true}
				row.MatchedTopicID = &m.TopicID
				row.MatchedEventID = pgtype.Int8{Int64: m.EventID, Valid: true}
			}

			if c.SleepUntil != nil {
				row.SleepUntil = pgtype.Timestamptz{Time: *c.SleepUntil, Valid: true}
			}

			rows = append(rows, row)
		}

		r.queries.InsertWaitConditionOf(ctx, p.DB(), rows)

		return nil
	}

	// a refusal (another invocation, or a log extended since) comes back as is: IsStaleInvocation
	return r.one(ctx, tenantID, place, op)
}

// lookBack satisfies the conditions that ask for a lookback with the newest event on their key since
// their instant, if there is one.
func (r *viewController) lookBack(ctx context.Context, place Placement, conditions []WaitCondition) ([]WaitCondition, error) {
	out := slices.Clone(conditions)

	for i := range out {
		c := &out[i]

		if c.Kind != sqlcv2.V2WaitKindUSEREVENT || c.Since == nil || c.Matched != nil {
			continue
		}

		lim := int32(1)

		if c.Expression != "" {
			lim = lookbackCandidates
		}

		rows, err := r.queries.ListLookbackEvents(ctx, r.pool, sqlcv2.ListLookbackEventsParams{
			TenantNamespaceID: place.TenantNamespaceID,
			Key:               c.EventKey,
			SinceID:           uuidV7Floor(*c.Since),
			Scope:             pgtype.Text{String: c.EventScope, Valid: c.EventScope != ""},
			Lim:               lim,
		})

		if err != nil {
			return nil, fmt.Errorf("could not read the events a wait looks back on: %w", err)
		}

		for _, e := range rows {
			if c.Expression != "" {
				_, body, err := r.ReadEvent(ctx, place.TenantNamespaceID, []int64{e.ChunkID}, e.ID, e.LastEventID)

				if err != nil {
					return nil, err
				}

				if !EventMatches(ctx, c.Expression, body) {
					continue
				}
			}

			c.Matched = &WaitEvent{Action: cmp.Or(c.Action, string(sqlcv2.V2WaitActionCREATE)), ReadableDataKey: c.ReadableDataKey, ChunkID: e.ChunkID, TopicID: e.ID, EventID: e.LastEventID}

			break
		}
	}

	return out, nil
}

// uuidV7Floor is the least UUIDv7 of the instant's millisecond: ids at or above it were minted then
// or later.
func uuidV7Floor(t time.Time) uuid.UUID {
	var u uuid.UUID

	var ms [8]byte

	binary.BigEndian.PutUint64(ms[:], uint64(max(t.UnixMilli(), 0)))

	// the 48-bit timestamp is the low six bytes of the millisecond count
	copy(u[:6], ms[2:])

	u[6] = 0x70
	u[8] = 0x80

	return u
}

// satisfyWait writes the wait's DURABLE_ENTRY_SATISFIED, which holds only while its conditions are
// still there: the task is not final and the wait was not satisfied already. The worker is told
// once the scheduler has read the event back.
func (ps *pass) satisfyWait(ctx context.Context, ws WaitSatisfied) (*writeOp, error) {
	result, err := ps.waitResult(ctx, ws)

	if err != nil {
		return nil, err
	}

	op := &writeOp{locks: locks{durables: []uuid.UUID{ws.TaskID}, waits: []waitNode{{taskID: ws.TaskID, nodeID: ws.NodeID}}}, quiet: true}

	op.guard = func(s *lockedRows) error {
		return s.satisfyWait(ws.TaskID, ws.NodeID)
	}

	op.queue = func(s *lockedRows, p *Pipeline, w *wakeup) error {
		header := DurableEntryHeader{NodeID: ws.NodeID, Order: s.nextSatisfiedOrder(ws.TaskID), Kind: DurableEntryKindWait, TaskID: ws.TaskID, Status: string(TaskFinalStatusCompleted), ChunkID: ps.Placement.ChunkID}

		if err := w.append(ctx, ps.vc.log, p, ws.TaskID, EventKindDurableEntrySatisfied, header, result); err != nil {
			return err
		}

		// its returned order is the header's, which the scheduler reads from the event
		ps.r.queries.UpdateDurableTaskEntrySatisfied(ctx, p.DB(), []sqlcv2.UpdateDurableTaskEntrySatisfiedParams{{
			EventSequence: ps.Placement.EventSequence,
			ChunkID:       ps.Placement.ChunkID,
			TaskID:        ws.TaskID,
		}})

		ps.r.queries.DeleteWaitNode(ctx, p.DB(), []sqlcv2.DeleteWaitNodeParams{{TaskID: ws.TaskID, NodeID: ws.NodeID}})

		return nil
	}

	return op, nil
}

// matchWait writes the WAIT_CONDITION_MATCHED, which holds only while the wait still has
// conditions: the task is not final and the wait was not satisfied.
func (ps *pass) matchWait(ctx context.Context, wm WaitMatched) *writeOp {
	op := &writeOp{locks: locks{durables: []uuid.UUID{wm.TaskID}, waits: []waitNode{{taskID: wm.TaskID, nodeID: wm.NodeID}}}, quiet: true}

	op.guard = func(s *lockedRows) error {
		return s.matchWait(wm.TaskID, wm.NodeID)
	}

	op.queue = func(_ *lockedRows, p *Pipeline, w *wakeup) error {
		header := WaitConditionMatchedHeader{
			NodeID:          wm.NodeID,
			OrGroupID:       wm.OrGroupID,
			Action:          wm.Action,
			ReadableDataKey: wm.ReadableDataKey,
			EventKey:        wm.EventKey,
			ChunkID:         wm.Event.ChunkID,
			TopicID:         wm.Event.TopicID,
			EventID:         wm.Event.EventID,
		}

		if err := w.append(ctx, ps.vc.log, p, wm.TaskID, EventKindWaitConditionMatched, header, nil); err != nil {
			return err
		}

		ps.r.queries.MarkWaitConditionMatched(ctx, p.DB(), []sqlcv2.MarkWaitConditionMatchedParams{{
			MatchedChunkID:  wm.Event.ChunkID,
			MatchedTopicID:  wm.Event.TopicID,
			MatchedEventID:  wm.Event.EventID,
			TaskID:          wm.TaskID,
			NodeID:          wm.NodeID,
			OrGroupID:       wm.OrGroupID,
			Action:          sqlcv2.V2WaitAction(wm.Action),
			ReadableDataKey: wm.ReadableDataKey,
			EventKey:        wm.EventKey,
		}})

		return nil
	}

	return op
}

// waitResult is the wait's result with the payload of each user event that satisfied it, in v1's
// shape: under the condition's action and readable key.
func (ps *pass) waitResult(ctx context.Context, ws WaitSatisfied) ([]byte, error) {
	if len(ws.Events) == 0 {
		return ws.Result, nil
	}

	out := make(map[string]map[string][]json.RawMessage)

	if len(ws.Result) > 0 {
		if err := json.Unmarshal(ws.Result, &out); err != nil {
			return nil, err
		}
	}

	for _, ev := range ws.Events {
		_, body, err := ps.r.views.ReadEvent(ctx, ps.Placement.TenantNamespaceID, []int64{ev.ChunkID}, ev.TopicID, ev.EventID)

		if err != nil {
			return nil, err
		}

		if len(body) == 0 {
			body = []byte("{}")
		}

		if out[ev.Action] == nil {
			out[ev.Action] = make(map[string][]json.RawMessage)
		}

		out[ev.Action][ev.ReadableDataKey] = append(out[ev.Action][ev.ReadableDataKey], body)
	}

	return json.Marshal(out)
}

// satisfyWait checks the scheduler's satisfaction of a wait: valid while the wait still has its
// conditions, which the satisfaction deletes.
func (s *lockedRows) satisfyWait(id uuid.UUID, node int64) error {
	if _, ok := s.durables[id]; !ok {
		return refused(codeTaskNotActive, "durable task %s is not active", id)
	}

	k := waitNode{taskID: id, nodeID: node}

	if !s.waits[k] {
		return refused(codeTaskNotActive, "durable task %s has no wait at node %d", id, node)
	}

	delete(s.waits, k)

	return nil
}

// matchWait checks a WAIT_CONDITION_MATCHED: valid while the wait has conditions. Unlike
// satisfyWait it leaves them, since a wait has one match per or-group.
func (s *lockedRows) matchWait(id uuid.UUID, node int64) error {
	if _, ok := s.durables[id]; !ok {
		return refused(codeTaskNotActive, "durable task %s is not active", id)
	}

	if !s.waits[waitNode{taskID: id, nodeID: node}] {
		return refused(codeTaskNotActive, "durable task %s has no wait at node %d", id, node)
	}

	return nil
}

func (r *schedulerRepository) ListWaitsDue(ctx context.Context, ns Namespace, from, until time.Time) ([]*sqlcv2.ListWaitsDueRow, error) {
	return r.queries.ListWaitsDue(ctx, r.pool, sqlcv2.ListWaitsDueParams{
		TenantID:          ns.TenantID,
		TenantNamespaceID: ns.ID,
		DueFrom:           pgtype.Timestamptz{Time: from, Valid: true},
		DueUntil:          pgtype.Timestamptz{Time: until, Valid: true},
	})
}
