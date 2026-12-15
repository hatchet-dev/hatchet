package v2

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// DAGOperatorName is the name of the one DAG operator row of a namespace.
const DAGOperatorName = "default"

// OperatorRepository is what hosting the DAG operator reads: its rows, which every process
// hosts, and the DAGs whose runs it takes.
type OperatorRepository interface {
	GetOperator(ctx context.Context, id uuid.UUID) (*sqlcv2.V2Operator, error)
	ListDAGOperators(ctx context.Context) ([]*sqlcv2.V2Operator, error)
	// ListDAGOrchestrationActions is the action of every DAG of the namespace: a DAG run is a
	// durable task of its DAG's action.
	ListDAGOrchestrationActions(ctx context.Context, tenantID uuid.UUID, namespace string) ([]string, error)
	// CountOperatorActions is the actions held across the operator's workers.
	CountOperatorActions(ctx context.Context, tenantID, operatorID uuid.UUID) (int64, error)
	// ReleaseDeadOperatorWorkers drops the actions of the operator's workers that are down, other
	// than keep's, so they no longer count against the operator's budget.
	ReleaseDeadOperatorWorkers(ctx context.Context, tenantID, operatorID, keep uuid.UUID) (int64, error)
}

type operatorRepository struct {
	*sharedRepository
}

func newOperatorRepository(shared *sharedRepository) OperatorRepository {
	return &operatorRepository{sharedRepository: shared}
}

func (r *operatorRepository) GetOperator(ctx context.Context, id uuid.UUID) (*sqlcv2.V2Operator, error) {
	return r.queries.GetOperator(ctx, r.pool, id)
}

func (r *operatorRepository) ListDAGOperators(ctx context.Context) ([]*sqlcv2.V2Operator, error) {
	return r.queries.ListDAGOperators(ctx, r.pool)
}

func (r *operatorRepository) ListDAGOrchestrationActions(ctx context.Context, tenantID uuid.UUID, namespace string) ([]string, error) {
	names, err := r.queries.ListDAGNames(ctx, r.pool, sqlcv2.ListDAGNamesParams{TenantID: tenantID, Namespace: namespace})

	if err != nil {
		return nil, err
	}

	actions := make([]string, 0, len(names))

	for _, name := range names {
		actions = append(actions, repository.DAGOrchestratorActionId(name))
	}

	// names that differ in case only share an action
	slices.Sort(actions)

	return slices.Compact(actions), nil
}

func (r *operatorRepository) CountOperatorActions(ctx context.Context, tenantID, operatorID uuid.UUID) (int64, error) {
	return r.queries.CountOperatorActions(ctx, r.pool, sqlcv2.CountOperatorActionsParams{TenantID: tenantID, OperatorID: operatorID})
}

func (r *operatorRepository) ReleaseDeadOperatorWorkers(ctx context.Context, tenantID, operatorID, keep uuid.UUID) (int64, error) {
	return r.queries.ReleaseDeadOperatorWorkerActions(ctx, r.pool, sqlcv2.ReleaseDeadOperatorWorkerActionsParams{TenantID: tenantID, OperatorID: operatorID, KeepWorkerID: keep})
}

// ActionBudgetError is a delta that would leave the operator holding more actions than its limit.
type ActionBudgetError struct {
	Linked int64
	Limit  int64
}

func (e *ActionBudgetError) Error() string {
	return fmt.Sprintf("the operator would hold %d actions, the limit is %d", e.Linked, e.Limit)
}

// PutWorkerActions applies a change to the worker's actions and appends WORKER_ACTIONS_PUT with
// the full set, which a paused worker advertises none of. maxActions bounds what the worker's
// operator holds across its workers; negative is no bound.
func (r *viewController) PutWorkerActions(ctx context.Context, tenantID uuid.UUID, namespace string, workerID uuid.UUID, add, remove []string, maxActions int64) (added, removed int, err error) {
	err = r.inTx(ctx, tenantID, namespace, workerID, func(tx pgx.Tx, p *Pipeline, w *wakeup, locked *sqlcv2.LockWorkerRow) error {
		current, err := r.listActions(ctx, tx, tenantID, namespace, workerID)

		if err != nil {
			return err
		}

		set := make(map[string]bool, len(current))

		for _, a := range current {
			set[a] = true
		}

		var adds, removes []string

		for _, a := range remove {
			if set[a] {
				delete(set, a)
				removes = append(removes, a)
			}
		}

		for _, a := range add {
			if !set[a] {
				set[a] = true
				adds = append(adds, a)
			}
		}

		if len(adds) == 0 && len(removes) == 0 {
			return nil
		}

		if maxActions >= 0 && len(adds) > len(removes) && locked.OperatorID != nil {
			held, err := r.queries.CountOperatorActions(ctx, tx, sqlcv2.CountOperatorActionsParams{TenantID: tenantID, OperatorID: *locked.OperatorID})

			if err != nil {
				return err
			}

			if linked := held + int64(len(adds)-len(removes)); linked > maxActions {
				return &ActionBudgetError{Linked: linked, Limit: maxActions}
			}
		}

		added, removed = len(adds), len(removes)

		return r.putActions(ctx, p, w, tenantID, namespace, workerID, set, locked.IsPaused, adds, removes)
	})

	return added, removed, err
}

// PauseWorker stops the scheduler assigning to the worker, or lets it assign again: a paused
// worker advertises no actions and keeps what it runs. It returns once the change is committed.
func (r *viewController) PauseWorker(ctx context.Context, tenantID uuid.UUID, namespace string, workerID uuid.UUID, paused bool) error {
	return r.inTx(ctx, tenantID, namespace, workerID, func(tx pgx.Tx, p *Pipeline, w *wakeup, locked *sqlcv2.LockWorkerRow) error {
		if locked.IsPaused == paused {
			return nil
		}

		current, err := r.listActions(ctx, tx, tenantID, namespace, workerID)

		if err != nil {
			return err
		}

		set := make(map[string]bool, len(current))

		for _, a := range current {
			set[a] = true
		}

		return r.putActions(ctx, p, w, tenantID, namespace, workerID, set, paused, nil, nil)
	})
}

// putActions queues WORKER_ACTIONS_PUT and its projections onto p.
func (r *viewController) putActions(ctx context.Context, p *Pipeline, w *wakeup, tenantID uuid.UUID, namespace string, workerID uuid.UUID, set map[string]bool, paused bool, adds, removes []string) error {
	header := WorkerHeader{At: time.Now()}

	if !paused {
		for a := range set {
			header.Actions = append(header.Actions, a)
		}

		// the same set is the same header
		slices.Sort(header.Actions)
	}

	if err := w.append(ctx, r.log, p, workerID, EventKindWorkerActionsPut, header, nil); err != nil {
		return err
	}

	r.queries.TouchWorker(ctx, p.DB(), []sqlcv2.TouchWorkerParams{{
		IsPaused:      paused,
		EventSequence: w.place.EventSequence,
		ChunkID:       w.place.ChunkID,
		ID:            workerID,
	}})

	if len(removes) > 0 {
		rows := make([]sqlcv2.DeleteWorkerActionParams, len(removes))

		for i, a := range removes {
			rows[i] = sqlcv2.DeleteWorkerActionParams{TenantID: tenantID, Namespace: namespace, WorkerID: workerID, ActionID: a}
		}

		r.queries.DeleteWorkerAction(ctx, p.DB(), rows)
	}

	if len(adds) > 0 {
		rows := make([]sqlcv2.InsertWorkerActionParams, len(adds))

		for i, a := range adds {
			rows[i] = sqlcv2.InsertWorkerActionParams{TenantID: tenantID, Namespace: namespace, WorkerID: workerID, ActionID: a}
		}

		r.queries.InsertWorkerAction(ctx, p.DB(), rows)
	}

	return nil
}

func (r *viewController) listActions(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, namespace string, workerID uuid.UUID) ([]string, error) {
	rows, err := r.queries.ListWorkerActions(ctx, tx, sqlcv2.ListWorkerActionsParams{TenantID: tenantID, Namespace: namespace, WorkerIds: []uuid.UUID{workerID}})

	if err != nil {
		return nil, err
	}

	actions := make([]string, len(rows))

	for i, row := range rows {
		actions[i] = row.ActionID
	}

	return actions, nil
}

// IsActionBudgetError reports whether err is a delta refused for the operator's action budget.
func IsActionBudgetError(err error) (*ActionBudgetError, bool) {
	var budget *ActionBudgetError

	if errors.As(err, &budget) {
		return budget, true
	}

	return nil, false
}
