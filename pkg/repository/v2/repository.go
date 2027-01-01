// Package v2 is the repository layer of the v2 engine. It reads and writes v2 tables only.
package v2

import (
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// DefaultNamespace is the namespace of every task until SDKs send one.
const DefaultNamespace = "default"

type Repository interface {
	Configs() ConfigRepository
}

type sharedRepository struct {
	pool    *pgxpool.Pool
	queries *sqlcv2.Queries
}

type repositoryImpl struct {
	configs ConfigRepository
}

func NewRepository(pool *pgxpool.Pool) Repository {
	shared := &sharedRepository{pool: pool, queries: sqlcv2.New()}

	return &repositoryImpl{configs: newConfigRepository(shared)}
}

func (r *repositoryImpl) Configs() ConfigRepository { return r.configs }
