package handlers

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
)

type removeShardOrganizationOwnersInput struct {
	TenantID  uuid.UUID   `json:"tenant_id"`
	MemberIDs []uuid.UUID `json:"member_ids"`
}

type removeShardOrganizationOwnersOutput struct{}

func (h *shard) removeShardOrganizationOwners(ctx context.Context, input removeShardOrganizationOwnersInput) (*removeShardOrganizationOwnersOutput, error) {
	syncRepo := h.server.V1.Sync()
	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, syncRepo.Pool(), h.server.Logger)
	if err != nil {
		return nil, fmt.Errorf("error preparing transaction: %w", err)
	}
	defer rollback()

	for _, memberID := range input.MemberIDs {
		if err := syncRepo.SyncDeleteTenantMember(ctx, tx, memberID); err != nil {
			return nil, fmt.Errorf("error deleting tenant member %s: %w", memberID, err)
		}
	}
	if err := commit(ctx); err != nil {
		return nil, fmt.Errorf("error committing transaction: %w", err)
	}
	return &removeShardOrganizationOwnersOutput{}, nil
}
