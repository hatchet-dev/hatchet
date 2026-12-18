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

	// LockShardIdentity moves the lock to importing and stores this proof.
	// Another attempt cannot replace the lock, even on restart.
	LockShardIdentity(ctx context.Context, db sqlcv1.DBTX, enrollmentProof string) error
	// UnlockShardIdentity clears the lock when enrollmentProof is the one importing.
	UnlockShardIdentity(ctx context.Context, db sqlcv1.DBTX, enrollmentProof string) error
	// RetainShardIdentityLock commits the import that holds enrollmentProof.
	// It also succeeds when that import is already bound.
	RetainShardIdentityLock(ctx context.Context, db sqlcv1.DBTX, enrollmentProof string) error
	// GetShardEnrollmentProof returns "" unless an import is in progress.
	GetShardEnrollmentProof(ctx context.Context, db sqlcv1.DBTX) (string, error)
	// ShardIdentityWritesLocked reports whether identity writes must be rejected.
	// A missing lock row is an error.
	ShardIdentityWritesLocked(ctx context.Context, db sqlcv1.DBTX) (bool, error)
	ListShardIdentityUsers(ctx context.Context, db sqlcv1.DBTX) ([]*sqlcv1.ListShardIdentityUsersRow, error)
	ListShardIdentityTenants(ctx context.Context, db sqlcv1.DBTX) ([]*sqlcv1.ListShardIdentityTenantsRow, error)
	ListShardIdentityMembers(ctx context.Context, db sqlcv1.DBTX) ([]*sqlcv1.ListShardIdentityMembersRow, error)
	UpsertShardIdentityUser(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.UpsertShardIdentityUserParams) error
	UpsertShardIdentityTenant(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.UpsertShardIdentityTenantParams) error
	UpsertShardIdentityMember(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.UpsertShardIdentityMemberParams) error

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

// ErrShardIdentityImported is returned when this shard's identity import has already committed.
var ErrShardIdentityImported = errors.New("shard identity has already been imported")

// ErrShardIdentityLockMismatch is returned when unlock or retain does not hold the importing proof.
var ErrShardIdentityLockMismatch = errors.New("shard identity lock is held by a different import")

// ErrShardIdentityWritesLocked is returned when an identity write runs while the lock is closed.
var ErrShardIdentityWritesLocked = errors.New("shard identity writes are locked")

// ErrShardIdentityEmailTaken is returned when a new user adopts an email another user holds.
var ErrShardIdentityEmailTaken = errors.New("shard identity email belongs to a different user")

// ErrShardIdentityMemberRetarget is returned when a member id moves to another tenant or user.
var ErrShardIdentityMemberRetarget = errors.New("shard identity member id belongs to a different tenant or user")

func (r *syncRepository) LockShardIdentity(ctx context.Context, db sqlcv1.DBTX, enrollmentProof string) error {
	if enrollmentProof == "" {
		return errors.New("enrollment proof is required")
	}
	n, err := r.queries.LockShardIdentity(ctx, db, enrollmentProof)
	if err != nil {
		return err
	}
	if n != 1 {
		proof, err := r.GetShardEnrollmentProof(ctx, db)
		if err != nil {
			return err
		}
		if proof != "" {
			return ErrShardIdentityLockMismatch
		}
		return ErrShardIdentityImported
	}
	return nil
}

func (r *syncRepository) UnlockShardIdentity(ctx context.Context, db sqlcv1.DBTX, enrollmentProof string) error {
	if enrollmentProof == "" {
		return errors.New("enrollment proof is required")
	}
	n, err := r.queries.UnlockShardIdentity(ctx, db, enrollmentProof)
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrShardIdentityLockMismatch
	}
	return nil
}

func (r *syncRepository) RetainShardIdentityLock(ctx context.Context, db sqlcv1.DBTX, enrollmentProof string) error {
	if enrollmentProof == "" {
		return errors.New("enrollment proof is required")
	}
	n, err := r.queries.RetainShardIdentityLock(ctx, db, enrollmentProof)
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrShardIdentityLockMismatch
	}
	return nil
}

func (r *syncRepository) GetShardEnrollmentProof(ctx context.Context, db sqlcv1.DBTX) (string, error) {
	proof, err := r.queries.GetShardEnrollmentProof(ctx, db)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !proof.Valid {
		return "", nil
	}
	return proof.String, nil
}

func (r *syncRepository) ShardIdentityWritesLocked(ctx context.Context, db sqlcv1.DBTX) (bool, error) {
	return r.queries.ShardIdentityWritesLocked(ctx, db)
}

// rejectShardIdentityWrite takes a share lock on the identity row for the rest of db's
// transaction and rejects the write when the row is importing or bound.
func rejectShardIdentityWrite(ctx context.Context, queries *sqlcv1.Queries, db sqlcv1.DBTX) error {
	locked, err := queries.ShardIdentityWriteLockForShare(ctx, db)
	if err != nil {
		return err
	}
	if locked {
		return ErrShardIdentityWritesLocked
	}
	return nil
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
	holder, err := r.queries.GetShardIdentityUserIDByEmail(ctx, db, arg.Email)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if err == nil && holder != arg.ID {
		current, err := r.queries.GetShardIdentityUserEmail(ctx, db, arg.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrShardIdentityEmailTaken
		}
		if err != nil {
			return err
		}
		// Another shard user already holds this email. Keep the current address so
		// the unique index does not abort the rest of the apply.
		arg.Email = current
	}
	return r.queries.UpsertShardIdentityUser(ctx, db, arg)
}

func (r *syncRepository) UpsertShardIdentityTenant(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.UpsertShardIdentityTenantParams) error {
	return r.queries.UpsertShardIdentityTenant(ctx, db, arg)
}

func (r *syncRepository) UpsertShardIdentityMember(ctx context.Context, db sqlcv1.DBTX, arg sqlcv1.UpsertShardIdentityMemberParams) error {
	n, err := r.queries.UpsertShardIdentityMember(ctx, db, arg)
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrShardIdentityMemberRetarget
	}
	return nil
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
