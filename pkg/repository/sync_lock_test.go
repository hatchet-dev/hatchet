//go:build !e2e && !load && !rampup && !integration

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository/fairpool"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func TestShardIdentityLock(t *testing.T) {
	pool, cleanup := setupPostgresWithMigration(t)
	defer cleanup()

	ctx := context.Background()
	logger := zerolog.Nop()
	repo := NewSyncRepository(fairpool.Ungated(pool), &logger)
	queries := repo.(*syncRepository).queries

	t.Run("in-flight write holds the lock row", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		require.NoError(t, err)
		require.NoError(t, rejectShardIdentityWrite(ctx, queries, tx))

		lockCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		errCh := make(chan error, 1)
		go func() {
			errCh <- repo.LockShardIdentity(lockCtx, pool, "waiting")
		}()

		select {
		case err := <-errCh:
			require.Error(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("lock did not return while the write transaction was open")
		}

		locked, err := repo.ShardIdentityWritesLocked(ctx, pool)
		require.NoError(t, err)
		require.False(t, locked)
		require.NoError(t, tx.Rollback(ctx))

		require.NoError(t, repo.LockShardIdentity(ctx, pool, "waiting"))
		require.NoError(t, repo.UnlockShardIdentity(ctx, pool, "waiting"))
	})

	t.Run("proof and committed state", func(t *testing.T) {
		require.NoError(t, repo.LockShardIdentity(ctx, pool, "first"))
		proof, err := repo.GetShardEnrollmentProof(ctx, pool)
		require.NoError(t, err)
		require.Equal(t, "first", proof)

		require.ErrorIs(t, repo.UnlockShardIdentity(ctx, pool, "other"), ErrShardIdentityLockMismatch)
		proof, err = repo.GetShardEnrollmentProof(ctx, pool)
		require.NoError(t, err)
		require.Equal(t, "first", proof)

		require.ErrorIs(t, repo.LockShardIdentity(ctx, pool, "second"), ErrShardIdentityLockMismatch)
		require.NoError(t, repo.LockShardIdentity(ctx, pool, "first"))
		require.NoError(t, repo.UnlockShardIdentity(ctx, pool, "first"))
		require.NoError(t, repo.LockShardIdentity(ctx, pool, "second"))
		require.ErrorIs(t, repo.RetainShardIdentityLock(ctx, pool, "first"), ErrShardIdentityLockMismatch)
		require.NoError(t, repo.RetainShardIdentityLock(ctx, pool, "second"))
		require.NoError(t, repo.RetainShardIdentityLock(ctx, pool, "second"))

		locked, err := repo.ShardIdentityWritesLocked(ctx, pool)
		require.NoError(t, err)
		require.True(t, locked)
		proof, err = repo.GetShardEnrollmentProof(ctx, pool)
		require.NoError(t, err)
		require.Empty(t, proof)

		require.ErrorIs(t, repo.UnlockShardIdentity(ctx, pool, "second"), ErrShardIdentityLockMismatch)
		require.ErrorIs(t, repo.LockShardIdentity(ctx, pool, "third"), ErrShardIdentityImported)
		require.Error(t, repo.LockShardIdentity(ctx, pool, ""))
	})

	t.Run("email collision keeps the current address and verification follows the email", func(t *testing.T) {
		now := sqlchelpers.TimestampFromTime(time.Now().UTC())
		kept := uuid.New()
		holder := uuid.New()
		require.NoError(t, repo.UpsertShardIdentityUser(ctx, pool, userParams(kept, "kept@example.com", now)))
		require.NoError(t, repo.UpsertShardIdentityUser(ctx, pool, userParams(holder, "holder@example.com", now)))
		_, err := pool.Exec(ctx, `UPDATE "User" SET "emailVerified" = true WHERE id = $1`, kept)
		require.NoError(t, err)

		require.NoError(t, repo.UpsertShardIdentityUser(ctx, pool, userParams(kept, "kept@example.com", now)))
		require.True(t, emailVerified(t, ctx, pool, kept))

		require.NoError(t, repo.UpsertShardIdentityUser(ctx, pool, userParams(kept, "moved@example.com", now)))
		require.Equal(t, "moved@example.com", userEmail(t, ctx, pool, kept))
		require.False(t, emailVerified(t, ctx, pool, kept))

		_, err = pool.Exec(ctx, `UPDATE "User" SET "emailVerified" = true WHERE id = $1`, kept)
		require.NoError(t, err)
		require.NoError(t, repo.UpsertShardIdentityUser(ctx, pool, userParams(kept, "holder@example.com", now)))
		require.Equal(t, "moved@example.com", userEmail(t, ctx, pool, kept))
		require.True(t, emailVerified(t, ctx, pool, kept))

		require.ErrorIs(t, repo.UpsertShardIdentityUser(ctx, pool, userParams(uuid.New(), "holder@example.com", now)), ErrShardIdentityEmailTaken)
	})

	t.Run("member id cannot move to another tenant or user", func(t *testing.T) {
		now := sqlchelpers.TimestampFromTime(time.Now().UTC())
		userA := uuid.New()
		userB := uuid.New()
		tenantA := uuid.New()
		tenantB := uuid.New()
		member := uuid.New()
		require.NoError(t, repo.UpsertShardIdentityUser(ctx, pool, userParams(userA, userA.String()+"@example.com", now)))
		require.NoError(t, repo.UpsertShardIdentityUser(ctx, pool, userParams(userB, userB.String()+"@example.com", now)))
		require.NoError(t, repo.UpsertShardIdentityTenant(ctx, pool, tenantParams(tenantA, now)))
		require.NoError(t, repo.UpsertShardIdentityTenant(ctx, pool, tenantParams(tenantB, now)))
		require.NoError(t, repo.UpsertShardIdentityMember(ctx, pool, memberParams(member, tenantA, userA, now)))

		err := repo.UpsertShardIdentityMember(ctx, pool, memberParams(member, tenantB, userB, now))
		require.ErrorIs(t, err, ErrShardIdentityMemberRetarget)

		var gotTenant, gotUser uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `SELECT "tenantId", "userId" FROM "TenantMember" WHERE id = $1`, member).Scan(&gotTenant, &gotUser))
		require.Equal(t, tenantA, gotTenant)
		require.Equal(t, userA, gotUser)
	})

	t.Run("missing lock row is an error", func(t *testing.T) {
		_, err := pool.Exec(ctx, `DELETE FROM shard_identity_write_lock`)
		require.NoError(t, err)
		_, err = repo.ShardIdentityWritesLocked(ctx, pool)
		require.Error(t, err)
	})
}

func userParams(id uuid.UUID, email string, now pgtype.Timestamp) sqlcv1.UpsertShardIdentityUserParams {
	return sqlcv1.UpsertShardIdentityUserParams{
		ID:        id,
		Createdat: now,
		Updatedat: now,
		Email:     email,
	}
}

func tenantParams(id uuid.UUID, now pgtype.Timestamp) sqlcv1.UpsertShardIdentityTenantParams {
	return sqlcv1.UpsertShardIdentityTenantParams{
		ID:        id,
		Createdat: now,
		Updatedat: now,
		Name:      "tenant",
		Slug:      id.String(),
	}
}

func memberParams(id, tenantID, userID uuid.UUID, now pgtype.Timestamp) sqlcv1.UpsertShardIdentityMemberParams {
	return sqlcv1.UpsertShardIdentityMemberParams{
		ID:              id,
		Createdat:       now,
		Updatedat:       now,
		Tenantid:        tenantID,
		Userid:          userID,
		Role:            enums.TenantMemberRoleOWNER,
		Canviewpayloads: true,
	}
}

func emailVerified(t *testing.T, ctx context.Context, pool *pgxpool.Pool, id uuid.UUID) bool {
	t.Helper()
	var verified bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT "emailVerified" FROM "User" WHERE id = $1`, id).Scan(&verified))
	return verified
}

func userEmail(t *testing.T, ctx context.Context, pool *pgxpool.Pool, id uuid.UUID) string {
	t.Helper()
	var email string
	require.NoError(t, pool.QueryRow(ctx, `SELECT email FROM "User" WHERE id = $1`, id).Scan(&email))
	return email
}
