package durabletasks

import (
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/authz"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/apierrors"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

// Stages are bounded by awaits, so a page this size covers every task that isn't a long agent
// loop; those page through the rest.
const (
	defaultDurableTaskStagesPerRequest = int64(200)
	maxDurableTaskStagesPerRequest     = int64(1000)
)

// V1DurableTaskStagesList returns a page of a durable task's event log grouped into stages, for the
// requested branch or the latest one.
func (t *DurableTasksService) V1DurableTaskStagesList(ctx echo.Context, request gen.V1DurableTaskStagesListRequestObject) (gen.V1DurableTaskStagesListResponseObject, error) {
	task := ctx.Get("durable-task").(*sqlcv1.V1TasksOlap)

	limit := defaultDurableTaskStagesPerRequest
	if request.Params.StageLimit != nil {
		limit = min(max(*request.Params.StageLimit, 1), maxDurableTaskStagesPerRequest)
	}

	offset := int64(0)
	if request.Params.StageOffset != nil {
		offset = max(*request.Params.StageOffset, 0)
	}

	stages, err := t.config.V1.DurableEvents().ListDurableEventLogStages(ctx.Request().Context(), repository.ListDurableEventLogStagesOpts{
		TenantId:       task.TenantID,
		TaskId:         task.ID,
		TaskInsertedAt: task.InsertedAt,
		BranchId:       request.Params.BranchId,
		StageOffset:    offset,
		StageLimit:     limit,
	})
	if errors.Is(err, repository.ErrUnknownDurableBranch) {
		return gen.V1DurableTaskStagesList404JSONResponse(apierrors.NewAPIErrors("branch not found")), nil
	}
	if err != nil {
		return nil, err
	}

	return gen.V1DurableTaskStagesList200JSONResponse(toDurableTaskStages(stages, authz.CanViewPayloads(ctx))), nil
}

func toDurableTaskStages(s *repository.DurableEventLogStages, canViewPayloads bool) gen.V1DurableTaskStages {
	result := gen.V1DurableTaskStages{
		BranchId:       s.BranchId,
		LatestBranchId: s.LatestBranchId,
		TotalStages:    s.TotalStages,
		BranchPoints:   make([]gen.V1DurableTaskBranchPoint, 0, len(s.BranchPoints)),
		Stages:         make([]gen.V1DurableTaskStage, 0),
	}

	for _, bp := range s.BranchPoints {
		result.BranchPoints = append(result.BranchPoints, gen.V1DurableTaskBranchPoint{
			ParentBranchId: bp.ParentBranchID,
			BranchId:       bp.NextBranchID,
			FirstNodeId:    bp.FirstNodeIDInNewBranch,
			CreatedAt:      bp.InsertedAt.Time,
		})
	}

	// Rows arrive ordered by stage, so a new stage starts whenever the index changes.
	for _, n := range s.Nodes {
		if len(result.Stages) == 0 || result.Stages[len(result.Stages)-1].Index != n.StageIdx {
			result.Stages = append(result.Stages, gen.V1DurableTaskStage{Index: n.StageIdx, Nodes: make([]gen.V1DurableTaskStageNode, 0, 1)})
		}

		stage := &result.Stages[len(result.Stages)-1]
		stage.Nodes = append(stage.Nodes, toDurableTaskStageNode(n, canViewPayloads))
	}

	return result
}

func toDurableTaskStageNode(n *sqlcv1.ListDurableEventLogStagesRow, canViewPayloads bool) gen.V1DurableTaskStageNode {
	node := gen.V1DurableTaskStageNode{
		Kind:              n.Kind,
		FirstNodeId:       n.FirstNodeID,
		LastNodeId:        n.LastNodeID,
		Count:             n.EntryCount,
		SatisfiedCount:    n.SatisfiedCount,
		FailedCount:       n.FailedCount,
		InsertedAt:        n.InsertedAt.Time,
		FirstSatisfiedAt:  timePtr(n.FirstSatisfiedAt),
		MedianSatisfiedAt: timePtr(n.MedianSatisfiedAt),
		LastSatisfiedAt:   timePtr(n.LastSatisfiedAt),
	}

	// The query coalesces NULLs to zero values because sqlc can't type nullable aggregates.
	if n.WorkflowName != "" {
		node.WorkflowName = &n.WorkflowName
	}

	// A batch has many children and waits; only a single-entry node has one to point at.
	if n.EntryCount == 1 {
		if n.ChildTaskExternalID != uuid.Nil {
			node.ChildRunExternalId = &n.ChildTaskExternalID
		}

		if len(n.WaitData) > 0 {
			node.WaitData = toGenWaitData(n.WaitData)
		}

		if canViewPayloads && n.UserMessage != "" {
			node.UserMessage = &n.UserMessage
		}
	}

	if canViewPayloads && n.ChildTaskErrorMessage != "" {
		node.ErrorMessage = &n.ChildTaskErrorMessage
	}

	return node
}

func timePtr(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}

	return &t.Time
}
