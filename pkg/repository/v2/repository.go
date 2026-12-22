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
}

type sharedRepository struct {
	pool    *pgxpool.Pool
	queries *sqlcv2.Queries
	l       *zerolog.Logger
}

type repositoryImpl struct {
	tenants   TenantRepository
	configs   ConfigRepository
	processes ProcessRepository
	scheduler SchedulerRepository
}

func NewRepository(pool *pgxpool.Pool, l *zerolog.Logger, optIns OptIns) Repository {
	shared := &sharedRepository{pool: pool, queries: sqlcv2.New(), l: l}

	return &repositoryImpl{
		tenants:   &tenantRepository{optIns: optIns, l: l},
		configs:   newConfigRepository(shared),
		processes: newProcessRepository(shared),
		scheduler: newSchedulerRepository(shared),
	}
}

func (r *repositoryImpl) Tenants() TenantRepository      { return r.tenants }
func (r *repositoryImpl) Configs() ConfigRepository      { return r.configs }
func (r *repositoryImpl) Processes() ProcessRepository   { return r.processes }
func (r *repositoryImpl) Scheduler() SchedulerRepository { return r.scheduler }
