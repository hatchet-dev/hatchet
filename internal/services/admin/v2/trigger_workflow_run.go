package v2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/internal/services/shared/runtoken"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

// TriggerWorkflowRun creates one run of a task version by name for a tenant on the v2 engine: no
// user event is pushed, TASK_CREATED carries no trigger. The request has no parent fields (children
// are spawned through WorkflowService/TriggerWorkflow). Validation is the v1 handler's.
func (s *AdminService) TriggerWorkflowRun(ctx context.Context, tenantID uuid.UUID, req *contracts.TriggerWorkflowRunRequest) (*contracts.TriggerWorkflowRunResponse, error) {
	ctx, span := telemetry.NewSpan(ctx, "v2-trigger-workflow-run")
	defer span.End()

	if err := v1.ValidateJSONB(req.Input, "payload"); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: %s", err))
	}

	if err := v1.ValidateJSONB(req.AdditionalMetadata, "additionalMetadata"); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: %s", err))
	}

	if req.Priority != nil && (*req.Priority < 1 || *req.Priority > 3) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("priority must be between 1 and 3, got %d", *req.Priority))
	}

	if err := runtoken.AuthorizeV2(ctx, s.repov1, s.repo.Configs(), tenantID, req.WorkflowName, false); err != nil {
		return nil, err
	}

	namespace := repov2.DefaultNamespace

	cfg, err := s.repo.Configs().GetLatest(ctx, tenantID, namespace, req.WorkflowName)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("workflow names not found: %s", req.WorkflowName))
		}

		return nil, fmt.Errorf("could not resolve workflow %s: %w", req.WorkflowName, err)
	}

	taskID, err := uuid.NewV7()

	if err != nil {
		return nil, err
	}

	task := repov2.CreateTaskOpts{
		ID:         taskID,
		Config:     cfg,
		Input:      req.Input,
		RootTaskID: taskID,
		Priority:   req.Priority,
	}

	// an empty metadata string is no metadata, not an empty JSON document
	if len(req.AdditionalMetadata) > 0 {
		task.AdditionalMetadata = req.AdditionalMetadata
	}

	if len(req.DesiredWorkerLabels) > 0 {
		rows := make([]*sqlcv1.GetDesiredLabelsRow, 0, len(req.DesiredWorkerLabels))

		for key, label := range req.DesiredWorkerLabels {
			rows = append(rows, v1.ProtoToDesiredWorkerLabel(key, label.StrValue, label.IntValue, label.Required, label.Weight, label.Comparator))
		}

		if task.DesiredWorkerLabels, err = json.Marshal(rows); err != nil {
			return nil, fmt.Errorf("could not encode desired worker labels: %w", err)
		}
	}

	collisions, err := s.repo.Views().CreateTasks(ctx, tenantID, namespace, nil, []repov2.CreateTaskOpts{task})

	if err != nil {
		if errors.Is(err, repov2.ErrNamespaceNotPlaced) {
			return nil, connect.NewError(connect.CodeUnavailable, err)
		}

		if errors.Is(err, repov2.ErrIdempotencyKeyExpression) || errors.Is(err, repov2.ErrInvalidPriority) {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}

		return nil, fmt.Errorf("could not trigger workflow: %w", err)
	}

	// v1's answer to a held key (server.go): AlreadyExists, the holder's run in the detail
	for _, collision := range collisions {
		if collision.TaskID == taskID {
			detail, err := connect.NewErrorDetail(
				&contracts.IdempotencyCollisionError{
					ExistingRunExternalId: collision.ExistingTaskID.String(),
				},
			)

			if err != nil {
				return nil, fmt.Errorf("failed to build idempotency collision error: %w", err)
			}

			collisionErr := connect.NewError(connect.CodeAlreadyExists, errors.New("idempotency key collision"))
			collisionErr.AddDetail(detail)

			return nil, collisionErr
		}
	}

	return &contracts.TriggerWorkflowRunResponse{ExternalId: taskID.String()}, nil
}
