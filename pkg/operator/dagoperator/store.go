package dagoperator

import (
	"context"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

// Store is what the operator reads from the engine's storage: the tenant's DAG workflows, a DAG
// version's steps, the outputs of the steps a run completed, and CEL. Each engine provides its own.
type Store interface {
	ListDAGOrchestrationActions(ctx context.Context, tenantId uuid.UUID) ([]string, error)
	ListStepsByWorkflowVersionId(ctx context.Context, tenantId, workflowVersionId uuid.UUID) ([]*sqlcv1.ListStepsByWorkflowVersionIdsRow, error)
	ListStepMatchConditions(ctx context.Context, tenantId uuid.UUID, stepIds []uuid.UUID) ([]*sqlcv1.V1StepMatchCondition, error)
	GetSatisfiedDurableEvents(ctx context.Context, tenantId uuid.UUID, events []repository.TaskExternalIdNodeIdBranchId, taskInsertedAtRange repository.TaskInsertedAtRange) ([]*repository.SatisfiedEventWithPayload, error)
	EvalBoolExpr(ctx context.Context, expr string, vars map[string]interface{}) (bool, error)
}

type v1Store struct {
	repo repository.Repository
}

// V1Store is the v1 engine's Store.
func V1Store(repo repository.Repository) Store {
	return v1Store{repo: repo}
}

func (s v1Store) ListDAGOrchestrationActions(ctx context.Context, tenantId uuid.UUID) ([]string, error) {
	return s.repo.Operators().ListDAGOrchestrationActions(ctx, tenantId)
}

func (s v1Store) ListStepsByWorkflowVersionId(ctx context.Context, tenantId, workflowVersionId uuid.UUID) ([]*sqlcv1.ListStepsByWorkflowVersionIdsRow, error) {
	return s.repo.Workflows().ListStepsByWorkflowVersionId(ctx, tenantId, workflowVersionId)
}

func (s v1Store) ListStepMatchConditions(ctx context.Context, tenantId uuid.UUID, stepIds []uuid.UUID) ([]*sqlcv1.V1StepMatchCondition, error) {
	return s.repo.Workflows().ListStepMatchConditions(ctx, tenantId, stepIds)
}

func (s v1Store) GetSatisfiedDurableEvents(ctx context.Context, tenantId uuid.UUID, events []repository.TaskExternalIdNodeIdBranchId, taskInsertedAtRange repository.TaskInsertedAtRange) ([]*repository.SatisfiedEventWithPayload, error) {
	return s.repo.DurableEvents().GetSatisfiedDurableEvents(ctx, tenantId, events, taskInsertedAtRange)
}

func (s v1Store) EvalBoolExpr(ctx context.Context, expr string, vars map[string]interface{}) (bool, error) {
	return s.repo.Matches().EvalBoolExpr(ctx, expr, vars)
}
