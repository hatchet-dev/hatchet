// Package shardmanaged serves identity operations on an outbound shard stream.
package shardmanaged

import (
	"context"
	"encoding/json"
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
	"github.com/hatchet-dev/hatchet/pkg/shardstream"
)

// Function names are shared with the worker-based dispatch path.
const (
	ReadIdentityName   = "read-shard-identity"
	ApplyIdentityName  = "apply-shard-identity"
	SyncMembershipName = "sync-shard-membership"
	AcceptInviteName   = "accept-shard-tenant-invite"
	UpdateMemberName   = "update-shard-tenant-member"
	DeleteMemberName   = "delete-shard-tenant-member"
)

// Identity operates on the local shard only. It has no control-plane client.
type Identity struct {
	repo repository.SyncRepository
	l    *zerolog.Logger
}

// NewIdentity binds both stream and worker handlers to the same repository.
func NewIdentity(repo repository.SyncRepository, l *zerolog.Logger) *Identity {
	if l == nil {
		nop := zerolog.Nop()
		l = &nop
	}
	return &Identity{repo: repo, l: l}
}

// Handlers returns the identity functions available on a managed shard.
func (s *Identity) Handlers() map[string]shardstream.Handler {
	return map[string]shardstream.Handler{
		ReadIdentityName:   shardstream.JSONHandler(s.Read),
		ApplyIdentityName:  shardstream.JSONHandler(s.Apply),
		SyncMembershipName: shardstream.JSONHandler(s.SyncMembership),
		AcceptInviteName:   shardstream.JSONHandler(s.AcceptInvite),
		UpdateMemberName:   shardstream.JSONHandler(s.UpdateMember),
		DeleteMemberName:   shardstream.JSONHandler(s.DeleteMember),
	}
}

// Only the identity fields below cross the snapshot boundary. In particular,
// neither credentials nor email verification state are part of a diff.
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

// Snapshot returns the unwrapped enrollment snapshot. All three queries must
// see the same rows even when a membership is created during a drift check.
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

// ReadOutput is the stream and worker response envelope.
type ReadOutput struct {
	Snapshot *snapshot `json:"snapshot"`
}

// Read includes soft-deleted users and tenants in drift comparisons.
func (s *Identity) Read(ctx context.Context, _ struct{}) (*ReadOutput, error) {
	data, err := readSnapshot(ctx, s.repo)
	if err != nil {
		return nil, err
	}
	return &ReadOutput{Snapshot: data}, nil
}

type change struct {
	Kind   string  `json:"kind"`
	User   *user   `json:"user,omitempty"`
	Tenant *tenant `json:"tenant,omitempty"`
	Member *member `json:"member,omitempty"`
}

// ApplyInput contains the downward identity diff for this shard.
type ApplyInput struct {
	Changes []change `json:"changes"`
}

// Apply commits a whole diff or none of it. Users and tenants must exist
// before their memberships, regardless of the order in the payload.
func (s *Identity) Apply(ctx context.Context, input ApplyInput) (*struct{}, error) {
	var rows snapshot
	for _, c := range input.Changes {
		switch {
		case c.Kind == "user" && c.User != nil:
			rows.Users = append(rows.Users, *c.User)
		case c.Kind == "tenant" && c.Tenant != nil:
			rows.Tenants = append(rows.Tenants, *c.Tenant)
		case c.Kind == "member" && c.Member != nil:
			rows.Members = append(rows.Members, *c.Member)
		default:
			return nil, fmt.Errorf("apply shard identity: invalid change %q", c.Kind)
		}
	}
	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, s.repo.Pool(), s.l)
	if err != nil {
		return nil, fmt.Errorf("apply shard identity: %w", err)
	}
	defer rollback()

	if err := applyRows(ctx, s.repo, tx, rows); err != nil {
		return nil, err
	}
	if err := commit(ctx); err != nil {
		return nil, fmt.Errorf("commit shard identity: %w", err)
	}
	return &struct{}{}, nil
}

// OwnerAccess carries only Cloud-authoritative organization owners and their
// memberships. These are applied in the same transaction as the local bind.
type OwnerAccess struct {
	Users   []user   `json:"users"`
	Members []member `json:"members"`
}

// Apply installs the Cloud owner bypass without importing any verification flags.
func (a OwnerAccess) Apply(ctx context.Context, repo repository.SyncRepository, tx pgx.Tx) error {
	return applyRows(ctx, repo, tx, snapshot{Users: a.Users, Members: a.Members})
}

func applyRows(ctx context.Context, repo repository.SyncRepository, tx pgx.Tx, rows snapshot) error {
	for _, u := range rows.Users {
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
	for _, t := range rows.Tenants {
		if err := repo.UpsertShardIdentityTenant(ctx, tx, sqlcv1.UpsertShardIdentityTenantParams{
			ID:        t.ID,
			Name:      t.Name,
			Slug:      t.Slug,
			Createdat: sqlchelpers.TimestampFromTime(t.CreatedAt),
			Updatedat: sqlchelpers.TimestampFromTime(t.UpdatedAt),
			DeletedAt: optionalTimestamp(t.DeletedAt),
		}); err != nil {
			return fmt.Errorf("upsert tenant %s: %w", t.ID, err)
		}
	}
	for _, m := range rows.Members {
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
	return nil
}
