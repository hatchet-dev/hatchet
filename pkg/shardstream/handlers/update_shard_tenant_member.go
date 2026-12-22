package handlers

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

type updateShardTenantMemberInput struct {
	MemberID        uuid.UUID              `json:"member_id"`
	Role            enums.TenantMemberRole `json:"role"`
	CanViewPayloads bool                   `json:"can_view_payloads"`
	UpdatedAt       pgtype.Timestamp       `json:"updated_at"`
}

type updateShardTenantMemberOutput struct{}

func (h *shard) updateShardTenantMember(ctx context.Context, input updateShardTenantMemberInput) (*updateShardTenantMemberOutput, error) {
	err := h.writeMember(ctx, func(db sqlcv1.DBTX) error {
		id, err := h.localMemberID(ctx, db, input.MemberID, uuid.Nil)
		if err != nil {
			return err
		}
		_, err = h.server.V1.Sync().SyncUpdateTenantMember(ctx, db, sqlcv1.SyncUpdateTenantMemberParams{
			ID:              id,
			Role:            input.Role,
			CanViewPayloads: &input.CanViewPayloads,
			Updatedat:       input.UpdatedAt,
		})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("error updating tenant member %s: %w", input.MemberID, err)
	}
	return &updateShardTenantMemberOutput{}, nil
}
