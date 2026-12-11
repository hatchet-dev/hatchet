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

	p := NewPipeline()
	w := r.newWakeup(tenantID, place)

	entry := DurableEntryHeader{NodeID: nodeID, InvocationCount: parent.InvocationCount, Kind: DurableEntryKindMemo, TaskID: parent.TaskID, Key: MemoEntryKey(key)}

	if err := r.appendEntry(ctx, p, w, place, tenantID, parent, nodeID-1, entry); err != nil {
		return err
	}

	if payload != nil {
		if err := r.appendMemoResult(ctx, p, w, place, parent.TaskID, nodeID, payload); err != nil {
			return err
		}
	}

	return r.run(ctx, p, w, nil)
}

// CompleteMemo records the value the worker computed for a memo entry of its current invocation.
func (r *viewController) CompleteMemo(ctx context.Context, tenantID uuid.UUID, namespace string, taskID uuid.UUID, invocation int32, nodeID int64, payload []byte) error {
	ctx, span := telemetry.NewSpan(ctx, "v2-ingest-complete-memo")
	defer span.End()

	place, err := r.partitions.Resolve(ctx, tenantID, namespace)

	if err != nil {
		return err
	}

	p := NewPipeline()
	w := r.newWakeup(tenantID, place)

	r.queries.LockDurableInvocation(ctx, p.DB(), []sqlcv2.LockDurableInvocationParams{{TenantID: tenantID, TaskID: taskID, InvocationCount: invocation}})

	if err := r.appendMemoResult(ctx, p, w, place, taskID, nodeID, payload); err != nil {
		return err
	}

	return r.run(ctx, p, w, nil)
}

// appendMemoResult satisfies a memo entry with its value. The worker that computed it has it
// already, so the entry takes no place in the order completions are delivered in.
func (r *viewController) appendMemoResult(ctx context.Context, p *Pipeline, w *wakeup, place Placement, taskID uuid.UUID, nodeID int64, payload []byte) error {
	header := DurableEntryHeader{NodeID: nodeID, Kind: DurableEntryKindMemo, TaskID: taskID, Status: string(TaskFinalStatusCompleted), ChunkID: place.ChunkID}

	return w.append(ctx, r.log, p, taskID, EventKindDurableEntrySatisfied, header, payload)
}
