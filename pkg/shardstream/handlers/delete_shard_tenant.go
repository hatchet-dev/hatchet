package handlers

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

// deleteShardTenantInput carries the tenant ID and the new slug assigned at
// archive time. The shard archives the tenant and updates the slug so
// that the original slug remains available for re-creation.
type deleteShardTenantInput struct {
	TenantID uuid.UUID `json:"tenant_id"`
	NewSlug  string    `json:"new_slug"`
}

type deleteShardTenantOutput struct{}

func (h *shard) deleteShardTenant(ctx context.Context, input deleteShardTenantInput) (*deleteShardTenantOutput, error) {
	syncRepo := h.server.V1.Sync()
	err := syncRepo.SyncSoftDeleteTenant(ctx, syncRepo.Pool(), sqlcv1.SyncSoftDeleteTenantParams{
		ID:        input.TenantID,
		Slug:      input.NewSlug,
		Deletedat: sqlchelpers.TimestampFromTime(time.Now().UTC()),
	})
	if err != nil {
		return nil, fmt.Errorf("error soft-deleting tenant %s: %w", input.TenantID, err)
	}
	return &deleteShardTenantOutput{}, nil
}
