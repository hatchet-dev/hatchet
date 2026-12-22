package handlers

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository"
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

	if h.enrolled {
		if input.TenantID == uuid.Nil {
			return nil, errors.New("missing Cloud membership tenant")
		}
		if _, err := sqlcv1.New().LockShardCloudLinks(ctx, tx); err != nil {
			return nil, err
		}
	}

	// Removes first to avoid conflicts if a member ID is being re-used.
	for _, memberID := range input.ToRemove {
		if err := h.deleteMember(ctx, tx, memberID, input.TenantID); err != nil {
			return nil, fmt.Errorf("error deleting tenant member %s: %w", memberID, err)
		}
	}

	// In-place role updates — no ID change, no user upsert needed.
	for _, update := range input.ToUpdate {
		id, err := h.localMemberID(ctx, tx, update.ID, input.TenantID)
		if err != nil {
			return nil, err
		}
		if _, err := syncRepo.SyncUpdateTenantMember(ctx, tx, sqlcv1.SyncUpdateTenantMemberParams{
			ID:              id,
			Role:            enums.TenantMemberRole(update.Role),
			CanViewPayloads: &update.CanViewPayloads,
			Updatedat:       sqlchelpers.TimestampFromTime(time.Now().UTC()),
		}); err != nil {
			return nil, fmt.Errorf("error updating tenant member %s: %w", update.ID, err)
		}
	}

	for _, member := range input.TenantMembers {
		if h.enrolled && member.TenantMember.Tenantid != input.TenantID {
			return nil, repository.ErrShardIdentityMemberRetarget
		}
		if err := h.addMember(ctx, tx, member, true); err != nil {
			return nil, fmt.Errorf("error adding tenant member %s: %w", member.TenantMember.ID, err)
		}
	}

	if err := commit(ctx); err != nil {
		return nil, fmt.Errorf("error committing transaction: %w", err)
	}
	return &syncShardMembershipOutput{}, nil
}

func (h *shard) addMember(ctx context.Context, tx pgx.Tx, input tenantMemberInput, fromSync bool) error {
	repo := h.server.V1.Sync()
	m := input.TenantMember
	if !h.enrolled {
		user, err := repo.SyncUpsertUser(ctx, tx, input.User)
		if err != nil {
			return err
		}
		m.Userid = user.ID
		_, err = repo.SyncUpsertTenantMember(ctx, tx, m)
		return err
	}

	if m.Userid != input.User.ID || m.CanViewPayloads == nil || (!fromSync && !input.User.Emailverified) {
		return errors.New("invalid Cloud membership grant")
	}
	if err := repo.LinkShardCloudUser(ctx, tx, input.User); err != nil {
		return err
	}
	return repo.GrantShardCloudMember(ctx, tx, sqlcv1.GrantShardCloudMemberParams{
		CloudID: m.ID, CloudUserID: m.Userid, TenantID: m.Tenantid,
		Role: m.Role, CanViewPayloads: *m.CanViewPayloads, GrantedAt: m.Createdat,
		Restore: fromSync, Active: fromSync,
	})
}

func (h *shard) localMemberID(ctx context.Context, db sqlcv1.DBTX, id, tenantID uuid.UUID) (uuid.UUID, error) {
	if !h.enrolled {
		return id, nil
	}
	link, err := sqlcv1.New().GetShardCloudMember(ctx, db, id)
	if err != nil {
		return uuid.Nil, err
	}
	if tenantID != uuid.Nil && link.TenantID != tenantID {
		return uuid.Nil, repository.ErrShardIdentityMemberRetarget
	}
	if link.LocalID == nil {
		return uuid.Nil, pgx.ErrNoRows
	}
	return *link.LocalID, nil
}

func (h *shard) deleteMember(ctx context.Context, db sqlcv1.DBTX, id, tenantID uuid.UUID) error {
	localID, err := h.localMemberID(ctx, db, id, tenantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return h.server.V1.Sync().SyncDeleteTenantMember(ctx, db, localID)
}

// Serialize an enrolled write with grant replacement. An older member ID
// must never update or remove a newer grant sharing its local member row.
func (h *shard) writeMember(ctx context.Context, write func(sqlcv1.DBTX) error) error {
	db := h.server.V1.Sync().Pool()
	if !h.enrolled {
		return write(db)
	}
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if _, err := sqlcv1.New().LockShardCloudLinks(ctx, tx); err != nil {
			return err
		}
		return write(tx)
	})
}
