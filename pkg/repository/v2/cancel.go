package v2

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// CancelReasonUser is the reason on the TASK_CANCELLED of a task cancelled through the API.
const CancelReasonUser = "user"

// CancelRuns cancels the tenant's runs that are live, and returns those it cancelled. A task is
// finalized CANCELLED on whatever attempt it is on, and a worker running it is told to stop; its
// report is refused from then on. A DAG run is cancelled through its live steps, after which it
// finalizes CANCELLED itself.
func (r *viewController) CancelRuns(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error) {
	var cancelled []uuid.UUID

	for _, id := range ids {
		ok, err := r.cancelRun(ctx, tenantID, id)

		if err != nil {
			return cancelled, err
		}

		if ok {
			cancelled = append(cancelled, id)
		}
	}

	return cancelled, nil
}

func (r *viewController) cancelRun(ctx context.Context, tenantID, id uuid.UUID) (bool, error) {
	info, err := r.GetTaskInfo(ctx, tenantID, id)

	if errors.Is(err, pgx.ErrNoRows) {
		// final already, or no run of the tenant
		return false, nil
	}

	if err != nil {
		return false, err
	}

	if info.IsDAG {
		steps, err := r.queries.ListLiveChildren(ctx, r.pool, sqlcv2.ListLiveChildrenParams{TenantID: tenantID, ParentTaskID: id})

		if err != nil {
			return false, err
		}

		cancelled := false

		for _, step := range steps {
			ok, err := r.cancelRun(ctx, tenantID, step)

			if err != nil {
				return cancelled, err
			}

			cancelled = cancelled || ok
		}

		if cancelled {
			return true, nil
		}
	}

	_, err = r.FinalizeTask(ctx, tenantID, info.Namespace, FinalizeTaskOpts{
		TaskID:    id,
		Status:    TaskFinalStatusCancelled,
		IsDurable: info.IsDurable,
		Waiter:    info.Waiter,
		Reason:    CancelReasonUser,
	})

	if IsTaskNotActive(err) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	if info.WorkerID != nil && info.WorkerProcessID != nil {
		place, err := r.partitions.Resolve(ctx, tenantID, info.Namespace)

		if err != nil {
			return true, err
		}

		pushDispatch(ctx, r.sharedRepository, r.pubsub, *info.WorkerProcessID, tenantID, []*DispatchMessage{{
			Kind:              DispatchMessageCancel,
			TenantID:          tenantID,
			Namespace:         info.Namespace,
			TenantNamespaceID: place.TenantNamespaceID,
			TaskID:            id,
			WorkerID:          *info.WorkerID,
			Attempt:           info.Attempt,
		}})
	}

	return true, nil
}
