// Package harnessv2 gives a test of the v2 engine a repository on a database of its own, with one
// tenant on it and tasks in the states the scheduler leaves them in. Tests inside the repository
// package cannot import it and use v2test directly.
package harnessv2

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	v2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/repository/v2/v2test"
)

// Harness is one test's database, the repository on it and the tenant created for the test. Pool is
// for tests whose subject is the tables themselves.
type Harness struct {
	Repo     v2.Repository
	Pool     *pgxpool.Pool
	TenantID uuid.UUID

	schedulerID uuid.UUID
}

// New creates the database and a tenant with its default namespace placed: the v2 rows that opting
// in writes, without the copy from the v0 tables, which this database does not have. The tenant
// exists before the repository is built, so the repository's tenant set holds it from the start.
//
// A test runs with the transaction id check on (v2test.RequireTransactionIDs). A benchmark runs
// without it and with commits that do not wait for the disk.
func New(t testing.TB) *Harness {
	t.Helper()

	var pool *pgxpool.Pool
	if b, ok := t.(*testing.B); ok {
		pool = v2test.NewAsyncCommit(b)
	} else {
		pool = v2test.New(t)
		v2test.RequireTransactionIDs(t, pool)
	}

	ctx := t.Context()
	id := uuid.Must(uuid.NewV7())
	now := pgtype.Timestamptz{Time: time.Now(), Valid: true}
	q := sqlcv2.New()
	require.NoError(t, q.UpsertTenant(ctx, pool, sqlcv2.UpsertTenantParams{
		ID: id, CreatedAt: now, UpdatedAt: now, Name: "tenant", Slug: id.String(),
	}))

	_, err := q.AssignNamespace(ctx, pool, sqlcv2.AssignNamespaceParams{TenantID: id, Namespace: v2.DefaultNamespace})
	require.NoError(t, err)

	l := zerolog.Nop()
	repo := v2.NewRepository(pool, nil, &l)
	require.NoError(t, repo.Partitions().Refresh(ctx))

	return &Harness{Repo: repo, Pool: pool, TenantID: id, schedulerID: uuid.New()}
}

// TaskOpts returns defaults for a single task definition.
func TaskOpts(name string, durable bool) v2.PutTaskConfigOpts {
	return v2.PutTaskConfigOpts{
		Name:            name,
		Checksum:        uuid.NewString(),
		DefaultPriority: 1,
		Sticky:          sqlcv2.V2StickyStrategyNONE,
		TaskConfigOpts: v2.TaskConfigOpts{
			ActionID:         "action:" + name,
			IsDurable:        durable,
			ScheduleTimeout:  5 * time.Minute,
			ExecutionTimeout: time.Minute,
		},
	}
}

// Task registers a definition in the tenant's default namespace.
func (h *Harness) Task(t testing.TB, name string, durable bool) *v2.TaskConfig {
	t.Helper()
	cfg, err := h.Repo.Configs().PutTaskConfig(t.Context(), h.TenantID, v2.DefaultNamespace, TaskOpts(name, durable))
	require.NoError(t, err)
	return cfg
}

// AssignedTask creates a task of cfg and assigns its first attempt to a new worker, with the write
// the scheduler assigns with (WriteDecisions, fenced on the partition's claim). No scheduler loop
// runs and nothing is delivered to the worker.
func (h *Harness) AssignedTask(t testing.TB, cfg *v2.TaskConfig) uuid.UUID {
	t.Helper()
	ctx := t.Context()
	views := h.Repo.Views()
	id := uuid.Must(uuid.NewV7())
	_, err := views.CreateTasks(ctx, h.TenantID, v2.DefaultNamespace, nil, []v2.CreateTaskOpts{{
		ID: id, Config: cfg, RootTaskID: id, Input: []byte(`{}`),
	}})
	require.NoError(t, err)

	dispatcher := uuid.New()
	worker, err := views.RegisterWorker(ctx, h.TenantID, v2.DefaultNamespace, v2.CreateWorkerOpts{
		Name: "worker", ProcessID: dispatcher, Actions: []string{cfg.ActionID}, Slots: cfg.Slots,
	})
	require.NoError(t, err)

	runs, err := views.LookupRuns(ctx, h.TenantID, []uuid.UUID{id})
	require.NoError(t, err)
	require.Len(t, runs, 1)

	a := v2.Assignment{
		TaskID: id, WorkerID: worker, ProcessID: dispatcher,
		IsDurable: cfg.IsDurable(), ExecutionTimeout: cfg.ExecutionTimeout,
		CreatedChunkID: runs[0].Chunks[0], CreatedEventID: runs[0].CreatedEventID,
	}
	if a.IsDurable {
		a.InvocationCount = 1
	}

	place, err := h.Repo.Partitions().Resolve(ctx, h.TenantID, v2.DefaultNamespace)
	require.NoError(t, err)
	sched := h.Repo.Scheduler()
	grants, err := sched.ClaimPartitions(ctx, h.schedulerID, time.Hour)
	require.NoError(t, err)

	for _, grant := range grants {
		if grant.PartitionID != place.PartitionID {
			continue
		}

		pc := v2.PassContext{
			Placement: place,
			Namespace: v2.Namespace{ID: place.TenantNamespaceID, TenantID: h.TenantID, Namespace: v2.DefaultNamespace, PartitionID: place.PartitionID},
			Grant:     grant, ProcessID: h.schedulerID, Now: time.Now(),
		}
		written, err := sched.WriteDecisions(ctx, pc, v2.Decisions{Assignments: []v2.Assignment{a}})
		require.NoError(t, err)
		require.Len(t, written.Events, 1)
		require.Equal(t, v2.EventKindTaskAssigned, written.Events[0].Kind)
		require.Equal(t, id, written.Events[0].TopicID)
		return id
	}

	t.Fatalf("scheduler did not claim partition %d", place.PartitionID)
	return uuid.Nil
}
