//go:build !e2e && !load && !rampup && !integration

package repository

import (
	"context"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/fairpool"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/validator"
)

const runTokenTestContext = `{"run_id":"6a0a6e1e-9a4c-4f4f-9d2c-6b1b5e9f1a11","sandbox_id":"sb","session_id":"s","workflows":["tool-*"],"max_runs":2}`

func newRunTokenTestTenant(t *testing.T, pool *pgxpool.Pool) uuid.UUID {
	tenantId := uuid.New()
	_, err := pool.Exec(context.Background(), `INSERT INTO "Tenant" (id, name, slug) VALUES ($1, $2, $2)`, tenantId, tenantId.String())
	require.NoError(t, err)
	return tenantId
}

func createRunTokenRow(t *testing.T, repo APITokenRepository, tenantId uuid.UUID, runContext bool) *sqlcv1.APIToken {
	opts := &CreateAPITokenOpts{ID: uuid.New(), ExpiresAt: time.Now().Add(time.Hour), TenantId: &tenantId}
	if runContext {
		opts.Internal = true
		opts.RunContext = []byte(runTokenTestContext)
	}
	row, err := repo.CreateAPIToken(context.Background(), opts)
	require.NoError(t, err)
	return row
}

func ageTokenRow(t *testing.T, pool *pgxpool.Pool, id uuid.UUID, createdAgo time.Duration, revokedAgo *time.Duration) {
	ctx := context.Background()
	_, err := pool.Exec(ctx, `UPDATE "APIToken" SET "createdAt" = now() - $2::interval WHERE id = $1`, id, createdAgo)
	require.NoError(t, err)
	if revokedAgo != nil {
		_, err = pool.Exec(ctx, `UPDATE "APIToken" SET revoked = true, "revokedAt" = now() - $2::interval WHERE id = $1`, id, *revokedAgo)
		require.NoError(t, err)
	}
}

func insertSandboxRow(t *testing.T, pool *pgxpool.Pool, tenantId uuid.UUID, tokenId uuid.UUID, deleted bool) {
	_, err := pool.Exec(context.Background(), `INSERT INTO v1_sandbox (id, tenant_id, provider_id, run_token_id, deleted_at) VALUES ($1, $2, $3, $4, CASE WHEN $5::boolean THEN now() END)`, uuid.NewString(), tenantId, uuid.New(), tokenId, deleted)
	require.NoError(t, err)
}

func TestRunTokenRepository(t *testing.T) {
	pool, cleanup := setupPostgresWithMigration(t)
	defer cleanup()
	ctx := context.Background()
	shared := &sharedRepository{pool: fairpool.Ungated(pool), queries: sqlcv1.New(), v: validator.NewDefaultValidator()}
	tokens := newAPITokenRepository(shared, time.Minute)
	tenantId := newRunTokenTestTenant(t, pool)

	t.Run("spawn count never loses a concurrent increment", func(t *testing.T) {
		row := createRunTokenRow(t, tokens, tenantId, true)
		const callers = 50
		var mu sync.Mutex
		var wg sync.WaitGroup
		seen := make([]int, 0, callers)
		var errs []error
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				count, err := tokens.IncrementSpawnCount(ctx, tenantId, row.ID)
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					errs = append(errs, err)
					return
				}
				seen = append(seen, int(count))
			}()
		}
		wg.Wait()
		require.Empty(t, errs)
		require.Len(t, seen, callers)
		sort.Ints(seen)
		for i, count := range seen {
			require.Equal(t, i+1, count, "every caller must see a distinct, gapless count")
		}
	})

	t.Run("alive verdict is cached, ended verdict is not", func(t *testing.T) {
		short := newAPITokenRepository(shared, 50*time.Millisecond)
		id := uuid.New()
		calls := 0
		alive := true
		check := func() (bool, error) {
			calls++
			return alive, nil
		}
		for i := 0; i < 5; i++ {
			got, err := short.CacheRunAlive(id, check)
			require.NoError(t, err)
			require.True(t, got)
		}
		require.Equal(t, 1, calls, "a live run is checked once per cache period")

		time.Sleep(80 * time.Millisecond)
		alive = false
		for i := 0; i < 3; i++ {
			got, err := short.CacheRunAlive(id, check)
			require.NoError(t, err)
			require.False(t, got)
		}
		require.Equal(t, 4, calls, "an ended run is re-checked on every call so revocation is not delayed")

		other := uuid.New()
		got, err := short.CacheRunAlive(other, func() (bool, error) { return true, nil })
		require.NoError(t, err)
		require.True(t, got)
		got, err = short.CacheRunAlive(id, check)
		require.NoError(t, err)
		require.False(t, got, "one token's verdict never leaks to another")
	})

	t.Run("prune keeps what is recent, referenced or not a run token", func(t *testing.T) {
		old := 48 * time.Hour
		recent := time.Hour
		oldRevoked := 30 * time.Hour

		oldUnrevoked := createRunTokenRow(t, tokens, tenantId, true)
		ageTokenRow(t, pool, oldUnrevoked.ID, old, nil)

		oldRevokedRecently := createRunTokenRow(t, tokens, tenantId, true)
		ageTokenRow(t, pool, oldRevokedRecently.ID, old, &recent)

		oldRevokedLongAgo := createRunTokenRow(t, tokens, tenantId, true)
		ageTokenRow(t, pool, oldRevokedLongAgo.ID, old, &oldRevoked)

		recentUnrevoked := createRunTokenRow(t, tokens, tenantId, true)

		oldLiveSandbox := createRunTokenRow(t, tokens, tenantId, true)
		ageTokenRow(t, pool, oldLiveSandbox.ID, old, &oldRevoked)
		insertSandboxRow(t, pool, tenantId, oldLiveSandbox.ID, false)

		oldDeletedSandbox := createRunTokenRow(t, tokens, tenantId, true)
		ageTokenRow(t, pool, oldDeletedSandbox.ID, old, &oldRevoked)
		insertSandboxRow(t, pool, tenantId, oldDeletedSandbox.ID, true)

		oldNormal := createRunTokenRow(t, tokens, tenantId, false)
		ageTokenRow(t, pool, oldNormal.ID, old, &oldRevoked)

		deleted, err := tokens.PruneRunTokens(ctx, time.Now().Add(-24*time.Hour))
		require.NoError(t, err)
		require.Equal(t, int64(3), deleted)

		exists := func(id uuid.UUID) bool {
			var n int
			require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM "APIToken" WHERE id = $1`, id).Scan(&n))
			return n == 1
		}
		require.False(t, exists(oldUnrevoked.ID), "an old token whose run never revoked it goes")
		require.False(t, exists(oldRevokedLongAgo.ID))
		require.False(t, exists(oldDeletedSandbox.ID), "a deleted sandbox no longer protects its token")
		require.True(t, exists(oldRevokedRecently.ID), "revoked inside the retention window stays")
		require.True(t, exists(recentUnrevoked.ID))
		require.True(t, exists(oldLiveSandbox.ID), "a live sandbox keeps its token")
		require.True(t, exists(oldNormal.ID), "prune never touches ordinary tokens")
	})

	t.Run("partial indexes match the queries that need them", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = tx.Exec(ctx, `SET LOCAL enable_seqscan = off`)
		require.NoError(t, err)

		plan := func(sql string, args ...any) string {
			rows, err := tx.Query(ctx, "EXPLAIN "+sql, args...)
			require.NoError(t, err)
			defer rows.Close()
			var lines []string
			for rows.Next() {
				var line string
				require.NoError(t, rows.Scan(&line))
				lines = append(lines, line)
			}
			return strings.Join(lines, "\n")
		}

		listPlan := plan(`SELECT * FROM "APIToken" WHERE "tenantId" = $1::uuid AND "revoked" = FALSE AND "internal" = FALSE`, tenantId)
		require.Contains(t, listPlan, "APIToken_tenantId_user_idx", listPlan)

		prunePlan := plan(`DELETE FROM "APIToken" t WHERE t."runContext" IS NOT NULL AND t."createdAt" < $1::timestamp AND (t."revokedAt" IS NULL OR t."revokedAt" < $1::timestamp) AND NOT EXISTS (SELECT 1 FROM v1_sandbox s WHERE s.run_token_id = t."id" AND s.deleted_at IS NULL)`, time.Now())
		require.Contains(t, prunePlan, "APIToken_runToken_createdAt_idx", prunePlan)
	})

}
