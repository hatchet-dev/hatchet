package handlers

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

// updateShardTenantInput is the name change pushed by the control plane.
// The slug is intentionally absent: a rename must not change it.
type updateShardTenantInput struct {
	TenantID  uuid.UUID        `json:"tenant_id"`
	Name      string           `json:"name"`
	UpdatedAt pgtype.Timestamp `json:"updated_at"`
}

type updateShardTenantOutput struct{}

func (h *shard) updateShardTenant(ctx context.Context, input updateShardTenantInput) (*updateShardTenantOutput, error) {
	if input.Name == "" {
		return nil, fmt.Errorf("tenant name is required")
	}
	syncRepo := h.server.V1.Sync()
	_, err := syncRepo.SyncUpdateTenant(ctx, syncRepo.Pool(), sqlcv1.SyncUpdateTenantParams{
		ID:        input.TenantID,
		Name:      sqlchelpers.TextFromStr(input.Name),
		Updatedat: input.UpdatedAt,
	})
	if err != nil {
		return nil, fmt.Errorf("error updating tenant %s: %w", input.TenantID, err)
	}
	return &updateShardTenantOutput{}, nil
}
