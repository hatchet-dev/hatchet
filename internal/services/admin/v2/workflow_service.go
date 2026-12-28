package v2

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/internal/services/admin/contracts"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

var errUnimplemented = connect.NewError(connect.CodeUnimplemented, errors.New("the v2 engine does not serve this RPC yet"))

type WorkflowService struct {
	// repov1 counts the runs a sandbox's token has triggered.
	repov1 v1.Repository
	repo   repov2.Repository
}

func NewWorkflowService(repov1 v1.Repository, repo repov2.Repository) *WorkflowService {
	return &WorkflowService{repov1: repov1, repo: repo}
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
