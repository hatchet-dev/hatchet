package handlers

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

type getShardTenantResourceLimitsInput struct {
	TenantID uuid.UUID `json:"tenant_id"`
}

type shardTenantResourceLimit struct {
	ID         uuid.UUID           `json:"id"`
	CreatedAt  time.Time           `json:"created_at"`
	UpdatedAt  time.Time           `json:"updated_at"`
	Resource   enums.LimitResource `json:"resource"`
	LimitValue int32               `json:"limit_value"`
	AlarmValue *int32              `json:"alarm_value,omitempty"`
	Value      int32               `json:"value"`
	Window     *string             `json:"window,omitempty"`
	LastRefill *time.Time          `json:"last_refill,omitempty"`
}

type getShardTenantResourceLimitsOutput struct {
	Limits []shardTenantResourceLimit `json:"limits"`
}

func (h *shard) getShardTenantResourceLimits(ctx context.Context, input getShardTenantResourceLimitsInput) (*getShardTenantResourceLimitsOutput, error) {
	if input.TenantID == uuid.Nil {
		return nil, fmt.Errorf("tenant id is required")
	}

	limits, err := h.server.V1.TenantLimit().GetLimits(ctx, input.TenantID)
	if err != nil {
		return nil, fmt.Errorf("error getting tenant resource limits %s: %w", input.TenantID, err)
	}

	out := make([]shardTenantResourceLimit, 0, len(limits))
	for _, limit := range limits {
		out = append(out, shardTenantResourceLimitFromSQLC(limit))
	}

	return &getShardTenantResourceLimitsOutput{Limits: out}, nil
}

func shardTenantResourceLimitFromSQLC(limit *sqlcv1.TenantResourceLimit) shardTenantResourceLimit {
	out := shardTenantResourceLimit{
		ID:         limit.ID,
		CreatedAt:  limit.CreatedAt.Time,
		UpdatedAt:  limit.UpdatedAt.Time,
		Resource:   limit.Resource,
		LimitValue: limit.LimitValue,
		Value:      limit.Value,
	}

	if limit.AlarmValue.Valid {
		alarmValue := limit.AlarmValue.Int32
		out.AlarmValue = &alarmValue
	}
	if limit.Window.Valid && limit.Window.String != "" {
		window := limit.Window.String
		out.Window = &window
	}
	if limit.LastRefill.Valid {
		lastRefill := limit.LastRefill.Time
		out.LastRefill = &lastRefill
	}

	return out
}
