package shardenrollment

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/hatchet-dev/hatchet/cmd/hatchet-migrate/migrate"
	"github.com/hatchet-dev/hatchet/pkg/encryption"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/fairpool"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/shardmanaged"
	"github.com/hatchet-dev/hatchet/pkg/shardpair"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func reply(status int, body any) (*http.Response, error) {
	raw, err := json.Marshal(body)
	return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(raw)), Header: make(http.Header)}, err
}

func randomValue() string {
	var buf [32]byte
	rand.Read(buf[:])
	return base64.RawURLEncoding.EncodeToString(buf[:])
}

type insertTenantDuringSnapshot struct {
	repository.SyncRepository
	tenant uuid.UUID
}

func (r insertTenantDuringSnapshot) ListShardIdentityUsers(ctx context.Context, db sqlcv1.DBTX) ([]*sqlcv1.ListShardIdentityUsersRow, error) {
	users, err := r.SyncRepository.ListShardIdentityUsers(ctx, db)
	if err != nil {
		return nil, err
	}
	// Commit on a separate connection between the snapshot's user and tenant reads.
	_, err = r.Pool().Exec(ctx, `INSERT INTO "Tenant" (id, name, slug, "updatedAt") VALUES ($1, 'Example', 'example', now())`, r.tenant)
	return users, err
}

func TestBootstrapHandoff(t *testing.T) {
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
	repo := repository.NewSyncRepository(fairpool.Ungated(pool), &log)
	master, _, _, public, err := encryption.GenerateLocalKeys()
	require.NoError(t, err)
	enc, err := encryption.NewLocalDataEncryption(master)
	require.NoError(t, err)
	repository.ConfigureSyncEncryption(repo, enc)
	installed, err := Info(ctx, repo, enc)
	require.NoError(t, err)
	again, err := Info(ctx, repo, enc)
	require.NoError(t, err)
	require.Equal(t, installed, again)
	pub, err := base64.RawURLEncoding.DecodeString(installed.PublicKey)
	require.NoError(t, err)
	require.Len(t, installed.Fingerprint, 16)
	locked := func(want bool) {
		got, err := repo.ShardIdentityWritesLocked(ctx, pool)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	token := "hse_" + randomValue()
	check := func(token string, transport roundTrip, wantBound bool, wantErr error) {
		t.Helper()
		bound, err := bootstrap(ctx, repo, enc, token, transport)
		require.ErrorIs(t, err, wantErr)
		require.Equal(t, wantBound, bound)
	}
	noHTTP := func(*http.Request) (*http.Response, error) { t.Fatal("unexpected outbound request"); return nil, nil }
	check("", noHTTP, false, nil)
	check(token, func(req *http.Request) (*http.Response, error) {
		locked(false)
		return reply(http.StatusForbidden, nil)
	}, false, errRejected)
	locked(false)
	check(token, func(req *http.Request) (*http.Response, error) {
		require.Equal(t, cloudOrigin+"/api/v1/control-plane/shard-enrollment/challenge", req.URL.String())
		res, err := reply(http.StatusFound, nil)
		res.Header.Set("Location", "https://elsewhere.invalid/")
		return res, err
	}, false, errUncertain)
	locked(false)

	tenant, owner, member := uuid.New(), uuid.New(), uuid.New()
	empty, err := shardmanaged.Snapshot(ctx, insertTenantDuringSnapshot{repo, tenant})
	require.NoError(t, err)
	require.JSONEq(t, `{"users":[],"tenants":[],"members":[]}`, string(empty))
	now := time.Now().UTC()
	access := map[string]any{
		"users":   []any{map[string]any{"id": owner, "email": "owner@example.test", "created_at": now, "updated_at": now}},
		"members": []any{map[string]any{"id": member, "user_id": owner, "tenant_id": tenant, "role": "OWNER", "can_view_payloads": true, "created_at": now, "updated_at": now}},
	}
	c := challenge{OrganizationID: uuid.New(), ShardID: uuid.New(), StreamURL: streamURL,
		ExchangeConfig: ExchangeConfig{PublicKeyset: string(public), Issuer: cloudOrigin, FrontendURL: "https://dashboard.example"}}
	c.Audience = shardpair.Audience(cloudOrigin, c.ShardID)
	// A fresh oversized import must stop before submission and reopen local writes.
	_, err = pool.Exec(ctx, `INSERT INTO "Tenant" (id, name, slug, "updatedAt")
		SELECT gen_random_uuid(), 'extra', 'extra-' || i, now() FROM generate_series(1, 10000) i`)
	require.NoError(t, err)
	bound, err := bootstrap(ctx, repo, enc, token, roundTrip(func(req *http.Request) (*http.Response, error) {
		require.True(t, strings.HasSuffix(req.URL.Path, "/challenge"))
		c.Challenge = randomValue()
		return reply(http.StatusOK, c)
	}))
	require.False(t, bound)
	require.ErrorIs(t, err, shardmanaged.ErrSnapshotTooLarge)
	require.ErrorContains(t, err, "limit is 10000 per collection")
	require.ErrorContains(t, err, "10001 tenants")
	locked(false)

	// Simulate a restart after locking writes but before building the snapshot.
	fence, err := enc.EncryptString(token, pendingLabel)
	require.NoError(t, err)
	require.NoError(t, repo.LockShardIdentity(ctx, pool, fence))
	recoverOversized := func(state string) roundTrip {
		return func(req *http.Request) (*http.Response, error) {
			require.True(t, strings.HasSuffix(req.URL.Path, "/challenge"))
			c.Challenge = randomValue()
			res, err := reply(http.StatusOK, c)
			res.Header.Set("X-Hatchet-Enrollment", state)
			return res, err
		}
	}
	check("", recoverOversized(""), false, errUncertain)
	locked(true)
	check("", recoverOversized("unconsumed"), false, shardmanaged.ErrSnapshotTooLarge)
	locked(false)

	require.NoError(t, repo.LockShardIdentity(ctx, pool, fence))
	check("", func(*http.Request) (*http.Response, error) {
		res, err := reply(http.StatusUnauthorized, nil)
		res.Header.Set("X-Hatchet-Enrollment", "inactive")
		return res, err
	}, false, errInactive)
	locked(false)
	_, err = pool.Exec(ctx, `DELETE FROM "Tenant" WHERE slug LIKE 'extra-%'`)
	require.NoError(t, err)

	_, err = bootstrap(ctx, repo, enc, token, roundTrip(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/challenge") {
			return reply(http.StatusOK, c)
		}
		return reply(http.StatusRequestEntityTooLarge, nil)
	}))
	require.ErrorIs(t, err, errRejected)
	require.ErrorContains(t, err, "HTTP 413")
	require.NotContains(t, err.Error(), "reissue")
	locked(false)

	for _, bad := range []string{"", "http://dashboard.example", "https://user@dashboard.example", "https://*.example", "https://dashboard.example/path", "https://dashboard.example?next=other"} {
		invalid := c
		invalid.FrontendURL = bad
		invalid.Challenge = randomValue()
		check(token, func(*http.Request) (*http.Response, error) {
			return reply(http.StatusOK, invalid)
		}, false, errUncertain)
		locked(false)
	}
	// Only users with active, non-internal memberships belong in the signed
	// snapshot. The shared wire type also carries names in the other direction.
	_, err = pool.Exec(ctx, `
		INSERT INTO "Tenant" (id, name, slug, "deletedAt") VALUES
			(gen_random_uuid(), 'Internal', 'internal', NULL),
			(gen_random_uuid(), 'Deleted', 'deleted', now())
		ON CONFLICT DO NOTHING;
		INSERT INTO "User" (id, email, name, "deletedAt") VALUES
			(gen_random_uuid(), 'active@example.test', 'Private Name', NULL),
			(gen_random_uuid(), 'orphan@example.test', NULL, NULL),
			(gen_random_uuid(), 'internal@example.test', NULL, NULL),
			(gen_random_uuid(), 'deleted-tenant@example.test', NULL, NULL),
			(gen_random_uuid(), 'deleted-user@example.test', NULL, now());
		INSERT INTO "TenantMember" (id, "tenantId", "userId", role)
		SELECT gen_random_uuid(), t.id, u.id, 'MEMBER'
		FROM "User" u JOIN "Tenant" t ON
			(t.slug = 'example' AND u.email IN ('active@example.test', 'deleted-user@example.test'))
			OR (t.slug = 'internal' AND u.email IN ('active@example.test', 'internal@example.test'))
			OR (t.slug = 'deleted' AND u.email = 'deleted-tenant@example.test')`)
	require.NoError(t, err)

	var digest string
	var attemptID uuid.UUID
	imports := 0
	cloud := func(req *http.Request) (*http.Response, error) {
		require.Equal(t, "Bearer "+token, req.Header.Get("Authorization"))
		require.Equal(t, cloudOrigin, req.URL.Scheme+"://"+req.URL.Host)
		var request struct {
			AttemptID                                     uuid.UUID `json:"attemptId"`
			PublicKey, Challenge, Signature, StreamDigest string
			Snapshot                                      json.RawMessage
		}
		require.NoError(t, json.NewDecoder(req.Body).Decode(&request))
		if attemptID == uuid.Nil {
			attemptID = request.AttemptID
		}
		require.Equal(t, attemptID, request.AttemptID)
		if strings.HasSuffix(req.URL.Path, "/challenge") {
			require.Equal(t, installed.PublicKey, request.PublicKey)
			c.Challenge = randomValue()
			return reply(http.StatusOK, c)
		}
		locked(true)
		require.Equal(t, c.Challenge, request.Challenge)
		sig, err := base64.RawURLEncoding.DecodeString(request.Signature)
		require.NoError(t, err)
		require.True(t, ed25519.Verify(pub, shardpair.Message(c.OrganizationID, c.ShardID, attemptID, c.Challenge, request.StreamDigest, request.Snapshot), sig))
		var snapshot shardpair.Snapshot
		require.NoError(t, json.Unmarshal(request.Snapshot, &snapshot))
		require.Len(t, snapshot.Users, 1)
		require.Equal(t, "active@example.test", snapshot.Users[0].Email)
		require.Nil(t, snapshot.Users[0].Name)
		require.Len(t, snapshot.Members, 1)
		require.Equal(t, snapshot.Users[0].ID, snapshot.Members[0].UserID)
		require.Equal(t, tenant, snapshot.Members[0].TenantID)
		require.Len(t, snapshot.Tenants, 2, "preserve tenant tombstones")
		imports++
		switch imports {
		case 1:
			return reply(http.StatusOK, map[string]any{"shardId": c.ShardID, "status": "aborted"})
		case 2:
			// Another replica starts while this import is still in flight.
			check(token, noHTTP, false, errBusy)
			digest = request.StreamDigest
			return nil, io.ErrUnexpectedEOF
		default:
			require.Equal(t, digest, request.StreamDigest)
			return reply(http.StatusOK, map[string]any{"shardId": c.ShardID, "status": "already_imported", "ownerAccess": access})
		}
	}
	check(token, cloud, false, errConflict)
	// A rejected attempt must release leadership before bootstrap returns.
	// This probe releases its own lock at the end of the statement.
	var available bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(`+enrollmentLockKey+`)`).Scan(&available))
	require.True(t, available)
	locked(false)
	check(token, cloud, false, errUncertain)
	locked(true)
	check("", func(*http.Request) (*http.Response, error) {
		return reply(http.StatusUnauthorized, nil)
	}, false, errUncertain)
	locked(true)
	check("", func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/challenge") {
			return cloud(req)
		}
		return reply(http.StatusConflict, nil)
	}, false, errUncertain)
	locked(true)
	proof, err := repo.GetShardEnrollmentProof(ctx, pool)
	require.NoError(t, err)
	require.NotEmpty(t, proof)
	require.NotContains(t, proof, token)
	// A committed import without a complete owner handoff must stay pending.
	for _, incomplete := range []any{nil, map[string]any{"users": access["users"], "members": []any{}}} {
		check("", func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/challenge") {
				return cloud(req)
			}
			return reply(http.StatusOK, map[string]any{"shardId": c.ShardID, "status": "already_imported", "ownerAccess": incomplete})
		}, false, shardmanaged.ErrIncompleteOwnerAccess)
		locked(true)
		cfg, err := ManagedConfig(ctx, repo)
		require.NoError(t, err)
		require.Nil(t, cfg)
		var saved bool
		require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM shard_cloud_user WHERE cloud_id=$1) OR EXISTS(SELECT FROM shard_stream_credential)`, owner).Scan(&saved))
		require.False(t, saved)
	}
	// A local credential write failure must roll back the verifier and binding.
	_, err = pool.Exec(ctx, `ALTER TABLE shard_stream_credential ADD CONSTRAINT fail_write CHECK (false)`)
	require.NoError(t, err)
	_, err = bootstrap(ctx, repo, enc, "", roundTrip(cloud))
	require.Error(t, err)
	cfg, err := ManagedConfig(ctx, repo)
	require.NoError(t, err)
	require.Nil(t, cfg)
	var granted bool
	checkGrant := func(want bool) {
		t.Helper()
		require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM "TenantMember" m JOIN "User" u ON u.id=m."userId"
			JOIN shard_cloud_member cm ON cm.local_id=m.id
			JOIN shard_cloud_user cu ON cu.local_id=u.id
			WHERE cm.cloud_id=$1 AND m."tenantId"=$2 AND cu.cloud_id=$3 AND m.role='OWNER' AND NOT u."emailVerified"
		)`, member, tenant, owner).Scan(&granted))
		require.Equal(t, want, granted)
	}
	checkGrant(false)
	locked(true)
	_, err = pool.Exec(ctx, `ALTER TABLE shard_stream_credential DROP CONSTRAINT fail_write`)
	require.NoError(t, err)
	check("", cloud, true, nil)
	checkGrant(true)
	check(token, noHTTP, true, nil)
	check("", noHTTP, true, nil)
	cfg, err = ManagedConfig(ctx, repo)
	require.NoError(t, err)
	require.Equal(t, &c.ExchangeConfig, cfg)
	credential, url, ok, err := repo.GetShardStreamCredential(ctx, pool)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, streamURL, url)
	sum := sha256.Sum256([]byte(credential))
	require.Equal(t, digest, base64.RawURLEncoding.EncodeToString(sum[:]))
	require.Equal(t, 4, imports)
}
