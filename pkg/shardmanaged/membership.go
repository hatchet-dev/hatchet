package shardmanaged

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

// TenantMemberInput pairs a membership with the user's shard-local identity.
type TenantMemberInput struct {
	TenantMember sqlcv1.SyncUpsertTenantMemberParams `json:"tenantMember"`
	User         sqlcv1.SyncUpsertUserParams         `json:"user"`
}

// TenantMemberRoleUpdate changes permissions without replacing the member ID.
type TenantMemberRoleUpdate struct {
	ID              uuid.UUID `json:"id"`
	Role            string    `json:"role"`
	CanViewPayloads bool      `json:"can_view_payloads"`
}

// MembershipInput is one tenant's organization membership delta.
type MembershipInput struct {
	TenantID      uuid.UUID                `json:"tenant_id"`
	TenantMembers []TenantMemberInput      `json:"tenant_members,omitempty"`
	ToRemove      []uuid.UUID              `json:"to_remove,omitempty"`
	ToUpdate      []TenantMemberRoleUpdate `json:"to_update,omitempty"`
}

// AcceptInviteInput carries the new shard user and membership together.
type AcceptInviteInput struct {
	TenantMember TenantMemberInput `json:"tenant_member"`
}

// AcceptInvite uses the same atomic upserts as organization membership sync.
func (s *Identity) AcceptInvite(ctx context.Context, input AcceptInviteInput) (*struct{}, error) {
	return s.SyncMembership(ctx, MembershipInput{
		TenantID:      input.TenantMember.TenantMember.Tenantid,
		TenantMembers: []TenantMemberInput{input.TenantMember},
	})
}

// DeleteMemberInput identifies the shard-local membership to remove.
type DeleteMemberInput struct {
	MemberID uuid.UUID `json:"member_id"`
}

// DeleteMember removes membership without deleting the user.
func (s *Identity) DeleteMember(ctx context.Context, input DeleteMemberInput) (*struct{}, error) {
	if err := s.repo.SyncDeleteTenantMember(ctx, s.repo.Pool(), input.MemberID); err != nil {
		return nil, fmt.Errorf("delete tenant member %s: %w", input.MemberID, err)
	}
	return &struct{}{}, nil
}

// UpdateMemberInput carries a single permission change with its source timestamp.
type UpdateMemberInput struct {
	MemberID        uuid.UUID              `json:"member_id"`
	Role            enums.TenantMemberRole `json:"role"`
	CanViewPayloads bool                   `json:"can_view_payloads"`
	UpdatedAt       pgtype.Timestamp       `json:"updated_at"`
}

// UpdateMember updates permissions without changing either foreign key.
func (s *Identity) UpdateMember(ctx context.Context, input UpdateMemberInput) (*struct{}, error) {
	if err := s.updateMember(ctx, s.repo.Pool(), input); err != nil {
		return nil, err
	}
	return &struct{}{}, nil
}

func (s *Identity) updateMember(ctx context.Context, db sqlcv1.DBTX, input UpdateMemberInput) error {
	_, err := s.repo.SyncUpdateTenantMember(ctx, db, sqlcv1.SyncUpdateTenantMemberParams{
		ID:              input.MemberID,
		Role:            input.Role,
		CanViewPayloads: &input.CanViewPayloads,
		Updatedat:       input.UpdatedAt,
	})
	if err != nil {
		return fmt.Errorf("update tenant member %s: %w", input.MemberID, err)
	}
	return nil
}

// SyncMembership applies removals before additions so a replacement can
// reuse an ID without a uniqueness conflict. The entire change is atomic.
func (s *Identity) SyncMembership(ctx context.Context, input MembershipInput) (*struct{}, error) {
	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, s.repo.Pool(), s.l)
	if err != nil {
		return nil, fmt.Errorf("begin membership sync: %w", err)
	}
	defer rollback()

	for _, id := range input.ToRemove {
		if err := s.repo.SyncDeleteTenantMember(ctx, tx, id); err != nil {
			return nil, fmt.Errorf("delete tenant member %s: %w", id, err)
		}
	}
	for _, update := range input.ToUpdate {
		if err := s.updateMember(ctx, tx, UpdateMemberInput{
			MemberID:        update.ID,
			Role:            enums.TenantMemberRole(update.Role),
			CanViewPayloads: update.CanViewPayloads,
			UpdatedAt:       sqlchelpers.TimestampFromTime(time.Now().UTC()),
		}); err != nil {
			return nil, err
		}
	}
	for _, m := range input.TenantMembers {
		params := m.TenantMember
		if params.Tenantid != input.TenantID {
			return nil, fmt.Errorf("tenant member %s does not belong to tenant %s", params.ID, input.TenantID)
		}
		u, err := s.repo.SyncUpsertUser(ctx, tx, m.User)
		if err != nil {
			return nil, fmt.Errorf("upsert user %s: %w", m.User.ID, err)
		}
		params.Userid = u.ID
		if _, err := s.repo.SyncUpsertTenantMember(ctx, tx, params); err != nil {
			return nil, fmt.Errorf("upsert tenant member %s: %w", params.ID, err)
		}
	}
	if err := commit(ctx); err != nil {
		return nil, fmt.Errorf("commit membership sync: %w", err)
	}
	return &struct{}{}, nil
}
