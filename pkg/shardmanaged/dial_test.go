package shardmanaged

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/hatchet-dev/hatchet/cmd/hatchet-migrate/migrate"
	"github.com/hatchet-dev/hatchet/pkg/encryption"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/fairpool"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/shardstream"
)

func TestManagedStream(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	ctx := t.Context()
	db, err := postgres.Run(ctx, "postgres:17-alpine", postgres.BasicWaitStrategies())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Terminate(context.Background()) })
	url := db.MustConnectionString(ctx, "sslmode=disable")
	l := zerolog.Nop()
	require.NoError(t, migrate.RunMigrations(ctx, migrate.WithDatabaseURL(url), migrate.WithLogger(&l)))
	// A long-lived leader must leave a checkout for the credential and calls.
	config, err := pgxpool.ParseConfig(url)
	require.NoError(t, err)
	config.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, config)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	repo := repository.NewSyncRepository(fairpool.Ungated(pool), &l)
	master, _, _, _, err := encryption.GenerateLocalKeys()
	require.NoError(t, err)
	enc, err := encryption.NewLocalDataEncryption(master)
	require.NoError(t, err)
	repository.ConfigureSyncEncryption(repo, enc)

	accepted := make(chan *shardstream.Caller, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer hss_persisted" {
			t.Error("expected the encrypted database credential")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		caller, err := shardstream.Accept(w, r)
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		accepted <- caller
		<-caller.Done()
	}))
	t.Cleanup(server.Close)
	t.Setenv("CLOUD_SHARD_STREAM_TOKEN", "hss_fleet")
	t.Setenv("CLOUD_SHARD_STREAM_URL", server.URL+shardstream.Path)
	t.Setenv("HATCHET_CLOUD_ENROLLMENT_TOKEN", "hse_bootstrap")
	require.NoError(t, repo.SetShardStreamCredential(ctx, pool, "hss_persisted", server.URL+shardstream.Path))

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		Dial(ctx, repo, nil)
	}()
	var caller *shardstream.Caller
	select {
	case caller = <-accepted:
	case <-ctx.Done():
		t.Fatal("stream did not connect")
	}
	_, err = caller.Call(ctx, "get-shard-tenants-usage", nil)
	require.ErrorContains(t, err, "unknown function")

	now := time.Now().UTC().Truncate(time.Millisecond)
	u := user{ID: uuid.New(), Email: "user@example.com", CreatedAt: now, UpdatedAt: now}
	orgTenant := tenant{ID: uuid.New(), Name: "Test", Slug: uuid.NewString(), CreatedAt: now, UpdatedAt: now}
	m := member{
		ID: uuid.New(), UserID: u.ID, TenantID: orgTenant.ID, Role: enums.TenantMemberRoleMEMBER,
		CanViewPayloads: true, CreatedAt: now, UpdatedAt: now,
	}
	// Members arrive first, and replaying an acknowledged call is allowed.
	diff, err := json.Marshal(ApplyInput{Changes: []change{
		{Kind: "member", Member: &m}, {Kind: "tenant", Tenant: &orgTenant}, {Kind: "user", User: &u},
	}})
	require.NoError(t, err)
	for range 2 {
		_, err = caller.Call(ctx, "apply-shard-identity", diff)
		require.NoError(t, err)
	}
	checkSnapshot := func() *snapshot {
		t.Helper()
		data, err := Snapshot(ctx, repo)
		require.NoError(t, err)
		out, err := caller.Call(ctx, "read-shard-identity", nil)
		require.NoError(t, err)
		require.JSONEq(t, `{"snapshot":`+string(data)+`}`, string(out))
		var result snapshot
		require.NoError(t, json.Unmarshal(data, &result))
		return &result
	}
	data := checkSnapshot()
	require.Contains(t, data.Users, u)
	require.Contains(t, data.Tenants, orgTenant)
	require.Contains(t, data.Members, m)

	// A retarget conflict on the last write must also roll back the new user.
	other := user{ID: uuid.New(), Email: "other@example.com", CreatedAt: now, UpdatedAt: now}
	retarget := m
	retarget.UserID = other.ID
	bad, err := json.Marshal(ApplyInput{Changes: []change{{Kind: "user", User: &other}, {Kind: "member", Member: &retarget}}})
	require.NoError(t, err)
	_, err = caller.Call(ctx, "apply-shard-identity", bad)
	require.ErrorContains(t, err, repository.ErrShardIdentityMemberRetarget.Error())
	require.NotContains(t, checkSnapshot().Users, other)

	call := func(name string, input any) {
		t.Helper()
		payload, err := json.Marshal(input)
		require.NoError(t, err)
		_, err = caller.Call(ctx, name, payload)
		require.NoError(t, err)
	}
	call("sync-shard-membership", MembershipInput{TenantID: orgTenant.ID, ToRemove: []uuid.UUID{m.ID}})
	require.Empty(t, checkSnapshot().Members)

	ts := sqlchelpers.TimestampFromTime(now)
	call("accept-shard-tenant-invite", AcceptInviteInput{TenantMember: TenantMemberInput{
		User: sqlcv1.SyncUpsertUserParams{ID: u.ID, Email: u.Email, Createdat: ts, Updatedat: ts},
		TenantMember: sqlcv1.SyncUpsertTenantMemberParams{
			ID: m.ID, Tenantid: m.TenantID, Role: m.Role, CanViewPayloads: &m.CanViewPayloads,
			Createdat: ts, Updatedat: ts,
		},
	}})
	require.Contains(t, checkSnapshot().Members, m)
	m.Role, m.CanViewPayloads = enums.TenantMemberRoleVIEWER, false
	call("update-shard-tenant-member", UpdateMemberInput{MemberID: m.ID, Role: m.Role, UpdatedAt: ts})
	require.Contains(t, checkSnapshot().Members, m)
	call("delete-shard-tenant-member", DeleteMemberInput{MemberID: m.ID})
	require.Empty(t, checkSnapshot().Members)
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("dialer did not stop")
	}
}
