// Package v2 is the repository layer of the v2 engine. It reads and writes v2 tables only.
package v2

import (
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/internal/cel"
	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// DefaultNamespace is the namespace of every task until SDKs send one.
const DefaultNamespace = "default"

type Repository interface {
	Configs() ConfigRepository
	Processes() ProcessRepository
	Scheduler() SchedulerRepository
	Partitions() *PartitionCache
	Views() ViewController
}

type sharedRepository struct {
	pool *pgxpool.Pool
	// ddlPool connects directly to Postgres, bypassing pgbouncer.
	ddlPool               *pgxpool.Pool
	finalizedRunRetention time.Duration
	queries               *sqlcv2.Queries
	l                     *zerolog.Logger
	celParser             *cel.CELParser
}

type repositoryImpl struct {
	configs    ConfigRepository
	processes  ProcessRepository
	scheduler  SchedulerRepository
	partitions *PartitionCache
	views      ViewController
}

// NewRepository returns the v2 repository. Finished runs are kept for finalizedRunRetention, at least
// 24h, after they finish. Committed event batches are published on wakeups; nil publishes nothing.
func NewRepository(pool, ddlPool *pgxpool.Pool, finalizedRunRetention time.Duration, wakeups msgqueue.PubSub, l *zerolog.Logger) Repository {
	shared := &sharedRepository{
		pool:                  pool,
		ddlPool:               ddlPool,
		finalizedRunRetention: finalizedRunRetention,
		queries:               sqlcv2.New(),
		l:                     l,
		celParser:             cel.NewCELParser(),
	}
	partitions := newPartitionCache(shared)

	return &repositoryImpl{
		configs:    newConfigRepository(shared),
		processes:  newProcessRepository(shared),
		scheduler:  newSchedulerRepository(shared),
		partitions: partitions,
		views:      newViewController(shared, newEventLog(shared), partitions, wakeups),
	}
}

func (r *repositoryImpl) Configs() ConfigRepository      { return r.configs }
func (r *repositoryImpl) Processes() ProcessRepository   { return r.processes }
func (r *repositoryImpl) Scheduler() SchedulerRepository { return r.scheduler }
func (r *repositoryImpl) Partitions() *PartitionCache    { return r.partitions }
func (r *repositoryImpl) Views() ViewController          { return r.views }
