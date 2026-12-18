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

func (r *viewController) RegisterWait(ctx context.Context, tenantID uuid.UUID, namespace string, parent DurableSpawn, nodeID int64, conditions []WaitCondition, at time.Time) error {
	return r.registerWait(ctx, tenantID, namespace, parent, nodeID, nodeID-1, conditions, false, at)
}

// RearmWait registers again a wait of the task's log that a replaying invocation found
// unsatisfied, with its original conditions and deadlines; the log does not move. The or-groups
// satisfied since its registration are not waited on again: the write reads them from the log
// under the task's durable row lock (the caller's view of the log may be stale), appends their
// events again after the registering one, so that the node's history above its registration
// stays whole, and gives only the open groups conditions. A wait satisfied meanwhile registers
// nothing: its result is delivered as any satisfied entry's.
func (r *viewController) RearmWait(ctx context.Context, tenantID uuid.UUID, namespace string, parent DurableSpawn, nodeID, latestNode int64, conditions []WaitCondition, at time.Time) error {
	return r.registerWait(ctx, tenantID, namespace, parent, nodeID, latestNode, conditions, true, at)
}

func (r *viewController) registerWait(ctx context.Context, tenantID uuid.UUID, namespace string, parent DurableSpawn, nodeID, latestNode int64, conditions []WaitCondition, rearm bool, at time.Time) error {
	entry := DurableEntryHeader{NodeID: nodeID, InvocationCount: parent.InvocationCount, Kind: DurableEntryKindWait, TaskID: parent.TaskID, Conditions: conditions, Key: WaitEntryKey(conditions)}

	return r.registerWaitEntry(ctx, tenantID, namespace, parent, latestNode, entry, rearm, at)
}

func (r *viewController) registerWaitEntry(ctx context.Context, tenantID uuid.UUID, namespace string, parent DurableSpawn, latestNode int64, entry DurableEntryHeader, rearm bool, at time.Time) error {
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

	var (
		started bool
		// satisfied are the or-groups satisfied since the registration a rearm repeats, with their
		// contributions, read under the durable row lock; done: the wait completed meanwhile
		satisfied map[uuid.UUID]json.RawMessage
		done      bool
	)

	if rearm {
		// the durable row is locked, so no satisfaction of the wait commits while this reads (the
		// pass locks it first); the read is on the pool, one round trip of its own, on this rare path
		op.prepare = func(ctx context.Context, _ sqlcv2.DBTX, _ *lockedRows) error {
			topic, _, err := r.readDurableTopic(ctx, tenantID, parent.TaskID)

			if err != nil {
				return err
			}

			e, ok := topic.entries[entry.NodeID]

			if !ok {
				return fmt.Errorf("durable task %s has no entry at node %d to register again", parent.TaskID, entry.NodeID)
			}

			done, satisfied = e.Satisfied, e.SatisfiedGroups

			return nil
		}
	}

	op.guard = func(s *lockedRows) error {
		if done {
			return refused(codeTaskNotActive, "the wait of durable task %s at node %d is satisfied already", parent.TaskID, entry.NodeID)
		}

		var err error
		started, err = s.extend(parent, latestNode, entry.NodeID)

		return err
	}

	op.queue = func(_ *lockedRows, p *Pipeline, w *wakeup) error {
		if err := r.queueEntry(ctx, p, w, place, parent, latestNode, entry, started); err != nil {
			return err
		}

		// the conditions of the open groups: a row exists while its group is open
		open := slices.DeleteFunc(slices.Clone(entry.Conditions), func(c WaitCondition) bool {
			_, satisfiedBefore := satisfied[c.OrGroupID]
			return satisfiedBefore
		})

		if len(open) == 0 {
			return fmt.Errorf("every or-group of the wait of durable task %s at node %d is satisfied, yet the wait is not", parent.TaskID, entry.NodeID)
		}

		rows := make([]sqlcv2.InsertWaitConditionOfParams, 0, len(open))

		for _, c := range open {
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

		// the rows point at the registering event: inserted before anything else takes an id
		r.queries.InsertWaitConditionOf(ctx, p.DB(), rows)

		// the satisfied groups' events again, above the registering one and the rows' pointer, each
		// with its contribution: the node's history above its registration stays whole
		for _, g := range sortedGroups(satisfied) {
			header := DurableEntryHeader{NodeID: entry.NodeID, OrGroupID: g, Kind: DurableEntryKindWait, TaskID: parent.TaskID, ChunkID: place.ChunkID}

			if err := w.append(ctx, r.log, p, parent.TaskID, EventKindDurableEntrySatisfied, header, satisfied[g]); err != nil {
				return err
			}

			r.queries.UpdateDurableTaskPointer(ctx, p.DB(), []sqlcv2.UpdateDurableTaskPointerParams{{
				EventSequence: place.EventSequence,
				ChunkID:       place.ChunkID,
				TaskID:        parent.TaskID,
			}})
		}

		return nil
	}

	// a refusal (another invocation, or a log extended since) comes back as is: IsStaleInvocation
	err = r.one(ctx, tenantID, place, op)

	// a wait satisfied since the caller read the log registers nothing, and that is not an error
	if err != nil && done && isGuardError(err) {
		return nil
	}

	return err
}

// lookbackCandidates bounds the past events read for a condition with an expression, each of whose
// payloads is read to evaluate it.
const lookbackCandidates = 100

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
