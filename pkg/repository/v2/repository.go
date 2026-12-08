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
	Views() ViewController
	Outbox() *Outbox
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
	views      ViewController
	outbox     *Outbox
}

func NewRepository(pool *pgxpool.Pool, outbox *Outbox, l *zerolog.Logger) Repository {
	shared := &sharedRepository{pool: pool, queries: sqlcv2.New(), l: l}

	tenants := newTenantRepository(shared)
	partitions := newPartitionCache(shared, tenants)

	return &repositoryImpl{
		tenants:    tenants,
		configs:    newConfigRepository(shared),
		scheduler:  newSchedulerRepository(shared),
		partitions: partitions,
		views:      newViewController(shared, newEventLog(shared), partitions, outbox),
		outbox:     outbox,
	}
}

func (r *repositoryImpl) Tenants() TenantRepository      { return r.tenants }
func (r *repositoryImpl) Configs() ConfigRepository      { return r.configs }
func (r *repositoryImpl) Scheduler() SchedulerRepository { return r.scheduler }
func (r *repositoryImpl) Partitions() *PartitionCache    { return r.partitions }
func (r *repositoryImpl) Views() ViewController          { return r.views }
func (r *repositoryImpl) Outbox() *Outbox                { return r.outbox }
