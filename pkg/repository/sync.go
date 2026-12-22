package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"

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
// Fleet sync preserves external IDs. Enrolled installations keep their own
// local IDs and resolve Cloud identities through explicit grants.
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
	// GetShardEnrollmentProof returns "" unless an import is in progress.
	GetShardEnrollmentProof(ctx context.Context, db sqlcv1.DBTX) (string, error)
	// ShardIdentityWritesLocked reports whether identity writes must be rejected.
	// A missing lock row is an error.
	ShardIdentityWritesLocked(ctx context.Context, db sqlcv1.DBTX) (bool, error)
	ListShardIdentityUsers(ctx context.Context, db sqlcv1.DBTX) ([]*sqlcv1.ListShardIdentityUsersRow, error)
	ListShardIdentityTenants(ctx context.Context, db sqlcv1.DBTX) ([]*sqlcv1.ListShardIdentityTenantsRow, error)
	ListShardIdentityMembers(ctx context.Context, db sqlcv1.DBTX) ([]*sqlcv1.ListShardIdentityMembersRow, error)
	AuthenticateShardCloudUser(ctx context.Context, tenantID, cloudID uuid.UUID) (*sqlcv1.User, error)
	LinkShardCloudUser(ctx context.Context, tx pgx.Tx, user sqlcv1.SyncUpsertUserParams) error
	GrantShardCloudMember(ctx context.Context, tx pgx.Tx, grant sqlcv1.GrantShardCloudMemberParams) error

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

// ErrShardIdentityEmailTaken means an address has no unique active local match.
var ErrShardIdentityEmailTaken = errors.New("cannot link Cloud identity to a unique active local user")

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

// AuthenticateShardCloudUser resolves the subject of a verified tenant token.
// Until the first token proves Cloud committed an accepted invite, the user
// must not receive automatic member alerts or appear on local member lists.
func (r *syncRepository) AuthenticateShardCloudUser(ctx context.Context, tenantID, cloudID uuid.UUID) (*sqlcv1.User, error) {
	db := r.Pool()
	link, err := r.queries.GetCloudUserForTenant(ctx, db, sqlcv1.GetCloudUserForTenantParams{
		CloudID: cloudID, TenantID: tenantID,
	})
	if err != nil {
		return nil, err
	}
	if !link.Active {
		if err := r.queries.ActivateShardCloudMember(ctx, db, link.GrantID); err != nil {
			return nil, err
		}
	}
	return &link.User, nil
}

// LinkShardCloudUser matches an approved Cloud identity by email once. A
// matching UUID alone says nothing about the identity in a different database.
func (r *syncRepository) LinkShardCloudUser(ctx context.Context, tx pgx.Tx, user sqlcv1.SyncUpsertUserParams) error {
	email := strings.ToLower(strings.TrimSpace(user.Email))
	if user.ID == uuid.Nil || email == "" {
		return errors.New("missing Cloud identity")
	}
	linked, err := r.queries.GetShardCloudUser(ctx, tx, user.ID)
	if err == nil {
		if linked.DeletedAt.Valid {
			return errors.New("linked user is deleted")
		}
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}

	matches, err := r.queries.FindShardUsersByEmail(ctx, tx, email)
	if err != nil {
		return err
	}
	var localID uuid.UUID
	switch len(matches) {
	case 0:
		localID = uuid.New()
		if _, err := r.queries.CreateUser(ctx, tx, sqlcv1.CreateUserParams{
			ID: localID, Email: email, Name: user.Name,
		}); err != nil {
			return err
		}
	case 1:
		if matches[0].DeletedAt.Valid {
			return ErrShardIdentityEmailTaken
		}
		localID = matches[0].ID
	default:
		return ErrShardIdentityEmailTaken
	}
	return r.queries.LinkShardCloudUser(ctx, tx, sqlcv1.LinkShardCloudUserParams{CloudID: user.ID, LocalID: localID})
}

// GrantShardCloudMember runs in the transaction that linked its user. A retry
// must not overwrite any later role change. Only membership sync can compensate
// a removal, and only for the original user and tenant.
func (r *syncRepository) GrantShardCloudMember(ctx context.Context, tx pgx.Tx, grant sqlcv1.GrantShardCloudMemberParams) error {
	if grant.CloudID == uuid.Nil || grant.TenantID == uuid.Nil || grant.CloudUserID == uuid.Nil || !grant.GrantedAt.Valid {
		return errors.New("missing Cloud membership identity")
	}
	existing, err := r.queries.GetShardCloudMember(ctx, tx, grant.CloudID)
	if err == nil {
		if existing.CloudUserID != grant.CloudUserID || existing.TenantID != grant.TenantID {
			return ErrShardIdentityMemberRetarget
		}
		if existing.LocalID != nil {
			return nil
		}
		if !grant.Restore {
			return errors.New("Cloud membership was removed")
		}
		grant.GrantedAt = existing.GrantedAt
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	// A lost acknowledgement can leave an orphaned grant. A newer grant
	// for this user and tenant supersedes it without reusing its Cloud ID.
	if err := r.queries.RetireOlderShardCloudMember(ctx, tx, sqlcv1.RetireOlderShardCloudMemberParams{
		CloudUserID: grant.CloudUserID, TenantID: grant.TenantID, GrantedAt: grant.GrantedAt,
	}); err != nil {
		return err
	}
	n, err := r.queries.GrantShardCloudMember(ctx, tx, grant)
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("could not grant Cloud membership")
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
