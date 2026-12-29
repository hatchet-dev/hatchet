// Package v2 is the repository layer of the v2 engine. It is additive: it writes v2 tables only,
// and reads v0 tables when a tenant opts in.
package v2

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/internal/cel"
	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

type Repository interface {
	Tenants() TenantRepository
	Configs() ConfigRepository
	Processes() ProcessRepository
	Scheduler() SchedulerRepository
	Partitions() *PartitionCache
	Views() ViewController
	Operators() OperatorRepository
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
	processes  ProcessRepository
	scheduler  SchedulerRepository
	partitions *PartitionCache
	views      ViewController
	operators  OperatorRepository
}

// NewRepository builds the repository on pool. wakeups is the engine's pub/sub, on which every
// write batch publishes its events once committed and the scheduler pushes to the dispatchers; nil
// publishes nothing (tools). The returned function stops the tenant refresh.
func NewRepository(ctx context.Context, pool *pgxpool.Pool, wakeups msgqueue.PubSub, l *zerolog.Logger) (Repository, func(), error) {
	shared := &sharedRepository{pool: pool, queries: sqlcv2.New(), l: l, celParser: cel.NewCELParser()}

	tenants := newTenantRepository(shared)
	if err := tenants.Refresh(ctx); err != nil {
		return nil, nil, err
	}

	shared.configs = newConfigRepository(shared)

	partitions := newPartitionCache(shared, tenants)
	log := newEventLog(shared)
	views := newViewController(shared, log, partitions, wakeups)

	registration, err := tenants.registerMetrics()
	if err != nil {
		l.Warn().Err(err).Msg("v2: could not register tenant cache metrics")
	}
	lifecycle, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		tenants.run(lifecycle)
	}()
	cleanup := func() {
		cancel()
		<-done
		if registration != nil {
			if err := registration.Unregister(); err != nil {
				l.Warn().Err(err).Msg("v2: could not unregister tenant cache metrics")
			}
		}
	}
	return &repositoryImpl{
		tenants:    tenants,
		configs:    shared.configs,
		processes:  newProcessRepository(shared),
		scheduler:  newSchedulerRepository(shared, log, views, wakeups),
		partitions: partitions,
		views:      views,
		operators:  newOperatorRepository(shared),
	}, cleanup, nil
}

func (r *repositoryImpl) Tenants() TenantRepository      { return r.tenants }
func (r *repositoryImpl) Configs() ConfigRepository      { return r.configs }
func (r *repositoryImpl) Processes() ProcessRepository   { return r.processes }
func (r *repositoryImpl) Scheduler() SchedulerRepository { return r.scheduler }
func (r *repositoryImpl) Partitions() *PartitionCache    { return r.partitions }
func (r *repositoryImpl) Views() ViewController          { return r.views }
func (r *repositoryImpl) Operators() OperatorRepository  { return r.operators }
