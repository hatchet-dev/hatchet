package handlers

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
)

type getShardTenantsUsageInput struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

type shardTenantUsage struct {
	TenantId     uuid.UUID `json:"tenantId"`
	TaskRunCount int64     `json:"taskRunCount"`
	EventCount   int64     `json:"eventCount"`
}

type getShardTenantsUsageOutput struct {
	Start        time.Time           `json:"start"`
	End          time.Time           `json:"end"`
	TenantsUsage []*shardTenantUsage `json:"tenantsUsage"`
}

func (h *shard) getShardTenantsUsage(ctx context.Context, input getShardTenantsUsageInput) (*getShardTenantsUsageOutput, error) {
	if input.Start.IsZero() {
		return nil, fmt.Errorf("start is required")
	}
	if input.End.IsZero() {
		return nil, fmt.Errorf("end is required")
	}
	if !input.Start.Before(input.End) {
		return nil, fmt.Errorf("start (%s) must be before end (%s)", input.Start, input.End)
	}

	if h.meters == nil {
		return nil, errMeteringUnavailable
	}
	rows, err := h.meters.GetUsageByTenant(ctx, input.Start, input.End)
	if err != nil {
		return nil, fmt.Errorf("error getting tenant usage: %w", err)
	}

	tenantsUsage := make([]*shardTenantUsage, 0, len(rows))
	for _, row := range rows {
		tenantsUsage = append(tenantsUsage, &shardTenantUsage{
			TenantId:     row.TenantID,
			TaskRunCount: row.TaskRunCount,
			EventCount:   row.EventCount,
		})
	}

	return &getShardTenantsUsageOutput{
		Start:        input.Start,
		End:          input.End,
		TenantsUsage: tenantsUsage,
	}, nil
}
