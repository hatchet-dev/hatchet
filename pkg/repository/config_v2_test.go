//go:build !e2e && !load && !rampup && !integration

package repository_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// The subtests share one database and each uses definition names of its own.
func TestPutTaskConfig(t *testing.T) {
	pool, cleanup := repository.SetupPostgresWithMigration(t)
	defer cleanup()

	ctx := repository.TestContext(t)
	configs, tenantID, namespace := repov2.NewRepository(pool).Configs(), uuid.New(), repov2.DefaultNamespace

	// define is a task with a checksum of its own; an empty version names none
	define := func(name, version, action string) repov2.PutTaskConfigOpts {
		opts := repov2.PutTaskConfigOpts{
			Name: name, Checksum: uuid.NewString(), DefaultPriority: 1, Sticky: sqlcv2.V2StickyStrategyNONE,
			TaskConfigOpts: repov2.TaskConfigOpts{ActionID: action, ScheduleTimeout: time.Minute, ExecutionTimeout: time.Minute},
		}

		if version != "" {
			opts.Version = &version
		}

		return opts
	}
	register := func(t *testing.T, opts repov2.PutTaskConfigOpts) *repov2.TaskConfig {
		t.Helper()

		cfg, err := configs.PutTaskConfig(ctx, tenantID, namespace, opts)
		require.NoError(t, err)

		return cfg
	}
	latest := func(t *testing.T, name string) *repov2.TaskConfig {
		t.Helper()

		cfg, err := configs.GetLatest(ctx, tenantID, namespace, name)
		require.NoError(t, err)

		return cfg
	}

	t.Run("a registration with the same checksum is not written", func(t *testing.T) {
		opts := define("unchanged", "", "service:a")
		register(t, opts)

		opts.ActionID = "service:b"

		assert.Equal(t, "service:a", register(t, opts).ActionID)
	})

	t.Run("an existing version is overwritten in place", func(t *testing.T) {
		first := register(t, define("overwritten", "v1", "service:a"))
		second := register(t, define("overwritten", "v1", "service:b"))

		assert.Equal(t, first.ID, second.ID)
		assert.Equal(t, "service:b", second.ActionID)
	})

	t.Run("requires auth is stored on insert and on overwrite", func(t *testing.T) {
		opts := define("guarded", "", "service:a")

		for _, requiresAuth := range []bool{true, false, true} {
			opts.Checksum, opts.RequiresAuth = uuid.NewString(), requiresAuth
			register(t, opts)

			assert.Equal(t, requiresAuth, latest(t, "guarded").RequiresAuth)
		}
	})

	t.Run("only a new version becomes the latest", func(t *testing.T) {
		register(t, define("versioned", "v2", "service:a"))
		v1 := register(t, define("versioned", "v1", "service:a"))

		assert.Equal(t, v1.ID, latest(t, "versioned").ID)

		register(t, define("versioned", "v2", "service:b"))

		assert.Equal(t, v1.ID, latest(t, "versioned").ID)
	})

	t.Run("registrations of one name wait for each other", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		require.NoError(t, err)
		defer tx.Rollback(ctx) // nolint: errcheck

		require.NoError(t, sqlcv2.New().LockTaskVersionName(ctx, tx, sqlcv2.LockTaskVersionNameParams{
			TenantID: tenantID.String(), Namespace: namespace, Name: "locked",
		}))

		waiting, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()

		_, err = configs.PutTaskConfig(waiting, tenantID, namespace, define("locked", "", "service:a"))
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("policies are replaced with the version", func(t *testing.T) {
		opts := define("policies", "", "service:a")

		assert.Equal(t, map[string]int32{repov2.SlotTypeDefault: 1}, register(t, opts).Slots)

		opts = define("policies", "", "service:a")
		opts.SlotRequests = map[string]int32{"gpu": 2}

		assert.Equal(t, map[string]int32{"gpu": 2}, register(t, opts).Slots)
	})

	t.Run("the last declaration of a shared strategy wins", func(t *testing.T) {
		opts := define("sharing", "", "service:a")

		// the checksum stays the same: the strategy is not part of the version
		for _, maxRuns := range []int32{1, 7} {
			opts.SharedStrategies = []repov2.SharedConcurrencyStrategyOpts{
				{Name: "shared", Strategy: sqlcv2.V2ConcurrencyLimitStrategyCANCELINPROGRESS, Expression: "input.id", MaxRuns: maxRuns},
			}
			register(t, opts)

			var stored int32

			require.NoError(t, pool.QueryRow(ctx, "SELECT max_runs FROM v2_concurrency_strategy WHERE tenant_id = $1", tenantID).Scan(&stored))
			assert.Equal(t, maxRuns, stored)
		}
	})
}
