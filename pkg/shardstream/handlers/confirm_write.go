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
	db := h.server.V1.Sync().Pool()
	var member *sqlcv1.TenantMember
	var err error
	if h.enrolled {
		if want.Userid != input.TenantMember.User.ID || want.CanViewPayloads == nil || !input.TenantMember.User.Emailverified {
			return nil, fmt.Errorf("invalid Cloud invite for member %s", want.ID)
		}
		member, err = sqlcv1.New().GetShardCloudInviteMember(ctx, db, sqlcv1.GetShardCloudInviteMemberParams{
			CloudID: want.ID, CloudUserID: want.Userid, TenantID: want.Tenantid,
		})
		if err == nil {
			input.TenantMember.User.ID = member.UserId
		}
	} else {
		member, err = sqlcv1.New().GetTenantMemberByID(ctx, db, want.ID)
	}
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
