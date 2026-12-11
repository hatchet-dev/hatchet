//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// One Postgres container per test binary, started by the first test that needs it, with
// sql/schema/v2.sql loaded and its partitions bootstrapped as hack/v2-schema does. Each test gets
// a tenant of its own on it.

var (
	sharedOnce sync.Once
	sharedPool *pgxpool.Pool
	sharedErr  error
	stopShared func()
)

func TestMain(m *testing.M) {
	code := m.Run()

	if stopShared != nil {
		stopShared()
	}

	os.Exit(code)
}

func startShared() {
	ctx := context.Background()

	container, err := postgres.Run(ctx,
		"postgres:15.6",
		postgres.WithDatabase("hatchet"),
		postgres.WithUsername("hatchet"),
		postgres.WithPassword("hatchet"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(30*time.Second),
		),
	)

	if err != nil {
		sharedErr = err
		return
	}

	stopShared = func() { _ = container.Terminate(context.Background()) }

	url, err := container.ConnectionString(ctx, "sslmode=disable")

	if err != nil {
		sharedErr = err
		return
	}

	schema, err := os.ReadFile("../../../sql/schema/v2.sql")

	if err != nil {
		sharedErr = err
		return
	}

	pool, err := pgxpool.New(ctx, url)

	if err != nil {
		sharedErr = err
		return
	}

	steps := []string{
		string(schema),
		`SELECT v2_create_partition(p::smallint) FROM generate_series(0, 3) p`,
	}

	for d := -1; d <= 1; d++ {
		steps = append(steps, fmt.Sprintf(`SELECT create_v2_uuid7_range_partition('v2_finalized_runs', '%s'::date)`, time.Now().UTC().AddDate(0, 0, d).Format("2006-01-02")))
	}

	for _, step := range steps {
		if _, err := pool.Exec(ctx, step); err != nil {
			sharedErr = err
			return
		}
	}

	sharedPool = pool
}

type testDB struct {
	pool     *pgxpool.Pool
	views    ViewController
	tenantID uuid.UUID
	place    Placement
	plain    *TaskConfig
	durable  *TaskConfig
}

const testNamespace = "default"

func newTestDB(tb testing.TB) *testDB {
	tb.Helper()

	sharedOnce.Do(startShared)
	require.NoError(tb, sharedErr)

	ctx := context.Background()
	tenantID := uuid.New()

	_, err := sharedPool.Exec(ctx, `SELECT v2_assign_namespace($1, $2)`, tenantID, testNamespace)
	require.NoError(tb, err)

	config := func(name string, kind sqlcv2.V2TaskVersionKind) *TaskConfig {
		var id uuid.UUID

		err := sharedPool.QueryRow(ctx,
			`INSERT INTO v2_task_version (tenant_id, namespace, name, kind, action_id, checksum) VALUES ($1, $2, $3, $4, $3, 'test') RETURNING id`,
			tenantID, testNamespace, name, string(kind),
		).Scan(&id)
		require.NoError(tb, err)

		return &TaskConfig{ID: id, Name: name, Kind: kind, ActionID: name, Priority: 1, ScheduleTimeout: 5 * time.Minute, Sticky: sqlcv2.V2StickyStrategyNONE, Revision: 1}
	}

	l := zerolog.Nop()
	repo := NewRepository(sharedPool, nil, &l)

	require.NoError(tb, repo.Partitions().Refresh(ctx))

	place, err := repo.Partitions().Resolve(ctx, tenantID, testNamespace)
	require.NoError(tb, err)

	return &testDB{
		pool:     sharedPool,
		views:    repo.Views(),
		tenantID: tenantID,
		place:    place,
		plain:    config("plain", sqlcv2.V2TaskVersionKindTASK),
		durable:  config("durable", sqlcv2.V2TaskVersionKindDURABLETASK),
	}
}

func newTaskID(tb testing.TB) uuid.UUID {
	id, err := uuid.NewV7()
	require.NoError(tb, err)

	return id
}

// createTasks creates n tasks of cfg in batches and returns their ids.
func (db *testDB) createTasks(tb testing.TB, cfg *TaskConfig, n int) []uuid.UUID {
	tb.Helper()

	ids := make([]uuid.UUID, 0, n)

	for len(ids) < n {
		batch := make([]CreateTaskOpts, 0, 500)

		for len(batch) < cap(batch) && len(ids)+len(batch) < n {
			id := newTaskID(tb)
			batch = append(batch, CreateTaskOpts{ID: id, Config: cfg, Input: []byte(`{}`), RootTaskID: id})
		}

		require.NoError(tb, db.views.CreateTasks(context.Background(), db.tenantID, testNamespace, nil, batch))

		for _, t := range batch {
			ids = append(ids, t.ID)
		}
	}

	return ids
}

// spawnChildren spawns n plain children of a durable parent on invocation 0, extending its log from
// node firstNode, in batches, and returns their ids (child i is node firstNode+i).
func (db *testDB) spawnChildren(tb testing.TB, parentID uuid.UUID, firstNode int64, n int) []uuid.UUID {
	tb.Helper()

	ids := make([]uuid.UUID, 0, n)

	for len(ids) < n {
		batch := make([]CreateTaskOpts, 0, 200)

		for len(batch) < cap(batch) && len(ids)+len(batch) < n {
			id := newTaskID(tb)
			batch = append(batch, CreateTaskOpts{ID: id, Config: db.plain, Input: []byte(`{}`), RootTaskID: id, ParentTaskID: &parentID, NodeID: firstNode + int64(len(ids)+len(batch))})
		}

		require.NoError(tb, db.views.SpawnDurable(context.Background(), db.tenantID, testNamespace, DurableSpawn{TaskID: parentID}, batch))

		for _, t := range batch {
			ids = append(ids, t.ID)
		}
	}

	return ids
}

// topicKinds is the kind of each event of the topic, in id order.
func (db *testDB) topicKinds(tb testing.TB, topicID uuid.UUID) []EventKind {
	tb.Helper()

	rows, err := db.pool.Query(context.Background(), fmt.Sprintf(`SELECT kind FROM %s WHERE topic_id = $1 ORDER BY id`, sqlcv2.EventTableName(db.place.ChunkID)), topicID)
	require.NoError(tb, err)

	defer rows.Close()

	var kinds []EventKind

	for rows.Next() {
		var k int16
		require.NoError(tb, rows.Scan(&k))
		kinds = append(kinds, EventKind(k))
	}

	require.NoError(tb, rows.Err())

	return kinds
}
