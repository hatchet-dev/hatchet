package repository

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/pkg/repository/fairpool"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

// SyncRepository provides database access for syncing tenants, users,
// tenant memberships, and invites from an external source.
//
// Callers manage their own transactions via Pool():
//
//	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, repo.Pool(), l)
//	if err != nil {
//		return err
//	}
//	defer rollback()
//	repo.SyncUpsertTenant(ctx, tx, ...)
//	repo.SyncUpsertUser(ctx, tx, ...)
//	commit(ctx)
//
// All queries require explicit id, createdAt, and updatedAt values —
// no gen_random_uuid() or NOW() defaults are called server-side.
type SyncRepository interface {
	// Pool returns a handle capped with shared engine work so callers can start their own transactions.
	Pool() fairpool.Handle

	SyncUpsertTenant(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.SyncUpsertTenantParams) (*sqlcv1.Tenant, error)
	SyncUpdateTenant(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.SyncUpdateTenantParams) (*sqlcv1.Tenant, error)
	SyncSoftDeleteTenant(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.SyncSoftDeleteTenantParams) error

	SyncUpsertUser(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.SyncUpsertUserParams) (*sqlcv1.User, error)
	SyncListUsers(ctx context.Context, db sqlcv1.DBTX) ([]*sqlcv1.SyncListUsersRow, error)

	SyncUpsertTenantInvite(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.SyncUpsertTenantInviteParams) (*sqlcv1.TenantInviteLink, error)
	SyncUpdateTenantInvite(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.SyncUpdateTenantInviteParams) (*sqlcv1.TenantInviteLink, error)
	SyncDeleteTenantInvite(ctx context.Context, db sqlcv1.DBTX, id uuid.UUID) error

	SyncUpsertTenantMember(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.SyncUpsertTenantMemberParams) (*sqlcv1.TenantMember, error)
	SyncUpdateTenantMember(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.SyncUpdateTenantMemberParams) (*sqlcv1.TenantMember, error)
	SyncDeleteTenantMember(ctx context.Context, db sqlcv1.DBTX, id uuid.UUID) error

	SyncUpsertTenantAlertingSettings(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.SyncUpsertTenantAlertingSettingsParams) (*sqlcv1.TenantAlertingSettings, error)

	// SetShardStreamCredential stores the credential the API uses to dial the control plane.
	SetShardStreamCredential(ctx context.Context, db sqlcv1.DBTX, token, streamURL string) error
	// GetShardStreamCredential returns false when this shard has not stored a credential.
	GetShardStreamCredential(ctx context.Context, db sqlcv1.DBTX) (token, streamURL string, ok bool, err error)
	LockShardIdentity(ctx context.Context, db sqlcv1.DBTX) error
	UnlockShardIdentity(ctx context.Context, db sqlcv1.DBTX) error
	ShardIdentityWritesLocked(ctx context.Context, db sqlcv1.DBTX) (bool, error)
	ListShardIdentityUsers(ctx context.Context, db sqlcv1.DBTX) ([]*sqlcv1.ListShardIdentityUsersRow, error)
	ListShardIdentityTenants(ctx context.Context, db sqlcv1.DBTX) ([]*sqlcv1.ListShardIdentityTenantsRow, error)
	ListShardIdentityMembers(ctx context.Context, db sqlcv1.DBTX) ([]*sqlcv1.ListShardIdentityMembersRow, error)
	UpsertShardIdentityUser(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.UpsertShardIdentityUserParams) error
	UpsertShardIdentityTenant(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.UpsertShardIdentityTenantParams) error
	UpsertShardIdentityMember(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.UpsertShardIdentityMemberParams) error
}

type syncRepository struct {
	pool    *fairpool.Pool
	queries *sqlcv1.Queries
	l       *zerolog.Logger
}

func NewSyncRepository(pool *fairpool.Pool, l *zerolog.Logger) SyncRepository {
	return &syncRepository{
		pool:    pool,
		queries: sqlcv1.New(),
		l:       l,
	}
}

func (r *syncRepository) Pool() fairpool.Handle {
	return r.pool.ForShared()
}

func (r *syncRepository) SyncUpsertTenant(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.SyncUpsertTenantParams) (*sqlcv1.Tenant, error) {
	return r.queries.SyncUpsertTenant(ctx, db, arg)
}

func (r *syncRepository) SyncUpdateTenant(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.SyncUpdateTenantParams) (*sqlcv1.Tenant, error) {
	return r.queries.SyncUpdateTenant(ctx, db, arg)
}

func (r *syncRepository) SyncSoftDeleteTenant(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.SyncSoftDeleteTenantParams) error {
	return r.queries.SyncSoftDeleteTenant(ctx, db, arg)
}

func (r *syncRepository) SyncUpsertUser(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.SyncUpsertUserParams) (*sqlcv1.User, error) {
	return r.queries.SyncUpsertUser(ctx, db, arg)
}

func (r *syncRepository) SyncListUsers(ctx context.Context, db sqlcv1.DBTX) ([]*sqlcv1.SyncListUsersRow, error) {
	return r.queries.SyncListUsers(ctx, db)
}

func (r *syncRepository) SyncUpsertTenantInvite(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.SyncUpsertTenantInviteParams) (*sqlcv1.TenantInviteLink, error) {
	return r.queries.SyncUpsertTenantInvite(ctx, db, arg)
}

func (r *syncRepository) SyncUpdateTenantInvite(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.SyncUpdateTenantInviteParams) (*sqlcv1.TenantInviteLink, error) {
	return r.queries.SyncUpdateTenantInvite(ctx, db, arg)
}

func (r *syncRepository) SyncDeleteTenantInvite(ctx context.Context, db sqlcv1.DBTX, id uuid.UUID) error {
	return r.queries.DeleteTenantInvite(ctx, db, id)
}

func (r *syncRepository) SyncUpsertTenantMember(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.SyncUpsertTenantMemberParams) (*sqlcv1.TenantMember, error) {
	return r.queries.SyncUpsertTenantMember(ctx, db, arg)
}

func (r *syncRepository) SyncUpdateTenantMember(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.SyncUpdateTenantMemberParams) (*sqlcv1.TenantMember, error) {
	return r.queries.SyncUpdateTenantMember(ctx, db, arg)
}

func (r *syncRepository) SyncDeleteTenantMember(ctx context.Context, db sqlcv1.DBTX, id uuid.UUID) error {
	return r.queries.DeleteTenantMember(ctx, db, id)
}

func (r *syncRepository) SyncUpsertTenantAlertingSettings(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.SyncUpsertTenantAlertingSettingsParams) (*sqlcv1.TenantAlertingSettings, error) {
	return r.queries.SyncUpsertTenantAlertingSettings(ctx, db, arg)
}

func (r *syncRepository) SetShardStreamCredential(ctx context.Context, db sqlcv1.DBTX, token, streamURL string) error {
	return r.queries.SetShardStreamCredential(ctx, db, sqlcv1.SetShardStreamCredentialParams{
		Token:     token,
		Streamurl: streamURL,
	})
}

func (r *syncRepository) GetShardStreamCredential(ctx context.Context, db sqlcv1.DBTX) (string, string, bool, error) {
	row, err := r.queries.GetShardStreamCredential(ctx, db)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	if row == nil || row.Token == "" || row.StreamUrl == "" {
		return "", "", false, nil
	}
	return row.Token, row.StreamUrl, true, nil
}

func (r *syncRepository) LockShardIdentity(ctx context.Context, db sqlcv1.DBTX) error {
	return r.queries.LockShardIdentity(ctx, db)
}

func (r *syncRepository) UnlockShardIdentity(ctx context.Context, db sqlcv1.DBTX) error {
	return r.queries.UnlockShardIdentity(ctx, db)
}

func (r *syncRepository) ShardIdentityWritesLocked(ctx context.Context, db sqlcv1.DBTX) (bool, error) {
	locked, err := r.queries.ShardIdentityWritesLocked(ctx, db)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return locked, err
}

func (r *syncRepository) ListShardIdentityUsers(ctx context.Context, db sqlcv1.DBTX) ([]*sqlcv1.ListShardIdentityUsersRow, error) {
	return r.queries.ListShardIdentityUsers(ctx, db)
}

func (r *syncRepository) ListShardIdentityTenants(ctx context.Context, db sqlcv1.DBTX) ([]*sqlcv1.ListShardIdentityTenantsRow, error) {
	return r.queries.ListShardIdentityTenants(ctx, db)
}

func (r *syncRepository) ListShardIdentityMembers(ctx context.Context, db sqlcv1.DBTX) ([]*sqlcv1.ListShardIdentityMembersRow, error) {
	return r.queries.ListShardIdentityMembers(ctx, db)
}

func (r *syncRepository) UpsertShardIdentityUser(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.UpsertShardIdentityUserParams) error {
	return r.queries.UpsertShardIdentityUser(ctx, db, arg)
}

func (r *syncRepository) UpsertShardIdentityTenant(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.UpsertShardIdentityTenantParams) error {
	return r.queries.UpsertShardIdentityTenant(ctx, db, arg)
}

func (r *syncRepository) UpsertShardIdentityMember(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.UpsertShardIdentityMemberParams) error {
	return r.queries.UpsertShardIdentityMember(ctx, db, arg)
}
