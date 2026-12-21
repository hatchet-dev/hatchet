// Package shardmanaged handles the initial owner handoff for an enrolled installation.
package shardmanaged

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

// Only the identity fields below cross the snapshot boundary. In particular,
// credentials and email verification state stay local.
type user struct {
	ID        uuid.UUID  `json:"id"`
	Email     string     `json:"email"`
	Name      *string    `json:"name"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	DeletedAt *time.Time `json:"deleted_at"`
}

type tenant struct {
	ID        uuid.UUID  `json:"id"`
	Name      string     `json:"name"`
	Slug      string     `json:"slug"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	DeletedAt *time.Time `json:"deleted_at"`
}

type member struct {
	ID              uuid.UUID              `json:"id"`
	TenantID        uuid.UUID              `json:"tenant_id"`
	UserID          uuid.UUID              `json:"user_id"`
	Role            enums.TenantMemberRole `json:"role"`
	CanViewPayloads bool                   `json:"can_view_payloads"`
	CreatedAt       time.Time              `json:"created_at"`
	UpdatedAt       time.Time              `json:"updated_at"`
}

type snapshot struct {
	Users   []user   `json:"users"`
	Tenants []tenant `json:"tenants"`
	Members []member `json:"members"`
}

// Matches maxItems for each collection in the control-plane ShardIdentitySnapshot schema.
const maxSnapshotRows = 10_000

var ErrSnapshotTooLarge = errors.New("Cloud enrollment snapshot is too large")

// Snapshot returns the unwrapped enrollment snapshot. All three queries must
// see the same rows even when a membership is created during enrollment.
func Snapshot(ctx context.Context, repo repository.SyncRepository) (json.RawMessage, error) {
	data, err := readSnapshot(ctx, repo)
	if err != nil {
		return nil, err
	}
	return json.Marshal(data)
}

func readSnapshot(ctx context.Context, repo repository.SyncRepository) (*snapshot, error) {
	tx, err := repo.Pool().BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("begin shard snapshot: %w", err)
	}
	l := zerolog.Nop()
	defer sqlchelpers.DeferRollback(ctx, &l, tx.Rollback)

	users, err := repo.ListShardIdentityUsers(ctx, tx)
	if err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}
	tenants, err := repo.ListShardIdentityTenants(ctx, tx)
	if err != nil {
		return nil, fmt.Errorf("list tenants: %w", err)
	}
	members, err := repo.ListShardIdentityMembers(ctx, tx)
	if err != nil {
		return nil, fmt.Errorf("list members: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit shard snapshot: %w", err)
	}
	if max(len(users), len(tenants), len(members)) > maxSnapshotRows {
		return nil, fmt.Errorf("%w: limit is %d per collection, found %d users, %d tenants and %d memberships",
			ErrSnapshotTooLarge, maxSnapshotRows, len(users), len(tenants), len(members))
	}

	// An empty collection is an array, not a missing part of the snapshot.
	data := &snapshot{
		Users:   make([]user, len(users)),
		Tenants: make([]tenant, len(tenants)),
		Members: make([]member, len(members)),
	}
	for i, row := range users {
		data.Users[i] = user{
			ID: row.ID, Email: row.Email, Name: sqlchelpers.TextToPtr(row.Name),
			CreatedAt: row.CreatedAt.Time, UpdatedAt: row.UpdatedAt.Time, DeletedAt: deletedAt(row.DeletedAt),
		}
	}
	for i, row := range tenants {
		data.Tenants[i] = tenant{
			ID: row.ID, Name: row.Name, Slug: row.Slug,
			CreatedAt: row.CreatedAt.Time, UpdatedAt: row.UpdatedAt.Time, DeletedAt: deletedAt(row.DeletedAt),
		}
	}
	for i, row := range members {
		data.Members[i] = member{
			ID: row.ID, TenantID: row.TenantId, UserID: row.UserId,
			Role: row.Role, CanViewPayloads: row.CanViewPayloads,
			CreatedAt: row.CreatedAt.Time, UpdatedAt: row.UpdatedAt.Time,
		}
	}
	return data, nil
}

func deletedAt(ts pgtype.Timestamp) *time.Time {
	if !ts.Valid {
		return nil
	}
	return &ts.Time
}

func optionalTimestamp(t *time.Time) pgtype.Timestamp {
	if t == nil {
		return pgtype.Timestamp{}
	}
	return sqlchelpers.TimestampFromTime(*t)
}

var ErrIncompleteOwnerAccess = errors.New("the control plane did not return complete owner access for this installation")

// OwnerAccess carries only Cloud-authoritative organization owners and their
// memberships. These are applied in the same transaction as the local bind.
type OwnerAccess struct {
	Users   []user   `json:"users"`
	Members []member `json:"members"`
}

// Apply installs the Cloud owner bypass without importing any verification flags.
func (a OwnerAccess) Apply(ctx context.Context, repo repository.SyncRepository, tx pgx.Tx) error {
	if a.Users == nil || a.Members == nil {
		return ErrIncompleteOwnerAccess
	}
	tenants, err := repo.ListShardIdentityTenants(ctx, tx)
	if err != nil {
		return err
	}
	owners := make(map[uuid.UUID]bool, len(a.Users))
	for _, u := range a.Users {
		owners[u.ID] = true
		if err := repo.UpsertShardIdentityUser(ctx, tx, sqlcv1.UpsertShardIdentityUserParams{
			ID:        u.ID,
			Email:     u.Email,
			Name:      sqlchelpers.TextFromMaybeStr(u.Name),
			Createdat: sqlchelpers.TimestampFromTime(u.CreatedAt),
			Updatedat: sqlchelpers.TimestampFromTime(u.UpdatedAt),
			DeletedAt: optionalTimestamp(u.DeletedAt),
		}); err != nil {
			return fmt.Errorf("upsert user %s: %w", u.ID, err)
		}
	}
	granted := make(map[uuid.UUID]bool)
	for _, t := range tenants {
		if !t.DeletedAt.Valid {
			granted[t.ID] = false
		}
	}
	for _, m := range a.Members {
		if _, active := granted[m.TenantID]; !active || !owners[m.UserID] || m.Role != enums.TenantMemberRoleOWNER || !m.CanViewPayloads {
			return ErrIncompleteOwnerAccess
		}
		granted[m.TenantID] = true
		if err := repo.UpsertShardIdentityMember(ctx, tx, sqlcv1.UpsertShardIdentityMemberParams{
			ID:              m.ID,
			Tenantid:        m.TenantID,
			Userid:          m.UserID,
			Role:            m.Role,
			Canviewpayloads: m.CanViewPayloads,
			Createdat:       sqlchelpers.TimestampFromTime(m.CreatedAt),
			Updatedat:       sqlchelpers.TimestampFromTime(m.UpdatedAt),
		}); err != nil {
			return fmt.Errorf("upsert member %s: %w", m.ID, err)
		}
	}
	for _, ok := range granted {
		if !ok {
			return ErrIncompleteOwnerAccess
		}
	}
	return nil
}
