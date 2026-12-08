// Package v2 is the repository layer of the v2 engine. It is additive: it writes v2 tables only,
// and reads v0 tables once, when a tenant opts in.
package v2

import (
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

type Repository interface {
	Tenants() TenantRepository
	Configs() ConfigRepository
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
	scheduler  SchedulerRepository
	partitions *PartitionCache
}

func NewRepository(pool *pgxpool.Pool, l *zerolog.Logger) Repository {
	shared := &sharedRepository{pool: pool, queries: sqlcv2.New(), l: l}

	tenants := newTenantRepository(shared)

	return &repositoryImpl{
		tenants:    tenants,
		configs:    newConfigRepository(shared),
		scheduler:  newSchedulerRepository(shared),
		partitions: newPartitionCache(shared, tenants),
	}
}

func (r *repositoryImpl) Tenants() TenantRepository      { return r.tenants }
func (r *repositoryImpl) Configs() ConfigRepository      { return r.configs }
func (r *repositoryImpl) Scheduler() SchedulerRepository { return r.scheduler }
func (r *repositoryImpl) Partitions() *PartitionCache    { return r.partitions }
