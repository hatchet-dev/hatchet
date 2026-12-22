package handlers

import (
	"context"
	"fmt"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/shardstream"
)

type acceptShardTenantInviteInput struct {
	TenantMember tenantMemberInput `json:"tenant_member"`
}

type acceptShardTenantInviteOutput struct{}

func (h *shard) acceptShardTenantInvite(ctx context.Context, input acceptShardTenantInviteInput) (*acceptShardTenantInviteOutput, error) {
	syncRepo := h.server.V1.Sync()
	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, syncRepo.Pool(), h.server.Logger)
	if err != nil {
		return nil, fmt.Errorf("error preparing transaction: %w", err)
	}
	defer rollback()

	// The control plane sends the ID the user has on this shard.
	upsertedUser, err := syncRepo.SyncUpsertUser(ctx, tx, input.TenantMember.User)
	if err != nil {
		return nil, fmt.Errorf("error upserting user %s: %w", input.TenantMember.User.ID, err)
	}

	memberParams := input.TenantMember.TenantMember
	memberParams.Userid = upsertedUser.ID
	if _, err = syncRepo.SyncUpsertTenantMember(ctx, tx, memberParams); err != nil {
		return nil, fmt.Errorf("error upserting tenant member %s: %w", memberParams.ID, err)
	}
	if err := commit(ctx); err != nil {
		return nil, &shardstream.UnconfirmedError{Err: fmt.Errorf("commit invite: %w", err)}
	}
	return &acceptShardTenantInviteOutput{}, nil
}
