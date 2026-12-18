package v2

import (
	"context"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

// CreateMemo appends a memo entry at nodeID, the next node of the task's log; a memo the worker
// already computed (payload) is satisfied by the same batch.
func (r *viewController) CreateMemo(ctx context.Context, tenantID uuid.UUID, namespace string, parent DurableSpawn, nodeID int64, key, payload []byte) error {
	ctx, span := telemetry.NewSpan(ctx, "v2-ingest-create-memo")
	defer span.End()

	place, err := r.partitions.Resolve(ctx, tenantID, namespace)

	if err != nil {
		return err
	}

	entry := DurableEntryHeader{NodeID: nodeID, InvocationCount: parent.InvocationCount, Kind: DurableEntryKindMemo, TaskID: parent.TaskID, Key: MemoEntryKey(key)}

	op := &writeOp{locks: extendLocks(parent)}

	var started bool

	op.guard = func(s *lockedRows) error {
		var err error
		started, err = s.extend(parent, nodeID-1, nodeID)

		return err
	}

	op.queue = func(_ *lockedRows, p *Pipeline, w *wakeup) error {
		if err := r.queueEntry(ctx, p, w, place, parent, nodeID-1, entry, started); err != nil {
			return err
		}

		if payload == nil {
			return nil
		}

		return r.appendMemoResult(ctx, p, w, place, parent.TaskID, nodeID, payload)
	}

	return r.one(ctx, tenantID, place, op)
}

// CompleteMemo records the value the worker computed for a memo entry of its current invocation.
func (r *viewController) CompleteMemo(ctx context.Context, tenantID uuid.UUID, namespace string, taskID uuid.UUID, invocation int32, nodeID int64, payload []byte) error {
	ctx, span := telemetry.NewSpan(ctx, "v2-ingest-complete-memo")
	defer span.End()

	place, err := r.partitions.Resolve(ctx, tenantID, namespace)

	if err != nil {
		return err
	}

	op := &writeOp{locks: locks{durables: []uuid.UUID{taskID}}}

	op.guard = func(s *lockedRows) error {
		return s.durable(taskID, durableComplete, invocation, 0, 0)
	}

	op.queue = func(_ *lockedRows, p *Pipeline, w *wakeup) error {
		return r.appendMemoResult(ctx, p, w, place, taskID, nodeID, payload)
	}

	return r.one(ctx, tenantID, place, op)
}

// appendMemoResult satisfies a memo entry with its value. The worker that computed it has it
// already, so the entry takes no place in the order completions are delivered in; the log row's
// pointer moves so that its chunks name the one the value is in (ReadDurableLog reads them).
func (r *viewController) appendMemoResult(ctx context.Context, p *Pipeline, w *wakeup, place Placement, taskID uuid.UUID, nodeID int64, payload []byte) error {
	header := DurableEntryHeader{NodeID: nodeID, Kind: DurableEntryKindMemo, TaskID: taskID, Status: string(TaskFinalStatusCompleted), ChunkID: place.ChunkID}

	if err := w.append(ctx, r.log, p, taskID, EventKindDurableEntrySatisfied, header, payload); err != nil {
		return err
	}

	r.queries.UpdateDurableTaskPointer(ctx, p.DB(), []sqlcv2.UpdateDurableTaskPointerParams{{
		EventSequence: place.EventSequence,
		ChunkID:       place.ChunkID,
		TaskID:        taskID,
	}})

	return nil
}
