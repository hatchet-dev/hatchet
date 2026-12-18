// Package v2 is the repository layer of the v2 engine. It is additive: it writes v2 tables only,
// and reads v0 tables once, when a tenant opts in.
package v2

import (
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/internal/cel"
	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	hatchetprom "github.com/hatchet-dev/hatchet/pkg/integrations/metrics/prometheus"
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
	// Offload is the chunk exporter's side of the log and Chunks the cold read path behind every
	// read of a chunk whose Postgres copy is gone (06-offload.md). SetObjectStore configures the
	// store both use, once, before the services start; without it nothing is exported and every
	// read is served from Postgres.
	Offload() OffloadRepository
	Chunks() ColdChunkReader
	SetObjectStore(store ObjectStore, cacheBytes int64)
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
	// store is the object store the exporter writes and the cold reader reads; nil until set
	store atomic.Pointer[ObjectStore]
	// cold reads a chunk whose Postgres copy is gone from its object (06-offload.md)
	cold *chunkReader
	// traces: the engine keeps traces (WithTraces); the ingest then names the engine's trace in a
	// run's metadata when the caller named none
	traces bool
}

func (s *sharedRepository) objectStore() ObjectStore {
	if p := s.store.Load(); p != nil {
		return *p
	}

	return nil
}

type repositoryImpl struct {
	tenants    TenantRepository
	configs    ConfigRepository
	scheduler  SchedulerRepository
	partitions *PartitionCache
	views      ViewController
	operators  OperatorRepository
	olap       OLAPRepository
	offload    OffloadRepository
	chunks     *chunkReader
	shared     *sharedRepository
	pool       *pgxpool.Pool
}

// RepositoryOpt tunes the repository.
type RepositoryOpt func(*repositoryOpts)

type repositoryOpts struct {
	olapChunkParallelism int
	observers            olapObservers
}

// WithOLAPChunkParallelism is how many chunks of the log an OLAP read fans out to at once
// (V2OLAPChunkParallelism); the default is defaultChunkParallelism.
func WithOLAPChunkParallelism(n int) RepositoryOpt {
	return func(o *repositoryOpts) { o.olapChunkParallelism = n }
}

// WithTraces has the OLAP writer derive the engine spans of the runs it projects (the engine's
// observability is enabled, SERVER_OBSERVABILITY_ENABLED); off, the trace tables hold the SDKs'
// spans alone.
func WithTraces(enabled bool) RepositoryOpt {
	return func(o *repositoryOpts) { o.observers.traces = enabled }
}

// WithTenantMetrics has the OLAP writer observe the tenant's Prometheus series for the runs it
// projects, for the tenants the gate admits; nil observes nothing (SERVER_PROMETHEUS_ENABLED off).
func WithTenantMetrics(gate *hatchetprom.Gate) RepositoryOpt {
	return func(o *repositoryOpts) { o.observers.metrics = gate }
}

// NewRepository builds the repository on pool. wakeups is the engine's pub/sub, on which every
// write batch publishes its events once committed and the scheduler pushes to the dispatchers;
// nil publishes nothing (tools).
func NewRepository(pool *pgxpool.Pool, wakeups msgqueue.PubSub, l *zerolog.Logger, opts ...RepositoryOpt) Repository {
	var o repositoryOpts

	for _, f := range opts {
		f(&o)
	}

	shared := &sharedRepository{pool: pool, queries: sqlcv2.New(), l: l, celParser: cel.NewCELParser(), traces: o.observers.traces}

	tenants := newTenantRepository(shared)
	partitions := newPartitionCache(shared, tenants)
	log := newEventLog(shared)
	configs := newConfigRepository(shared)
	shared.configs = configs.(*configRepository)

	views := newViewController(shared, log, partitions, wakeups)

	chunks := newChunkReader(shared, defaultColdCacheBytes)
	shared.cold = chunks

	return &repositoryImpl{
		tenants:    tenants,
		configs:    configs,
		scheduler:  newSchedulerRepository(shared, log, views.(*viewController), wakeups),
		partitions: partitions,
		views:      views,
		pool:       pool,
		operators:  newOperatorRepository(shared),
		olap:       newOLAPRepository(shared, configs, partitions, o.olapChunkParallelism, o.observers),
		offload:    newOffloadRepository(shared),
		chunks:     chunks,
		shared:     shared,
	}
}

// defaultColdCacheBytes bounds the cold reader's block cache until SetObjectStore sizes it.
const defaultColdCacheBytes = 256 << 20

func (r *repositoryImpl) Tenants() TenantRepository      { return r.tenants }
func (r *repositoryImpl) Configs() ConfigRepository      { return r.configs }
func (r *repositoryImpl) Scheduler() SchedulerRepository { return r.scheduler }
func (r *repositoryImpl) Partitions() *PartitionCache    { return r.partitions }
func (r *repositoryImpl) Views() ViewController          { return r.views }
func (r *repositoryImpl) Operators() OperatorRepository  { return r.operators }
func (r *repositoryImpl) OLAP() OLAPRepository           { return r.olap }
func (r *repositoryImpl) Offload() OffloadRepository     { return r.offload }
func (r *repositoryImpl) Chunks() ColdChunkReader        { return r.chunks }

func (r *repositoryImpl) SetObjectStore(store ObjectStore, cacheBytes int64) {
	if cacheBytes > 0 {
		r.chunks.cache = newBlockCache(cacheBytes)
	}

	r.shared.store.Store(&store)
}
func (r *repositoryImpl) MaxConns() int32 { return r.pool.Config().MaxConns }
