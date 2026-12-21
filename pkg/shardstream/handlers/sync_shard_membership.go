package handlers

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

type tenantMemberRoleUpdate struct {
	ID              uuid.UUID `json:"id"`
	Role            string    `json:"role"`
	CanViewPayloads bool      `json:"can_view_payloads"`
}

// syncShardMembershipInput carries the add, update, and remove payloads for one shard tenant.
type syncShardMembershipInput struct {
	TenantID      uuid.UUID                `json:"tenant_id"`
	TenantMembers []tenantMemberInput      `json:"tenant_members,omitempty"`
	ToRemove      []uuid.UUID              `json:"to_remove,omitempty"`
	ToUpdate      []tenantMemberRoleUpdate `json:"to_update,omitempty"`
}

type syncShardMembershipOutput struct{}

// Apply all membership changes for the tenant in one transaction.
func (h *shard) syncShardMembership(ctx context.Context, input syncShardMembershipInput) (*syncShardMembershipOutput, error) {
	syncRepo := h.server.V1.Sync()
	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, syncRepo.Pool(), h.server.Logger)
	if err != nil {
		return nil, fmt.Errorf("error preparing transaction: %w", err)
	}
	defer rollback()

	// Removes first to avoid conflicts if a member ID is being re-used.
	for _, memberID := range input.ToRemove {
		if err := syncRepo.SyncDeleteTenantMember(ctx, tx, memberID); err != nil {
			return nil, fmt.Errorf("error deleting tenant member %s: %w", memberID, err)
		}
	}

	// In-place role updates — no ID change, no user upsert needed.
	for _, update := range input.ToUpdate {
		if _, err := syncRepo.SyncUpdateTenantMember(ctx, tx, sqlcv1.SyncUpdateTenantMemberParams{
			ID:              update.ID,
			Role:            enums.TenantMemberRole(update.Role),
			CanViewPayloads: &update.CanViewPayloads,
			Updatedat:       sqlchelpers.TimestampFromTime(time.Now().UTC()),
		}); err != nil {
			return nil, fmt.Errorf("error updating tenant member %s: %w", update.ID, err)
		}
	}

	// The control plane sends the ID each user has on this shard.
	for _, member := range input.TenantMembers {
		upserted, err := syncRepo.SyncUpsertUser(ctx, tx, member.User)
		if err != nil {
			return nil, fmt.Errorf("error upserting user %s: %w", member.User.ID, err)
		}

		memberParams := member.TenantMember
		memberParams.Userid = upserted.ID
		if _, err = syncRepo.SyncUpsertTenantMember(ctx, tx, memberParams); err != nil {
			return nil, fmt.Errorf("error upserting tenant member %s: %w", memberParams.ID, err)
		}
	}

	if err := commit(ctx); err != nil {
		return nil, fmt.Errorf("error committing transaction: %w", err)
	}
	return &syncShardMembershipOutput{}, nil
}
