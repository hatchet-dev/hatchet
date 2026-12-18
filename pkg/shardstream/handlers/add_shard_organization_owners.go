package handlers

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
)

type addShardOrganizationOwnersInput struct {
	TenantID      uuid.UUID           `json:"tenant_id"`
	TenantMembers []tenantMemberInput `json:"tenant_members"`
}

type addShardOrganizationOwnersOutput struct{}

func (h *shard) addShardOrganizationOwners(ctx context.Context, input addShardOrganizationOwnersInput) (*addShardOrganizationOwnersOutput, error) {
	syncRepo := h.server.V1.Sync()
	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, syncRepo.Pool(), h.server.Logger)
	if err != nil {
		return nil, fmt.Errorf("error preparing transaction: %w", err)
	}
	defer rollback()

	// The control plane sends the ID each user has on this shard.
	for _, member := range input.TenantMembers {
		if _, err = syncRepo.SyncUpsertUser(ctx, tx, member.User); err != nil {
			return nil, fmt.Errorf("error upserting user %s: %w", member.User.ID, err)
		}
		memberParams := member.TenantMember
		memberParams.Userid = member.User.ID
		if _, err = syncRepo.SyncUpsertTenantMember(ctx, tx, memberParams); err != nil {
			return nil, fmt.Errorf("error upserting tenant member %s: %w", memberParams.ID, err)
		}
	}
	if err := commit(ctx); err != nil {
		return nil, fmt.Errorf("error committing transaction: %w", err)
	}
	return &addShardOrganizationOwnersOutput{}, nil
}
