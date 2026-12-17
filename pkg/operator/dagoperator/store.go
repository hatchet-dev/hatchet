package dagoperator

import (
	"context"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

// Store is what the operator reads from the engine: the tenant's DAG workflows, a DAG version's
// steps and their conditions, the outputs of a run's finished steps, and step conditions'
// expressions. Each engine version implements it over its own tables.
type Store interface {
	// ListDAGOrchestrationActions is the orchestration action of every DAG workflow the operator
	// runs.
	ListDAGOrchestrationActions(ctx context.Context, tenantId uuid.UUID) ([]string, error)

	ListStepsByWorkflowVersionId(ctx context.Context, tenantId uuid.UUID, workflowVersionId uuid.UUID) ([]*sqlcv1.ListStepsByWorkflowVersionIdsRow, error)
	ListStepMatchConditions(ctx context.Context, tenantId uuid.UUID, stepIds []uuid.UUID) ([]*sqlcv1.V1StepMatchCondition, error)

	// GetSatisfiedDurableEvents reads the results of the run's entries among refs that are
	// satisfied.
	GetSatisfiedDurableEvents(ctx context.Context, tenantId uuid.UUID, refs []repository.TaskExternalIdNodeIdBranchId, insertedAt repository.TaskInsertedAtRange) ([]*repository.SatisfiedEventWithPayload, error)

	EvalBoolExpr(ctx context.Context, expr string, vars map[string]interface{}) (bool, error)
}

// RepositoryStore is the Store of the v1 engine.
func RepositoryStore(repo repository.Repository) Store {
	return repositoryStore{repo: repo}
}

type repositoryStore struct {
	repo repository.Repository
}

func (s repositoryStore) ListDAGOrchestrationActions(ctx context.Context, tenantId uuid.UUID) ([]string, error) {
	return s.repo.Operators().ListDAGOrchestrationActions(ctx, tenantId)
}

func (s repositoryStore) ListStepsByWorkflowVersionId(ctx context.Context, tenantId uuid.UUID, workflowVersionId uuid.UUID) ([]*sqlcv1.ListStepsByWorkflowVersionIdsRow, error) {
	return s.repo.Workflows().ListStepsByWorkflowVersionId(ctx, tenantId, workflowVersionId)
}

func (s repositoryStore) ListStepMatchConditions(ctx context.Context, tenantId uuid.UUID, stepIds []uuid.UUID) ([]*sqlcv1.V1StepMatchCondition, error) {
	return s.repo.Workflows().ListStepMatchConditions(ctx, tenantId, stepIds)
}

func (s repositoryStore) GetSatisfiedDurableEvents(ctx context.Context, tenantId uuid.UUID, refs []repository.TaskExternalIdNodeIdBranchId, insertedAt repository.TaskInsertedAtRange) ([]*repository.SatisfiedEventWithPayload, error) {
	return s.repo.DurableEvents().GetSatisfiedDurableEvents(ctx, tenantId, refs, insertedAt)
}

func (s repositoryStore) EvalBoolExpr(ctx context.Context, expr string, vars map[string]interface{}) (bool, error) {
	return s.repo.Matches().EvalBoolExpr(ctx, expr, vars)
}
