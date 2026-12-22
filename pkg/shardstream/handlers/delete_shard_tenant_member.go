package handlers

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

type deleteShardTenantMemberInput struct {
	MemberID uuid.UUID `json:"member_id"`
}

type deleteShardTenantMemberOutput struct{}

func (h *shard) deleteShardTenantMember(ctx context.Context, input deleteShardTenantMemberInput) (*deleteShardTenantMemberOutput, error) {
	syncRepo := h.server.V1.Sync()
	if err := syncRepo.SyncDeleteTenantMember(ctx, syncRepo.Pool(), input.MemberID); err != nil {
		return nil, fmt.Errorf("error deleting tenant member %s: %w", input.MemberID, err)
	}
	return &deleteShardTenantMemberOutput{}, nil
}
