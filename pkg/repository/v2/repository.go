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
}

type sharedRepository struct {
	pool    *pgxpool.Pool
	queries *sqlcv2.Queries
	l       *zerolog.Logger
}

type repositoryImpl struct {
	tenants TenantRepository
}

func NewRepository(pool *pgxpool.Pool, l *zerolog.Logger) Repository {
	shared := &sharedRepository{pool: pool, queries: sqlcv2.New(), l: l}

	return &repositoryImpl{
		tenants: newTenantRepository(shared),
	}
}

func (r *repositoryImpl) Tenants() TenantRepository { return r.tenants }
