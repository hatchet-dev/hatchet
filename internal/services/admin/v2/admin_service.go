package v2

import (
	"context"

	"github.com/google/uuid"

	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
)

type AdminService struct{}

func (s *AdminService) PutWorkflow(ctx context.Context, tenantID uuid.UUID, req *contracts.CreateWorkflowVersionRequest) (*contracts.CreateWorkflowVersionResponse, error) {
	return nil, errUnimplemented
}

func (s *AdminService) CancelTasks(ctx context.Context, tenantID uuid.UUID, req *contracts.CancelTasksRequest) (*contracts.CancelTasksResponse, error) {
	return nil, errUnimplemented
}

func (s *AdminService) ReplayTasks(ctx context.Context, tenantID uuid.UUID, req *contracts.ReplayTasksRequest) (*contracts.ReplayTasksResponse, error) {
	return nil, errUnimplemented
}

func (s *AdminService) TriggerWorkflowRun(ctx context.Context, tenantID uuid.UUID, req *contracts.TriggerWorkflowRunRequest) (*contracts.TriggerWorkflowRunResponse, error) {
	return nil, errUnimplemented
}

func (s *AdminService) BranchDurableTask(ctx context.Context, tenantID uuid.UUID, req *contracts.BranchDurableTaskRequest) (*contracts.BranchDurableTaskResponse, error) {
	return nil, errUnimplemented
}

func (s *AdminService) GetRunDetails(ctx context.Context, tenantID uuid.UUID, req *contracts.GetRunDetailsRequest) (*contracts.GetRunDetailsResponse, error) {
	return nil, errUnimplemented
}

func (s *AdminService) CreateDynamicDag(ctx context.Context, tenantID uuid.UUID, req *contracts.CreateWorkflowVersionRequest) (*contracts.DynamicDag, error) {
	return nil, errUnimplemented
}

func (s *AdminService) GetDynamicDag(ctx context.Context, tenantID uuid.UUID, req *contracts.GetDynamicDagRequest) (*contracts.DynamicDag, error) {
	return nil, errUnimplemented
}
