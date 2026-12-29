package enginev2

import (
	"context"
	"fmt"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/internal/operator/claimer"
	dispatcherv2 "github.com/hatchet-dev/hatchet/internal/services/dispatcher/v2"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/operator"
	"github.com/hatchet-dev/hatchet/pkg/operator/dagoperator"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// DAGFactory builds the DAG operator of a claimed row, which runs the DAG runs of the row's
// namespace.
func DAGFactory(l *zerolog.Logger, repo repov2.Repository, d *dispatcherv2.Dispatcher, defaultSlots int) claimer.Factory {
	return func(op *sqlcv1.V1Operator) (operator.Operator, operator.OpenOpts, error) {
		row, err := repo.Operators().GetOperator(context.Background(), op.ID)

		if err != nil {
			return nil, operator.OpenOpts{}, fmt.Errorf("could not read dag operator %s: %w", op.ID, err)
		}

		slotConfig, err := dagoperator.SlotConfig(op, defaultSlots)

		if err != nil {
			return nil, operator.OpenOpts{}, fmt.Errorf("could not determine slot config for dag operator: %w", err)
		}

		dagOp, err := dagoperator.NewDAGOperator(op, l, &dagStore{repo: repo, namespace: row.Namespace}, d, dagoperator.WithSlots(defaultSlots))

		if err != nil {
			return nil, operator.OpenOpts{}, fmt.Errorf("could not construct dag operator: %w", err)
		}

		return dagOp, operator.OpenOpts{SlotConfig: slotConfig}, nil
	}
}

// dagStore is the DAG operator's Store over the v2 repository, for the DAGs of one namespace.
type dagStore struct {
	repo      repov2.Repository
	namespace string

	// conditions are the steps' conditions, by step, from the versions whose steps were listed
	conditions sync.Map // uuid.UUID -> []repov2.WaitConditionOpts
}

func (s *dagStore) ListDAGOrchestrationActions(ctx context.Context, tenantId uuid.UUID) ([]string, error) {
	return s.repo.Operators().ListDAGOrchestrationActions(ctx, tenantId, s.namespace)
}

func (s *dagStore) ListStepsByWorkflowVersionId(ctx context.Context, _ uuid.UUID, workflowVersionId uuid.UUID) ([]*sqlcv1.ListStepsByWorkflowVersionIdsRow, error) {
	cfg, err := s.repo.Configs().Get(ctx, workflowVersionId)

	if err != nil {
		return nil, err
	}

	ids := make(map[string]uuid.UUID, len(cfg.Steps))

	for _, step := range cfg.Steps {
		ids[step.StepReadableID] = step.ID
	}

	row := func(step *repov2.TaskConfig, kind sqlcv1.JobKind) *sqlcv1.ListStepsByWorkflowVersionIdsRow {
		s.conditions.Store(step.ID, step.Conditions)

		parents := make([]uuid.UUID, 0, len(step.Parents))

		for _, p := range step.Parents {
			parents = append(parents, ids[p])
		}

		return &sqlcv1.ListStepsByWorkflowVersionIdsRow{
			ID:                  step.ID,
			ReadableId:          pgtype.Text{String: step.StepReadableID, Valid: true},
			ActionId:            step.ActionID,
			WorkflowVersionId:   cfg.ID,
			WorkflowName:        cfg.Name,
			JobKind:             kind,
			MatchConditionCount: int64(len(step.Conditions)),
			Parents:             parents,
		}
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

func (s *dagStore) ListStepMatchConditions(ctx context.Context, tenantId uuid.UUID, stepIds []uuid.UUID) ([]*sqlcv1.V1StepMatchCondition, error) {
	var out []*sqlcv1.V1StepMatchCondition

	for _, stepID := range stepIds {
		conds, ok := s.conditions.Load(stepID)

		if !ok {
			step, err := s.repo.Configs().Get(ctx, stepID)

			if err != nil {
				return nil, err
			}

			conds = step.Conditions
		}

		for _, c := range conds.([]repov2.WaitConditionOpts) {
			out = append(out, v1Condition(int64(len(out)), tenantId, stepID, c))
		}
	}

	return out, nil
}

// v1Condition is a step's condition as the v1 engine stores it. A wait_for is QUEUE in v1.
func v1Condition(id int64, tenantID, stepID uuid.UUID, c repov2.WaitConditionOpts) *sqlcv1.V1StepMatchCondition {
	action := enums.V1MatchConditionAction(c.Action)

	if c.Action == sqlcv2.V2WaitActionCREATE {
		action = enums.V1MatchConditionActionQUEUE
	}

	out := &sqlcv1.V1StepMatchCondition{
		ID:              id,
		TenantID:        tenantID,
		StepID:          stepID,
		ReadableDataKey: c.ReadableDataKey,
		Action:          action,
		OrGroupID:       c.OrGroupID,
		Kind:            enums.V1StepMatchConditionKind(c.Kind),
	}

	if c.Expression != nil {
		out.Expression = pgtype.Text{String: *c.Expression, Valid: true}
	}

	if c.SleepDuration != nil {
		out.SleepDuration = pgtype.Text{String: c.SleepDuration.String(), Valid: true}
	}

	if c.EventKey != nil {
		out.EventKey = pgtype.Text{String: *c.EventKey, Valid: true}
	}

	if c.ParentReadableID != nil {
		out.ParentReadableID = pgtype.Text{String: *c.ParentReadableID, Valid: true}
	}

	return out
}

// GetSatisfiedDurableEvents reads the results of the run's steps from its log: a step's entry
// carries its output.
func (s *dagStore) GetSatisfiedDurableEvents(ctx context.Context, tenantId uuid.UUID, refs []repository.TaskExternalIdNodeIdBranchId, _ repository.TaskInsertedAtRange) ([]*repository.SatisfiedEventWithPayload, error) {
	if len(refs) == 0 {
		return nil, nil
	}

	runID := refs[0].TaskExternalId

	log, err := s.repo.Views().ReadDurableLog(ctx, tenantId, runID)

	if err != nil {
		return nil, err
	}

	out := make([]*repository.SatisfiedEventWithPayload, 0, len(refs))

	for _, ref := range refs {
		e, ok := log[ref.NodeId]

		if !ok || !e.Satisfied || ref.TaskExternalId != runID {
			continue
		}

		ev := &repository.SatisfiedEventWithPayload{TaskExternalId: runID, NodeID: ref.NodeId, BranchID: ref.BranchId, Result: e.Payload}

		switch e.Status {
		case string(repov2.TaskFinalStatusCompleted):
			ev.Result = repov2.UnwrapStepOutput(e.Payload)
		case string(repov2.TaskFinalStatusCancelled):
			// the operator tells a cancelled step from a failed one by this message alone
			msg := repository.TaskCancelledErrorMessage
			ev.ChildTaskIsFailure, ev.ChildTaskErrorMessage = true, &msg
		default:
			msg := string(e.Payload)
			ev.ChildTaskIsFailure, ev.ChildTaskErrorMessage = true, &msg
		}

		out = append(out, ev)
	}

	return out, nil
}

func (s *dagStore) EvalBoolExpr(ctx context.Context, expr string, vars map[string]interface{}) (bool, error) {
	return repov2.EvalBoolExpr(ctx, expr, vars)
}
