package handlers

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func TestMatchesInvite(t *testing.T) {
	member := sqlcv1.TenantMember{ID: uuid.New(), TenantId: uuid.New(), UserId: uuid.New(), Role: "MEMBER"}
	allow := false
	input := tenantMemberInput{
		User: sqlcv1.SyncUpsertUserParams{ID: member.UserId},
		TenantMember: sqlcv1.SyncUpsertTenantMemberParams{
			ID: member.ID, Tenantid: member.TenantId, Role: member.Role, CanViewPayloads: &allow,
		},
	}
	require.True(t, matchesInvite(&member, input))

	stale := member
	stale.Role = "OWNER"
	require.False(t, matchesInvite(&stale, input))

	stale = member
	stale.CanViewPayloads = true
	require.False(t, matchesInvite(&stale, input))
	allow = true
	require.False(t, matchesInvite(&member, input))
	require.True(t, matchesInvite(&stale, input))

	input.TenantMember.CanViewPayloads = nil
	require.True(t, matchesInvite(&member, input))
	require.True(t, matchesInvite(&stale, input))
}
