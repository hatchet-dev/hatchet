package handlers

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/shardstream"
)

type tenantMemberInput struct {
	TenantMember sqlcv1.SyncUpsertTenantMemberParams `json:"tenantMember"`
	User         sqlcv1.SyncUpsertUserParams         `json:"user"`
}

type createShardTenantInput struct {
	Tenant        sqlcv1.SyncCreateTenantParams `json:"tenant"`
	TenantMembers []tenantMemberInput           `json:"tenantMembers"`
}

type createShardTenantOutput struct{}

func (h *shard) createShardTenant(ctx context.Context, input createShardTenantInput) (*createShardTenantOutput, error) {
	syncRepo := h.server.V1.Sync()
	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, syncRepo.Pool(), h.server.Logger)
	if err != nil {
		return nil, fmt.Errorf("error preparing transaction: %w", err)
	}
	defer rollback()

	// Only the transaction that inserts the tenant may apply its initial snapshot.
	// A delayed retry could otherwise undo a rename or restore a removed owner.
	created, err := sqlcv1.New().SyncCreateTenant(ctx, tx, input.Tenant)
	if err != nil {
		return nil, fmt.Errorf("error creating tenant: %w", err)
	}
	if created == 0 {
		return &createShardTenantOutput{}, nil
	}
	if _, err = syncRepo.SyncUpsertTenantAlertingSettings(ctx, tx, sqlcv1.SyncUpsertTenantAlertingSettingsParams{
		ID:       uuid.New(),
		Tenantid: input.Tenant.ID,
	}); err != nil {
		return nil, fmt.Errorf("error upserting tenant alerting settings: %w", err)
	}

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
		return nil, &shardstream.UnconfirmedError{Err: fmt.Errorf("commit tenant: %w", err)}
	}
	return &createShardTenantOutput{}, nil
}
