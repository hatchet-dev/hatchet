//go:build !e2e && !load && !rampup && !integration

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/fairpool"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/validator"
)

func TestShardIdentityLock(t *testing.T) {
	pool, cleanup := setupPostgresWithMigration(t)
	defer cleanup()

	ctx := context.Background()
	l := zerolog.Nop()
	db := fairpool.Ungated(pool)
	repo := NewSyncRepository(db, &l)
	queries := sqlcv1.New()

	t.Run("in-flight write holds the lock row", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		require.NoError(t, err)
		defer sqlchelpers.DeferRollback(ctx, &l, tx.Rollback)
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

	t.Run("only the importing attempt can bind the installation", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		require.NoError(t, err)
		defer sqlchelpers.DeferRollback(ctx, &l, tx.Rollback)

		require.NoError(t, queries.InitializeCloudInstallation(ctx, tx, "encrypted-seed"))
		require.NoError(t, queries.InitializeCloudInstallation(ctx, tx, "replacement"))
		require.NoError(t, repo.LockShardIdentity(ctx, tx, "first"))
		binding := sqlcv1.BindCloudInstallationParams{
			ShardID: uuid.New(), PublicKeyset: "keyset", Issuer: "issuer", Audience: "audience", Attempt: "other",
		}
		n, err := queries.BindCloudInstallation(ctx, tx, binding)
		require.NoError(t, err)
		require.Zero(t, n)

		binding.Attempt = "first"
		n, err = queries.BindCloudInstallation(ctx, tx, binding)
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
		installation, err := queries.GetCloudInstallation(ctx, tx)
		require.NoError(t, err)
		require.Equal(t, "bound", installation.State)
		require.False(t, installation.EnrollmentProof.Valid)
		require.Equal(t, "encrypted-seed", installation.InstallationSeedEnc.String)
		require.Equal(t, binding.PublicKeyset, installation.ExchangePublicKeyset.String)
		require.Equal(t, binding.Issuer, installation.ExchangeIssuer.String)
		require.Equal(t, binding.Audience, installation.ExchangeAudience.String)
		var shardID uuid.UUID
		require.NoError(t, tx.QueryRow(ctx, `SELECT cloud_shard_id FROM shard_identity_write_lock`).Scan(&shardID))
		require.Equal(t, binding.ShardID, shardID)
	})

	t.Run("proof and committed state", func(t *testing.T) {
		users := newUserRepository(&sharedRepository{pool: db, queries: queries, l: &l, v: validator.NewDefaultValidator()})
		user := &CreateUserOpts{Email: "locked@example.com"}
		require.NoError(t, repo.LockShardIdentity(ctx, pool, "first"))
		_, err := users.CreateUser(ctx, user)
		require.ErrorIs(t, err, ErrShardIdentityWritesLocked)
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
		n, err := queries.BindCloudInstallation(ctx, pool, sqlcv1.BindCloudInstallationParams{
			ShardID: uuid.New(), PublicKeyset: "keyset", Issuer: "issuer", Audience: "audience", Attempt: "second",
		})
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
		_, err = users.CreateUser(ctx, user)
		require.ErrorIs(t, err, ErrShardIdentityWritesLocked)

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

	t.Run("links never change a local user or follow another email", func(t *testing.T) {
		local, cloud := uuid.New(), uuid.New()
		_, err := pool.Exec(ctx, `INSERT INTO "User" (id, email, "emailVerified", name)
			VALUES ($1, ' Local@example.test ', true, 'Local'), ($2, 'other@example.test', true, 'Other')`, local, cloud)
		require.NoError(t, err)
		link := func(id uuid.UUID, email string) error {
			return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				return repo.LinkShardCloudUser(ctx, tx, sqlcv1.SyncUpsertUserParams{
					ID: id, Email: email, Name: sqlchelpers.TextFromStr("Cloud"), Emailverified: true,
				})
			})
		}
		require.NoError(t, link(cloud, "local@example.test"))
		require.NoError(t, link(cloud, "other@example.test"))
		user, err := queries.GetShardCloudUser(ctx, pool, cloud)
		require.NoError(t, err)
		require.Equal(t, local, user.ID)
		require.Equal(t, " Local@example.test ", user.Email)
		require.True(t, user.EmailVerified)
		require.Equal(t, "Local", user.Name.String)
		require.Error(t, link(uuid.New(), "local@example.test"))
		other, err := queries.GetUserByID(ctx, pool, cloud)
		require.NoError(t, err)
		require.Equal(t, "other@example.test", other.Email)

		fresh := uuid.New()
		require.NoError(t, link(fresh, "fresh@example.test"))
		user, err = queries.GetShardCloudUser(ctx, pool, fresh)
		require.NoError(t, err)
		require.NotEqual(t, fresh, user.ID)
		require.False(t, user.EmailVerified)
		_, err = pool.Exec(ctx, `UPDATE "User" SET "deletedAt" = now() WHERE id = $1`, user.ID)
		require.NoError(t, err)
		require.Error(t, link(fresh, "fresh@example.test"))
		require.Error(t, link(uuid.New(), "fresh@example.test"))

		_, err = pool.Exec(ctx, `INSERT INTO "User" (id, email) VALUES
			(gen_random_uuid(), 'ambiguous@example.test'), (gen_random_uuid(), 'Ambiguous@example.test')`)
		require.NoError(t, err)
		require.ErrorIs(t, link(uuid.New(), "ambiguous@example.test"), ErrShardIdentityEmailTaken)
	})

	t.Run("missing lock row is an error", func(t *testing.T) {
		_, err := pool.Exec(ctx, `DELETE FROM shard_identity_write_lock`)
		require.NoError(t, err)
		_, err = repo.ShardIdentityWritesLocked(ctx, pool)
		require.Error(t, err)
	})
}
