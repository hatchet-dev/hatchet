package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/pkg/encryption"
	"github.com/hatchet-dev/hatchet/pkg/repository/fairpool"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

// shardStreamCredentialDataID binds the ciphertext to this column. A value
// copied from another encrypted field does not decrypt as a stream credential.
const shardStreamCredentialDataID = "shard_stream_credential" //nolint:gosec // associated-data label for envelope encryption, not a credential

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
	// The plaintext is encrypted before it is written.
	SetShardStreamCredential(ctx context.Context, db sqlcv1.DBTX, token, streamURL string) error
	// GetShardStreamCredential returns false when this shard has not stored a credential.
	// The stored value is decrypted before it is returned.
	GetShardStreamCredential(ctx context.Context, db sqlcv1.DBTX) (token, streamURL string, ok bool, err error)
}

type syncRepository struct {
	pool    *fairpool.Pool
	queries *sqlcv1.Queries
	l       *zerolog.Logger
	enc     encryption.EncryptionService
}

// ConfigureSyncEncryption installs the service that encrypts the shard stream
// credential before it is written. Without it the credential methods fail closed
// instead of storing the bearer in plaintext.
func ConfigureSyncEncryption(repo SyncRepository, enc encryption.EncryptionService) {
	syncRepo, ok := repo.(*syncRepository)
	if !ok || enc == nil {
		return
	}
	syncRepo.enc = enc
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
	if r.enc == nil {
		return fmt.Errorf("shard stream credential encryption is not configured")
	}
	tokenEnc, err := r.enc.EncryptString(token, shardStreamCredentialDataID)
	if err != nil {
		return fmt.Errorf("encrypt shard stream credential: %w", err)
	}
	return r.queries.SetShardStreamCredential(ctx, db, sqlcv1.SetShardStreamCredentialParams{
		Tokenenc:  tokenEnc,
		Streamurl: streamURL,
	})
}

func (r *syncRepository) GetShardStreamCredential(ctx context.Context, db sqlcv1.DBTX) (string, string, bool, error) {
	if r.enc == nil {
		return "", "", false, fmt.Errorf("shard stream credential encryption is not configured")
	}
	row, err := r.queries.GetShardStreamCredential(ctx, db)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	if row == nil || row.TokenEnc == "" || row.StreamUrl == "" {
		return "", "", false, nil
	}
	token, err := r.enc.DecryptString(row.TokenEnc, shardStreamCredentialDataID)
	if err != nil {
		return "", "", false, fmt.Errorf("decrypt shard stream credential: %w", err)
	}
	if token == "" {
		return "", "", false, nil
	}
	return token, row.StreamUrl, true, nil
}
