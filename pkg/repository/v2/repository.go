// Package v2 is the repository layer of the v2 engine. It reads and writes v2 tables only.
package v2

import (
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// DefaultNamespace is the namespace of every task until SDKs send one.
const DefaultNamespace = "default"

type Repository interface {
	Tenants() TenantRepository
	Configs() ConfigRepository
	Processes() ProcessRepository
	Scheduler() SchedulerRepository
	Partitions() *PartitionCache
}

type sharedRepository struct {
	pool    *pgxpool.Pool
	queries *sqlcv2.Queries
	l       *zerolog.Logger
}

type repositoryImpl struct {
	tenants    TenantRepository
	configs    ConfigRepository
	processes  ProcessRepository
	scheduler  SchedulerRepository
	partitions *PartitionCache
}

func NewRepository(pool *pgxpool.Pool, l *zerolog.Logger, optIns OptIns) Repository {
	shared := &sharedRepository{pool: pool, queries: sqlcv2.New(), l: l}

	tenants := &tenantRepository{optIns: optIns, l: l}

	return &repositoryImpl{
		tenants:    tenants,
		configs:    newConfigRepository(shared),
		processes:  newProcessRepository(shared),
		scheduler:  newSchedulerRepository(shared),
		partitions: newPartitionCache(shared, tenants),
	}
}

func (r *repositoryImpl) Tenants() TenantRepository      { return r.tenants }
func (r *repositoryImpl) Configs() ConfigRepository      { return r.configs }
func (r *repositoryImpl) Processes() ProcessRepository   { return r.processes }
func (r *repositoryImpl) Scheduler() SchedulerRepository { return r.scheduler }
func (r *repositoryImpl) Partitions() *PartitionCache    { return r.partitions }
