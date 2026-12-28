package handlers

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/hatchet-dev/hatchet/cmd/hatchet-migrate/migrate"
	"github.com/hatchet-dev/hatchet/pkg/config/database"
	"github.com/hatchet-dev/hatchet/pkg/config/server"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/fairpool"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/shardmanaged"
	"github.com/hatchet-dev/hatchet/pkg/shardpair"
)

type enrolledRepository struct {
	repository.Repository
	sync repository.SyncRepository
}

func (r enrolledRepository) Sync() repository.SyncRepository { return r.sync }

func TestEnrolledMembership(t *testing.T) {
	ctx := t.Context()
	db, err := postgres.Run(ctx, "postgres:17",
		postgres.WithDatabase("enrollment"), postgres.WithUsername("test"), postgres.WithPassword("test"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").WithOccurrence(2)))
	require.NoError(t, err)
	testcontainers.CleanupContainer(t, db)
	dsn, err := db.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	require.NoError(t, migrate.RunMigrations(ctx, migrate.WithDatabaseURL(dsn)))
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	defer pool.Close()
	log := zerolog.Nop()
	repo := enrolledRepository{sync: repository.NewSyncRepository(fairpool.Ungated(pool), &log)}
	h := &shard{server: &server.ServerConfig{Layer: &database.Layer{V1: repo}, Logger: &log}, enrolled: true}
	q := sqlcv1.New()
	now := time.Now().UTC()
	a, b := uuid.New(), uuid.New()
	localOwner, cloudOwner, ownerMember := uuid.New(), uuid.New(), uuid.New()
	localUser, cloudUser, localMember := uuid.New(), uuid.New(), uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO "Tenant" (id, name, slug) VALUES ($1, 'a', 'a'), ($2, 'b', 'b')`, a, b)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO "User" (id, email, "emailVerified")
		VALUES ($1, 'Owner@example.test', false), ($2, 'Member@example.test', true)`, localOwner, localUser)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO "UserPassword" ("userId", hash) VALUES ($1, 'existing')`, localOwner)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO "TenantMember" (id, "tenantId", "userId", role) VALUES
		($1, $2, $3, 'VIEWER'), ($4, $2, $5, 'OWNER'), (gen_random_uuid(), $6, $5, 'OWNER')`,
		ownerMember, a, localOwner, localMember, localUser, b)
	require.NoError(t, err)
	members, err := q.ListTenantMembers(ctx, pool, a)
	require.NoError(t, err)
	require.Len(t, members, 2)

	access := shardmanaged.OwnerAccess{
		Users: []shardpair.User{{ID: cloudOwner, Email: " owner@example.test "}},
		Members: []shardpair.Member{
			{ID: uuid.New(), UserID: cloudOwner, TenantID: a, Role: "OWNER", CanViewPayloads: true, CreatedAt: now},
			{ID: uuid.New(), UserID: cloudOwner, TenantID: b, Role: "OWNER", CanViewPayloads: true, CreatedAt: now},
		},
	}
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE shard_identity_write_lock SET state='bound'`); err != nil {
			return err
		}
		return access.Apply(ctx, repo.sync, tx)
	}))
	assertGrant := func(tenant, subject, want uuid.UUID) {
		t.Helper()
		user, err := repo.sync.AuthenticateShardCloudUser(ctx, tenant, subject)
		if want == uuid.Nil {
			require.ErrorIs(t, err, pgx.ErrNoRows)
			return
		}
		require.NoError(t, err)
		require.Equal(t, want, user.ID)
	}
	assertGrant(a, cloudOwner, localOwner)
	assertGrant(b, cloudOwner, localOwner)
	assertGrant(a, localOwner, uuid.Nil)
	assertGrant(a, cloudUser, uuid.Nil)
	t.Run("create tenant with mapped owner", func(t *testing.T) {
		h.server.Runtime.Limits.DefaultTenantRetentionPeriod = "48h"
		h.server.DefaultTenantEntitlements.AuditLogs = true
		h.server.DefaultTenantEntitlements.PrometheusMetrics = true
		id := uuid.New()
		stamp := sqlchelpers.TimestampFromTime(now)
		input := createShardTenantInput{
			Tenant: sqlcv1.SyncCreateTenantParams{
				ID: id, Createdat: stamp, Updatedat: stamp, Name: "test", Slug: id.String(),
				Dataretentionperiod: "720h", Version: "V1", Uiversion: "V1",
			},
			TenantMembers: []tenantMemberInput{{
				User: sqlcv1.SyncUpsertUserParams{ID: cloudOwner, Email: "owner@example.test"},
				TenantMember: sqlcv1.SyncUpsertTenantMemberParams{
					ID: uuid.New(), Tenantid: a, Userid: cloudOwner, Role: "OWNER",
					CanViewPayloads: new(true), Createdat: stamp, Updatedat: stamp,
				},
			}},
		}
		_, err := h.createShardTenant(ctx, input)
		require.ErrorContains(t, err, "different tenant")
		_, err = q.GetTenantByID(ctx, pool, id)
		require.ErrorIs(t, err, pgx.ErrNoRows)
		input.TenantMembers[0].TenantMember.Tenantid = id
		_, err = h.createShardTenant(ctx, input)
		require.NoError(t, err)
		_, err = h.confirmCreateTenant(ctx, input)
		require.NoError(t, err)
		mapped, err := repo.sync.AuthenticateShardCloudUser(ctx, id, cloudOwner)
		require.NoError(t, err)
		require.Equal(t, localOwner, mapped.ID)
		assertInitialSettings := func() {
			t.Helper()
			tenant, err := q.GetTenantByID(ctx, pool, id)
			require.NoError(t, err)
			require.Equal(t, "48h", tenant.DataRetentionPeriod)
			entitlements, err := q.GetTenantEntitlement(ctx, pool, id)
			require.NoError(t, err)
			require.True(t, entitlements.AuditLogs)
			require.True(t, entitlements.PrometheusMetrics)
			require.False(t, entitlements.DurableStreams)
		}
		assertInitialSettings()

		h.server.Runtime.Limits.DefaultTenantRetentionPeriod = "24h"
		h.server.DefaultTenantEntitlements = repository.TenantEntitlements{DurableStreams: true}
		input.TenantMembers[0].TenantMember.ID = uuid.New()
		input.TenantMembers[0].TenantMember.Role = "VIEWER"
		_, err = h.createShardTenant(ctx, input)
		require.NoError(t, err)
		assertInitialSettings()
		rows, err := q.ListTenantMembers(ctx, pool, id)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.EqualValues(t, "OWNER", rows[0].Role)
	})
	owner, err := q.GetUserByID(ctx, pool, localOwner)
	require.NoError(t, err)
	require.False(t, owner.EmailVerified)
	require.Equal(t, "Owner@example.test", owner.Email)
	password, err := q.GetUserPassword(ctx, pool, localOwner)
	require.NoError(t, err)
	require.Equal(t, "existing", password.Hash)
	members, err = q.ListTenantMembers(ctx, pool, a)
	require.NoError(t, err)
	require.Len(t, members, 1)
	require.Equal(t, ownerMember, members[0].ID)
	require.EqualValues(t, "OWNER", members[0].Role)
	emails, err := q.GetMemberEmailGroup(ctx, pool, a)
	require.NoError(t, err)
	require.Empty(t, emails)

	claim := uuid.New()
	allow := true
	invite := acceptShardTenantInviteInput{TenantMember: tenantMemberInput{
		User: sqlcv1.SyncUpsertUserParams{ID: cloudUser, Email: "member@example.test", Emailverified: true},
		TenantMember: sqlcv1.SyncUpsertTenantMemberParams{
			ID: claim, Userid: cloudUser, Tenantid: a, Role: "ADMIN",
			CanViewPayloads: &allow, Createdat: sqlchelpers.TimestampFromTime(now),
		},
	}}
	accept := func(input acceptShardTenantInviteInput) error {
		_, err := h.acceptShardTenantInvite(ctx, input)
		return err
	}
	unverified := invite
	unverified.TenantMember.User.Emailverified = false
	require.Error(t, accept(unverified))
	require.NoError(t, accept(invite))
	require.NoError(t, accept(invite))
	_, err = h.confirmAcceptInvite(ctx, invite)
	require.NoError(t, err)
	// The shard may have committed while Cloud lost the acknowledgement.
	emails, err = q.GetMemberEmailGroup(ctx, pool, a)
	require.NoError(t, err)
	require.Empty(t, emails)
	assertGrant(b, cloudUser, uuid.Nil)
	assertGrant(a, cloudUser, localUser)
	assertGrant(a, localUser, uuid.Nil)
	visible, err := q.ListTenantMemberships(ctx, pool, localUser)
	require.NoError(t, err)
	require.Len(t, visible, 1)
	require.Equal(t, localMember, visible[0].ID)
	emails, err = q.GetMemberEmailGroup(ctx, pool, a)
	require.NoError(t, err)
	require.Equal(t, []string{"Member@example.test"}, emails)

	wrong := invite
	wrong.TenantMember.TenantMember.Tenantid = b
	require.ErrorIs(t, accept(wrong), repository.ErrShardIdentityMemberRetarget)
	wrong = invite
	wrong.TenantMember.TenantMember.Userid = cloudOwner
	wrong.TenantMember.User = sqlcv1.SyncUpsertUserParams{ID: cloudOwner, Email: "owner@example.test", Emailverified: true}
	require.ErrorIs(t, accept(wrong), repository.ErrShardIdentityMemberRetarget)
	_, err = h.confirmAcceptInvite(ctx, wrong)
	require.Error(t, err)
	_, err = h.syncShardMembership(ctx, syncShardMembershipInput{TenantID: b, ToRemove: []uuid.UUID{claim}})
	require.ErrorIs(t, err, repository.ErrShardIdentityMemberRetarget)
	_, err = h.updateShardTenantMember(ctx, updateShardTenantMemberInput{
		MemberID: claim, Role: "VIEWER", UpdatedAt: sqlchelpers.TimestampFromTime(now),
	})
	require.NoError(t, err)
	require.NoError(t, accept(invite))
	_, err = h.confirmAcceptInvite(ctx, invite)
	require.Error(t, err)
	member, err := q.GetTenantMemberByID(ctx, pool, localMember)
	require.NoError(t, err)
	require.EqualValues(t, "VIEWER", member.Role)
	require.False(t, member.CanViewPayloads)

	// A lost acknowledgement can leave an older grant on the shard.
	replacement := invite
	replacement.TenantMember.TenantMember.ID = uuid.New()
	replacement.TenantMember.TenantMember.Createdat = sqlchelpers.TimestampFromTime(now.Add(time.Second))
	require.NoError(t, accept(replacement))
	require.Error(t, accept(invite))
	stale := invite
	stale.TenantMember.TenantMember.ID = uuid.New()
	require.Error(t, accept(stale))
	_, err = h.deleteShardTenantMember(ctx, deleteShardTenantMemberInput{MemberID: claim})
	require.NoError(t, err)
	_, err = h.deleteShardTenantMember(ctx, deleteShardTenantMemberInput{MemberID: localMember})
	require.NoError(t, err)
	_, err = h.confirmAcceptInvite(ctx, replacement)
	require.NoError(t, err)

	id := replacement.TenantMember.TenantMember.ID
	_, err = h.deleteShardTenantMember(ctx, deleteShardTenantMemberInput{MemberID: id})
	require.NoError(t, err)
	assertGrant(a, cloudUser, uuid.Nil)
	require.Error(t, accept(replacement))
	_, err = h.syncShardMembership(ctx, syncShardMembershipInput{TenantID: a, TenantMembers: []tenantMemberInput{replacement.TenantMember}})
	require.NoError(t, err)
	assertGrant(a, cloudUser, localUser)
	_, err = h.syncShardMembership(ctx, syncShardMembershipInput{TenantID: a, ToUpdate: []tenantMemberRoleUpdate{{ID: id, Role: "MEMBER"}}})
	require.NoError(t, err)
	_, err = h.syncShardMembership(ctx, syncShardMembershipInput{TenantID: a, ToRemove: []uuid.UUID{id}})
	require.NoError(t, err)
	assertGrant(a, cloudUser, uuid.Nil)
	assertGrant(b, cloudUser, uuid.Nil)
}
