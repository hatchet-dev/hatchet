package handlers

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

type deleteShardTenantMemberInput struct {
	MemberID uuid.UUID `json:"member_id"`
}

type deleteShardTenantMemberOutput struct{}

func (h *shard) deleteShardTenantMember(ctx context.Context, input deleteShardTenantMemberInput) (*deleteShardTenantMemberOutput, error) {
	err := h.writeMember(ctx, func(db sqlcv1.DBTX) error {
		return h.deleteMember(ctx, db, input.MemberID, uuid.Nil)
	})
	if err != nil {
		return nil, fmt.Errorf("error deleting tenant member %s: %w", input.MemberID, err)
	}
	return &deleteShardTenantMemberOutput{}, nil
}
