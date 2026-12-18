package handlers

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

type getShardAllocatedResourcesInput struct {
	TenantIds []uuid.UUID `json:"tenantIds,omitempty"`
}

type shardAllocatedResource struct {
	TenantId          uuid.UUID `json:"tenantId"`
	CronCount         int64     `json:"cronCount"`
	ScheduledRunCount int64     `json:"scheduledRunCount"`
	WebhookCount      int64     `json:"webhookCount"`
}

type getShardAllocatedResourcesOutput struct {
	Resources []*shardAllocatedResource `json:"resources"`
}

func (h *shard) getShardAllocatedResources(ctx context.Context, input getShardAllocatedResourcesInput) (*getShardAllocatedResourcesOutput, error) {
	rows, err := h.server.V1.WorkflowSchedules().CountAllocatedResourcesByTenant(ctx, input.TenantIds)
	if err != nil {
		return nil, fmt.Errorf("error counting allocated resources: %w", err)
	}

	resources := make([]*shardAllocatedResource, 0, len(rows))
	for _, row := range rows {
		resources = append(resources, &shardAllocatedResource{
			TenantId:          row.TenantID,
			CronCount:         row.CronCount,
			ScheduledRunCount: row.ScheduledRunCount,
			WebhookCount:      row.WebhookCount,
		})
	}

	return &getShardAllocatedResourcesOutput{Resources: resources}, nil
}
