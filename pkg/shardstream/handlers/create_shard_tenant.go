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

	if h.enrolled {
		if input.Tenant.ID == uuid.Nil || len(input.TenantMembers) == 0 {
			return nil, fmt.Errorf("missing Cloud tenant or owners")
		}
		if _, err := sqlcv1.New().LockShardCloudLinks(ctx, tx); err != nil {
			return nil, err
		}
		if period := h.server.Runtime.Limits.DefaultTenantRetentionPeriod; period != "" {
			input.Tenant.Dataretentionperiod = period
		}
	}

	// Only the transaction that inserts the tenant may apply its initial snapshot.
	// A delayed retry could otherwise undo a rename or restore a removed owner.
	created, err := sqlcv1.New().SyncCreateTenant(ctx, tx, input.Tenant)
	if err != nil {
		return nil, fmt.Errorf("error creating tenant: %w", err)
	}
	if created == 0 {
		return &createShardTenantOutput{}, nil
	}
	if h.enrolled {
		params := h.server.DefaultTenantEntitlements.UpsertParams(input.Tenant.ID)
		if _, err := sqlcv1.New().UpsertTenantEntitlement(ctx, tx, params); err != nil {
			return nil, fmt.Errorf("error applying default tenant entitlements: %w", err)
		}
	}
	if _, err = syncRepo.SyncUpsertTenantAlertingSettings(ctx, tx, sqlcv1.SyncUpsertTenantAlertingSettingsParams{
		ID:       uuid.New(),
		Tenantid: input.Tenant.ID,
	}); err != nil {
		return nil, fmt.Errorf("error upserting tenant alerting settings: %w", err)
	}

	for _, member := range input.TenantMembers {
		if h.enrolled && member.TenantMember.Tenantid != input.Tenant.ID {
			return nil, fmt.Errorf("Cloud membership targets a different tenant")
		}
		if err := h.addMember(ctx, tx, member, true); err != nil {
			return nil, fmt.Errorf("error adding initial tenant member %s: %w", member.TenantMember.ID, err)
		}
	}
	if err := commit(ctx); err != nil {
		return nil, &shardstream.UnconfirmedError{Err: fmt.Errorf("commit tenant: %w", err)}
	}
	return &createShardTenantOutput{}, nil
}
