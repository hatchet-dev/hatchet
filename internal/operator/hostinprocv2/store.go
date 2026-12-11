package hostinprocv2

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/operator/dagoperator"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// EvalBoolExpr evaluates a step condition's CEL expression.
type EvalBoolExpr func(ctx context.Context, expr string, vars map[string]interface{}) (bool, error)

type store struct {
	repo repov2.Repository
	eval EvalBoolExpr
}

// Store is the v2 engine's dagoperator.Store: DAG versions and run logs are the v2 engine's, in v1's
// shapes.
func Store(repo repov2.Repository, eval EvalBoolExpr) dagoperator.Store {
	return store{repo: repo, eval: eval}
}

func (s store) ListDAGOrchestrationActions(ctx context.Context, tenantId uuid.UUID) ([]string, error) {
	names, err := s.repo.Views().ListDAGNames(ctx, tenantId)

	if err != nil {
		return nil, err
	}

	seen := make(map[string]struct{}, len(names))
	actions := make([]string, 0, len(names))

	for _, name := range names {
		action := repov2.DAGOrchestratorActionID(name)

		if _, ok := seen[action]; !ok {
			seen[action] = struct{}{}
			actions = append(actions, action)
		}
	}

	return actions, nil
}

func (s store) ListStepsByWorkflowVersionId(ctx context.Context, tenantId, workflowVersionId uuid.UUID) ([]*sqlcv1.ListStepsByWorkflowVersionIdsRow, error) {
	cfg, err := s.repo.Configs().Get(ctx, workflowVersionId)

	if err != nil {
		return nil, err
	}

	if len(cfg.Steps) == 0 {
		return nil, fmt.Errorf("version %s is not a DAG", workflowVersionId)
	}

	ids := make(map[string]uuid.UUID, len(cfg.Steps))

	for _, step := range cfg.Steps {
		ids[step.StepReadableID] = step.ID
	}

	row := func(step *repov2.TaskConfig, kind sqlcv1.JobKind) *sqlcv1.ListStepsByWorkflowVersionIdsRow {
		r := &sqlcv1.ListStepsByWorkflowVersionIdsRow{
			ID:                step.ID,
			TenantId:          tenantId,
			ReadableId:        pgtype.Text{String: step.StepReadableID, Valid: true},
			ActionId:          step.ActionID,
			Retries:           step.Retries,
			WorkflowVersionId: cfg.ID,
			WorkflowName:      cfg.Name,
			WorkflowId:        cfg.ID,
			JobKind:           kind,
		}

		for _, parent := range step.Parents {
			r.Parents = append(r.Parents, ids[parent])
		}

		return r
	}

	rows := make([]*sqlcv1.ListStepsByWorkflowVersionIdsRow, 0, len(cfg.Steps)+1)

	for _, step := range cfg.Steps {
		rows = append(rows, row(step, sqlcv1.JobKindDEFAULT))
	}

	if cfg.OnFailure != nil {
		rows = append(rows, row(cfg.OnFailure, sqlcv1.JobKindONFAILURE))
	}

	return rows, nil
}

// ListStepMatchConditions: a v2 DAG's steps have no conditions.
func (s store) ListStepMatchConditions(context.Context, uuid.UUID, []uuid.UUID) ([]*sqlcv1.V1StepMatchCondition, error) {
	return nil, nil
}

// GetSatisfiedDurableEvents reads the outputs of a DAG run's steps from its log.
func (s store) GetSatisfiedDurableEvents(ctx context.Context, tenantId uuid.UUID, events []repository.TaskExternalIdNodeIdBranchId, _ repository.TaskInsertedAtRange) ([]*repository.SatisfiedEventWithPayload, error) {
	logs := make(map[uuid.UUID]map[int64]*repov2.DurableLogEntry)
	out := make([]*repository.SatisfiedEventWithPayload, 0, len(events))

	for _, ref := range events {
		log, ok := logs[ref.TaskExternalId]

		if !ok {
			var err error

			if log, err = s.repo.Views().ReadDurableLog(ctx, tenantId, ref.TaskExternalId); err != nil {
				return nil, err
			}

			logs[ref.TaskExternalId] = log
		}

		e, ok := log[ref.NodeId]

		if !ok || !e.Satisfied {
			continue
		}

		ev := &repository.SatisfiedEventWithPayload{TaskExternalId: ref.TaskExternalId, NodeID: ref.NodeId, BranchID: ref.BranchId}

		if e.Status == string(repov2.TaskFinalStatusCompleted) {
			ev.Result = repov2.UnwrapOutput(e.Payload, e.Step)
		} else {
			msg := string(e.Payload)

			if e.Status == string(repov2.TaskFinalStatusCancelled) {
				msg = repository.TaskCancelledErrorMessage
			}

			ev.ChildTaskIsFailure, ev.ChildTaskErrorMessage = true, &msg
		}

		out = append(out, ev)
	}

	return out, nil
}

func (s store) EvalBoolExpr(ctx context.Context, expr string, vars map[string]interface{}) (bool, error) {
	return s.eval(ctx, expr, vars)
}
