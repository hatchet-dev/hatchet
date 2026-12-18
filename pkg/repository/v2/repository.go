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
	// writePlanCacheAuto lets writes use cached generic plans (WithWritePlanCacheAuto)
	writePlanCacheAuto bool
}

// Option configures a Repository.
type Option func(*sharedRepository)

// WithWritePlanCacheAuto lets every write transaction use Postgres's generic plans instead of the
// pool's force_custom_plan. The write path's statements look rows up by primary key, which a
// generic plan serves from the unique index, so planning each execution is wasted server CPU.
func WithWritePlanCacheAuto() Option {
	return func(s *sharedRepository) { s.writePlanCacheAuto = true }
}

type repositoryImpl struct {
	tenants    TenantRepository
	configs    ConfigRepository
	scheduler  SchedulerRepository
	partitions *PartitionCache
	views      ViewController
	operators  OperatorRepository
	pool       *pgxpool.Pool
}

// NewRepository builds the repository on pool. wakeups is the engine's pub/sub, on which every
// write batch publishes its events once committed and the scheduler pushes to the dispatchers;
// nil publishes nothing (tools).
func NewRepository(pool *pgxpool.Pool, wakeups msgqueue.PubSub, l *zerolog.Logger, opts ...Option) Repository {
	shared := &sharedRepository{pool: pool, queries: sqlcv2.New(), l: l, celParser: cel.NewCELParser()}

	for _, opt := range opts {
		opt(shared)
	}

	tenants := newTenantRepository(shared)
	partitions := newPartitionCache(shared, tenants)
	log := newEventLog(shared)
	configs := newConfigRepository(shared)
	shared.configs = configs.(*configRepository)

	views := newViewController(shared, log, partitions, wakeups)

	return &repositoryImpl{
		tenants:    tenants,
		configs:    configs,
		scheduler:  newSchedulerRepository(shared, log, views.(*viewController), wakeups),
		partitions: partitions,
		views:      views,
		pool:       pool,
		operators:  newOperatorRepository(shared),
	}
}

func (r *repositoryImpl) Tenants() TenantRepository      { return r.tenants }
func (r *repositoryImpl) Configs() ConfigRepository      { return r.configs }
func (r *repositoryImpl) Scheduler() SchedulerRepository { return r.scheduler }
func (r *repositoryImpl) Partitions() *PartitionCache    { return r.partitions }
func (r *repositoryImpl) Views() ViewController          { return r.views }
func (r *repositoryImpl) Operators() OperatorRepository  { return r.operators }
func (r *repositoryImpl) MaxConns() int32                { return r.pool.Config().MaxConns }
