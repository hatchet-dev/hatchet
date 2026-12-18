// Package v2 is the repository layer of the v2 engine. It is additive: it writes v2 tables only,
// and reads v0 tables once, when a tenant opts in.
package v2

import (
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/internal/cel"
	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

type Repository interface {
	Tenants() TenantRepository
	Configs() ConfigRepository
	Scheduler() SchedulerRepository
	Partitions() *PartitionCache
	Views() ViewController
	Operators() OperatorRepository
	// OLAP is the API's read model of v2 tenants and the writer that keeps it (05b-olap-core.md).
	OLAP() OLAPRepository
	// MaxConns is the size of the repository's connection pool.
	MaxConns() int32
}

type sharedRepository struct {
	pool      *pgxpool.Pool
	queries   *sqlcv2.Queries
	l         *zerolog.Logger
	celParser *cel.CELParser
	// configs is the task versions a write may need to read, a DAG's on every step that ends
	configs *configRepository
}

type repositoryImpl struct {
	tenants    TenantRepository
	configs    ConfigRepository
	scheduler  SchedulerRepository
	partitions *PartitionCache
	views      ViewController
	operators  OperatorRepository
	olap       OLAPRepository
	pool       *pgxpool.Pool
}

// RepositoryOpt tunes the repository.
type RepositoryOpt func(*repositoryOpts)

type repositoryOpts struct {
	olapChunkParallelism int
	tailPool             *pgxpool.Pool
	passWritePool        *pgxpool.Pool
}

// WithTailPool gives the scheduler's cursor reads (PollNamespaces, FetchNamespaceEvents) a pool of
// their own. A poll is one short read batch on the partition's input goroutine, and on the shared
// pool it waits behind the pass writes and the ingest batches: measured 13 ms p50 of wall for
// about 1.3 ms of server time with the pool saturated. A few connections are enough: every poll
// of every partition of the process runs on them, one at a time per partition.
func WithTailPool(pool *pgxpool.Pool) RepositoryOpt {
	return func(o *repositoryOpts) { o.tailPool = pool }
}

// WithPassWritePool is the pool the scheduler's pass writes use, apart from the repository's own:
// a pass that queues behind the RPC handlers for a connection of the shared pool waits tens of
// milliseconds under load, and nothing else in the pass is that slow. nil uses the repository's
// pool.
func WithPassWritePool(pool *pgxpool.Pool) RepositoryOpt {
	return func(o *repositoryOpts) { o.passWritePool = pool }
}

// WithOLAPChunkParallelism is how many chunks of the log an OLAP read fans out to at once
// (V2OLAPChunkParallelism); the default is defaultChunkParallelism.
func WithOLAPChunkParallelism(n int) RepositoryOpt {
	return func(o *repositoryOpts) { o.olapChunkParallelism = n }
}

// NewRepository builds the repository on pool. wakeups is the engine's pub/sub, on which every
// write batch publishes its events once committed and the scheduler pushes to the dispatchers;
// nil publishes nothing (tools).
func NewRepository(pool *pgxpool.Pool, wakeups msgqueue.PubSub, l *zerolog.Logger, opts ...RepositoryOpt) Repository {
	var o repositoryOpts

	for _, f := range opts {
		f(&o)
	}

	shared := &sharedRepository{pool: pool, queries: sqlcv2.New(), l: l, celParser: cel.NewCELParser()}

	tenants := newTenantRepository(shared)
	partitions := newPartitionCache(shared, tenants)
	log := newEventLog(shared)
	configs := newConfigRepository(shared)
	shared.configs = configs.(*configRepository)

	views := newViewController(shared, log, partitions, wakeups)
	scheduler := newSchedulerRepository(shared, log, views.(*viewController), wakeups, o.passWritePool).(*schedulerRepository)
	scheduler.tailPool = o.tailPool

	return &repositoryImpl{
		tenants:    tenants,
		configs:    configs,
		scheduler:  scheduler,
		partitions: partitions,
		views:      views,
		pool:       pool,
		operators:  newOperatorRepository(shared),
		olap:       newOLAPRepository(shared, configs, partitions, o.olapChunkParallelism),
	}
}

func (r *repositoryImpl) Tenants() TenantRepository      { return r.tenants }
func (r *repositoryImpl) Configs() ConfigRepository      { return r.configs }
func (r *repositoryImpl) Scheduler() SchedulerRepository { return r.scheduler }
func (r *repositoryImpl) Partitions() *PartitionCache    { return r.partitions }
func (r *repositoryImpl) Views() ViewController          { return r.views }
func (r *repositoryImpl) Operators() OperatorRepository  { return r.operators }
func (r *repositoryImpl) OLAP() OLAPRepository           { return r.olap }
func (r *repositoryImpl) MaxConns() int32                { return r.pool.Config().MaxConns }
