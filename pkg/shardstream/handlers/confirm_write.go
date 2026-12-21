package handlers

import (
	"context"
	"fmt"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

// The tenant and its initial members are committed in one transaction.
func (h *shard) confirmCreateTenant(ctx context.Context, input createShardTenantInput) (*createShardTenantOutput, error) {
	if _, err := sqlcv1.New().GetTenantByID(ctx, h.server.V1.Sync().Pool(), input.Tenant.ID); err != nil {
		return nil, fmt.Errorf("confirm tenant %s: %w", input.Tenant.ID, err)
	}
	return &createShardTenantOutput{}, nil
}

func (h *shard) confirmAcceptInvite(ctx context.Context, input acceptShardTenantInviteInput) (*acceptShardTenantInviteOutput, error) {
	want := input.TenantMember.TenantMember
	member, err := sqlcv1.New().GetTenantMemberByID(ctx, h.server.V1.Sync().Pool(), want.ID)
	if err != nil {
		return nil, fmt.Errorf("confirm member %s: %w", want.ID, err)
	}
	if !matchesInvite(member, input.TenantMember) {
		return nil, fmt.Errorf("member %s does not match invite", want.ID)
	}
	return &acceptShardTenantInviteOutput{}, nil
}

func matchesInvite(member *sqlcv1.TenantMember, input tenantMemberInput) bool {
	want := input.TenantMember
	// An invite can update an existing membership. An omitted payload
	// permission leaves the existing value unchanged on upsert.
	return member.TenantId == want.Tenantid && member.UserId == input.User.ID &&
		member.Role == want.Role &&
		(want.CanViewPayloads == nil || member.CanViewPayloads == *want.CanViewPayloads)
}
