package v2

import (
	"context"

	"github.com/google/uuid"

	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

type AdminService struct {
	// repov1 counts the runs a sandbox's token has triggered.
	repov1 v1.Repository
	repo   repov2.Repository
}

func NewAdminService(repov1 v1.Repository, repo repov2.Repository) *AdminService {
	return &AdminService{repov1: repov1, repo: repo}
}

func (s *AdminService) CancelTasks(ctx context.Context, tenantID uuid.UUID, req *contracts.CancelTasksRequest) (*contracts.CancelTasksResponse, error) {
	return nil, errUnimplemented
}

func (s *AdminService) ReplayTasks(ctx context.Context, tenantID uuid.UUID, req *contracts.ReplayTasksRequest) (*contracts.ReplayTasksResponse, error) {
	return nil, errUnimplemented
}

func (s *AdminService) BranchDurableTask(ctx context.Context, tenantID uuid.UUID, req *contracts.BranchDurableTaskRequest) (*contracts.BranchDurableTaskResponse, error) {
	return nil, errUnimplemented
}

func (s *AdminService) CreateDynamicDag(ctx context.Context, tenantID uuid.UUID, req *contracts.CreateWorkflowVersionRequest) (*contracts.DynamicDag, error) {
	return nil, errUnimplemented
}

func (s *AdminService) GetDynamicDag(ctx context.Context, tenantID uuid.UUID, req *contracts.GetDynamicDagRequest) (*contracts.DynamicDag, error) {
	return nil, errUnimplemented
}
