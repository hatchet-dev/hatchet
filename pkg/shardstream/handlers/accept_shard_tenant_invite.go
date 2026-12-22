package handlers

import (
	"context"
	"fmt"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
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

	if h.enrolled {
		if _, err := sqlcv1.New().LockShardCloudLinks(ctx, tx); err != nil {
			return nil, err
		}
	}

	if err := h.addMember(ctx, tx, input.TenantMember, false); err != nil {
		return nil, fmt.Errorf("accept tenant invite: %w", err)
	}
	if err := commit(ctx); err != nil {
		return nil, &shardstream.UnconfirmedError{Err: fmt.Errorf("commit invite: %w", err)}
	}
	return &acceptShardTenantInviteOutput{}, nil
}
