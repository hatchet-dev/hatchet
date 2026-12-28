//go:build !e2e && !load && !rampup && !integration

package repository_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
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
	configs, tenantID, namespace := repov2.NewRepository(pool, pool, 30*24*time.Hour, nil, nil).Configs(), uuid.New(), repov2.DefaultNamespace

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

	t.Run("event triggers follow the latest version", func(t *testing.T) {
		v1 := define("triggered", "v1", "service:a")
		v1.EventTriggers = []string{"old"}
		register(t, v1)

		v2 := define("triggered", "v2", "service:a")
		v2.EventTriggers = []string{"new"}
		registered := register(t, v2)

		// overwriting the older version does not bring its triggers back
		v1.Checksum = uuid.NewString()
		register(t, v1)

		old, err := configs.ListForEventKey(ctx, tenantID, namespace, "old")
		require.NoError(t, err)
		assert.Empty(t, old)

		current, err := configs.ListForEventKey(ctx, tenantID, namespace, "new")
		require.NoError(t, err)
		assert.Equal(t, []*repov2.TaskConfig{registered}, current)
	})

	t.Run("a new version of a paused definition is paused", func(t *testing.T) {
		queries := sqlcv2.New()
		register(t, define("paused", "v1", "service:a"))

		require.NoError(t, queries.PauseTaskVersion(ctx, pool, sqlcv2.PauseTaskVersionParams{
			TenantID: tenantID, Namespace: namespace, Name: "paused",
			PausedCronBehavior: sqlcv2.V2PausedQueueBehaviorSKIP, PausedScheduledBehavior: sqlcv2.V2PausedQueueBehaviorQUEUE,
			PausedQueueTtl: pgtype.Interval{Days: 1, Valid: true},
		}))

		register(t, define("paused", "v2", "service:a"))

		row, err := queries.GetLatestTaskVersion(ctx, pool, sqlcv2.GetLatestTaskVersionParams{TenantID: tenantID, Namespace: namespace, Name: "paused"})
		require.NoError(t, err)
		assert.Equal(t, "v2", row.Version)
		assert.True(t, row.PausedAt.Valid)
	})

	t.Run("a DAG is a definition per step and a shape", func(t *testing.T) {
		step := func(id string, parents ...string) repov2.StepOpts {
			return repov2.StepOpts{ReadableID: id, Parents: parents, TaskConfigOpts: define("", "", "service:"+id).TaskConfigOpts}
		}
		refund := step("refund")

		opts := define("order", "", "")
		opts.Steps, opts.OnFailure = []repov2.StepOpts{step("charge"), step("ship", "charge")}, &refund
		dag := register(t, opts)

		assert.True(t, dag.Durable)
		assert.Equal(t, repository.DAGOrchestratorActionId("order"), dag.ActionID)

		shape, err := sqlcv2.New().ListDAGSteps(ctx, pool, dag.ID)
		require.NoError(t, err)
		assert.Equal(t, []*sqlcv2.V2DagStep{
			{DagTaskVersionID: dag.ID, ReadableID: "charge", TaskVersionID: latest(t, "order/charge").ID, Position: 0, ParentReadableIds: []string{}},
			{DagTaskVersionID: dag.ID, ReadableID: "ship", TaskVersionID: latest(t, "order/ship").ID, Position: 1, ParentReadableIds: []string{"charge"}},
			{DagTaskVersionID: dag.ID, ReadableID: "refund", TaskVersionID: latest(t, "order/refund").ID, Position: 2, ParentReadableIds: []string{}, IsOnFailure: true},
		}, shape)

		opts.Checksum, opts.Steps = uuid.NewString(), opts.Steps[:1]
		register(t, opts)

		_, err = configs.GetLatest(ctx, tenantID, namespace, "order/ship")
		assert.ErrorIs(t, err, pgx.ErrNoRows, "a dropped step is no longer registered")
	})

	t.Run("a step added to an older DAG version does not become the latest", func(t *testing.T) {
		dag := func(version string, readableIDs ...string) repov2.PutTaskConfigOpts {
			opts := define("versioned-dag", version, "")

			for _, id := range readableIDs {
				opts.Steps = append(opts.Steps, repov2.StepOpts{ReadableID: id, TaskConfigOpts: define("", "", "service:"+version).TaskConfigOpts})
			}

			return opts
		}

		register(t, dag("v1", "a"))
		register(t, dag("v2", "a", "b"))
		register(t, dag("v1", "a", "b"))

		assert.Equal(t, "service:v2", latest(t, "versioned-dag/b").ActionID)
	})
}
