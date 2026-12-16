package v2

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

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

	p := NewPipeline()
	w := r.newWakeup(tenantID, place)

	if err := r.appendEntry(ctx, p, w, place, tenantID, parent, latestNode, entry); err != nil {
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

		if c.SleepUntil != nil {
			row.SleepUntil = pgtype.Timestamptz{Time: *c.SleepUntil, Valid: true}
		}

		rows = append(rows, row)
	}

	r.queries.InsertWaitConditionOf(ctx, p.DB(), rows)

	// a refused lock (another invocation, or a log extended since) comes back as is: IsStaleInvocation
	return r.run(ctx, p, w, nil)
}

// appendEntry appends a DURABLE_ENTRY_CREATED to a durable task's log, which the current
// invocation extends at latestNode, and the task's start report when the request carries it.
func (r *viewController) appendEntry(ctx context.Context, p *Pipeline, w *wakeup, place Placement, tenantID uuid.UUID, parent DurableSpawn, latestNode int64, entry DurableEntryHeader) error {
	if parent.StartedAt != nil {
		// the active row before the durable log row: the order every writer locks them in
		r.queries.LockTask(ctx, p.DB(), []sqlcv2.LockTaskParams{{TenantID: tenantID, TaskID: parent.TaskID, Attempt: nullInt4(parent.Attempt)}})
	}

	r.queries.LockDurableTask(ctx, p.DB(), []sqlcv2.LockDurableTaskParams{{
		TenantID:        tenantID,
		TaskID:          parent.TaskID,
		InvocationCount: parent.InvocationCount,
		LatestNodeID:    latestNode,
	}})

	if parent.StartedAt != nil {
		if err := w.append(ctx, r.log, p, parent.TaskID, EventKindTaskStarted, ReportHeader{Attempt: parent.Attempt, At: *parent.StartedAt}, nil); err != nil {
			return err
		}

		r.queries.UpdateActiveTaskStarted(ctx, p.DB(), []sqlcv2.UpdateActiveTaskStartedParams{{
			EventSequence: place.EventSequence,
			ChunkID:       place.ChunkID,
			ID:            parent.TaskID,
		}})
	}

	if err := w.append(ctx, r.log, p, parent.TaskID, EventKindDurableEntryCreated, entry, nil); err != nil {
		return err
	}

	r.queries.UpdateDurableTaskEntryCreated(ctx, p.DB(), []sqlcv2.UpdateDurableTaskEntryCreatedParams{{
		NodeID:        max(entry.NodeID, latestNode),
		EventSequence: place.EventSequence,
		ChunkID:       place.ChunkID,
		TaskID:        parent.TaskID,
	}})

	return nil
}
