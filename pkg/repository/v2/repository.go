// Package v2 is the repository layer of the v2 engine. It is additive: it writes v2 tables only,
// and reads v0 tables once, when a tenant opts in.
package v2

import (
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/internal/cel"
	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	hatchetprom "github.com/hatchet-dev/hatchet/pkg/integrations/metrics/prometheus"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

func (s *sharedRepository) objectStore() ObjectStore {
	if p := s.store.Load(); p != nil {
		return *p
	}

	return nil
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

func (r *repositoryImpl) Chunks() ColdChunkReader { return r.chunks }

func (r *repositoryImpl) SetObjectStore(store ObjectStore, cacheBytes int64) {
	if cacheBytes > 0 {
		r.chunks.cache = newBlockCache(cacheBytes)
	}

	r.shared.store.Store(&store)
}
