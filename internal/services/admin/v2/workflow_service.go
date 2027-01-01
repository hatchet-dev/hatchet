package v2

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/internal/services/admin/contracts"
	v1contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
)

var errUnimplemented = connect.NewError(connect.CodeUnimplemented, errors.New("the v2 engine does not serve this RPC yet"))

type WorkflowService struct{}

func (s *WorkflowService) TriggerWorkflow(ctx context.Context, tenantID uuid.UUID, req *v1contracts.TriggerWorkflowRequest) (*contracts.TriggerWorkflowResponse, error) {
	return nil, errUnimplemented
}

func (s *WorkflowService) BulkTriggerWorkflow(ctx context.Context, tenantID uuid.UUID, req *contracts.BulkTriggerWorkflowRequest) (*contracts.BulkTriggerWorkflowResponse, error) {
	return nil, errUnimplemented
}

func (s *WorkflowService) PutWorkflow(ctx context.Context, tenantID uuid.UUID, req *contracts.PutWorkflowRequest) (*contracts.WorkflowVersion, error) {
	return nil, errUnimplemented
}

func (s *WorkflowService) ScheduleWorkflow(ctx context.Context, tenantID uuid.UUID, req *contracts.ScheduleWorkflowRequest) (*contracts.WorkflowVersion, error) {
	return nil, errUnimplemented
}

func (s *WorkflowService) PutRateLimit(ctx context.Context, tenantID uuid.UUID, req *contracts.PutRateLimitRequest) (*contracts.PutRateLimitResponse, error) {
	return nil, errUnimplemented
}

func (s *WorkflowService) PauseRateLimit(ctx context.Context, tenantID uuid.UUID, req *contracts.PauseRateLimitRequest) (*contracts.PauseRateLimitResponse, error) {
	return nil, errUnimplemented
}
