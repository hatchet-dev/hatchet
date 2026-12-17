package v2

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// Placement is where a namespace's events go right now.
type Placement struct {
	PartitionID int16
	// TenantNamespaceID is the namespace's surrogate (v2_tenant_namespace.id); every event carries it.
	TenantNamespaceID int64
	ChunkID           int64
	EventSequence     string
}

type namespaceKey struct {
	tenantID  uuid.UUID
	namespace string
}

// maxCacheAge is how long after a refresh finishes a writer may keep resolving chunks from its copy.
// The copy's reads happen before that, so it can be older by however long the refresh took. A writer
// that resolves a rolled chunk from an old copy gets V2C01 once the chunk is sealed and refreshes;
// the age decides how often that happens, not whether an event is lost. Run refreshes the copy far
// more often; the bound applies when the refresher has stopped or is failing.
const maxCacheAge = 5 * time.Second

// namespacePlacement is what the cache keeps per namespace: its partition and its surrogate.
type namespacePlacement struct {
	partitionID       int16
	tenantNamespaceID int64
}

// PartitionCache is a process's read-only copy of namespace placement and of each partition's
// active chunk. Writers never decide placement and never roll a chunk; they only follow what the
// scheduling layer wrote.
type PartitionCache struct {
	shared  *sharedRepository
	tenants TenantRepository
	running atomic.Bool

	mu         sync.RWMutex
	namespaces map[namespaceKey]namespacePlacement
	// byID is the reverse of namespaces: the surrogate a run-side row carries to its key
	byID   map[int64]namespaceKey
	active map[int16]int64

	refreshMu   sync.Mutex
	lastRefresh time.Time
}

func newPartitionCache(shared *sharedRepository, tenants TenantRepository) *PartitionCache {
	return &PartitionCache{
		shared:     shared,
		tenants:    tenants,
		namespaces: make(map[namespaceKey]namespacePlacement),
		active:     make(map[int16]int64),
	}
}

// Run refreshes the cache every interval until ctx ends. While no tenant is on v2 there is
// nothing to read and the tick does nothing. One loop per process: the scheduler and the
// dispatcher of one engine share the cache, and a second Run returns at once.
func (c *PartitionCache) Run(ctx context.Context, interval time.Duration) {
	if !c.running.CompareAndSwap(false, true) {
		return
	}

	defer c.running.Store(false)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		if c.tenants.Any(ctx) {
			if err := c.Refresh(ctx); err != nil && ctx.Err() == nil {
				c.shared.l.Error().Err(err).Msg("v2: could not refresh partition cache")
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (c *PartitionCache) Refresh(ctx context.Context) error {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	return c.refreshLocked(ctx)
}

// refreshIfOlder refreshes the copy unless it is at most maxAge old, so concurrent callers that
// found it old refresh it once.
func (c *PartitionCache) refreshIfOlder(ctx context.Context, maxAge time.Duration) error {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	if c.age() <= maxAge {
		return nil
	}

	return c.refreshLocked(ctx)
}

func (c *PartitionCache) age() time.Duration {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return time.Since(c.lastRefresh)
}

func (c *PartitionCache) refreshLocked(ctx context.Context) error {
	partitions, err := c.shared.queries.ListPartitions(ctx, c.shared.pool)

	if err != nil {
		return fmt.Errorf("could not list partitions: %w", err)
	}

	placements, err := c.shared.queries.ListTenantPartitions(ctx, c.shared.pool)

	if err != nil {
		return fmt.Errorf("could not list namespace placements: %w", err)
	}

	active := make(map[int16]int64, len(partitions))

	for _, p := range partitions {
		active[p.ID] = p.ActiveChunkID
	}

	namespaces := make(map[namespaceKey]namespacePlacement, len(placements))
	byID := make(map[int64]namespaceKey, len(placements))

	for _, p := range placements {
		if p.State != sqlcv2.V2NamespaceStateACTIVE {
			continue
		}

		key := namespaceKey{tenantID: p.TenantID, namespace: p.Namespace}
		namespaces[key] = namespacePlacement{partitionID: p.PartitionID, tenantNamespaceID: p.ID.Int64}
		byID[p.ID.Int64] = key
	}

	c.mu.Lock()
	c.active = active
	c.namespaces = namespaces
	c.byID = byID
	c.lastRefresh = time.Now()
	c.mu.Unlock()

	return nil
}

// ErrNamespaceNotPlaced means no scheduler has placed the namespace on a partition yet.
var ErrNamespaceNotPlaced = fmt.Errorf("namespace is not placed on a partition yet")

// Resolve returns where to write an event of the namespace, from a copy refreshed at most
// maxCacheAge ago.
func (c *PartitionCache) Resolve(ctx context.Context, tenantID uuid.UUID, namespace string) (Placement, error) {
	p, refreshed, ok := c.lookup(tenantID, namespace)

	if ok && time.Since(refreshed) <= maxCacheAge {
		return p, nil
	}

	// a hit from a copy past the bound is refreshed first; a namespace this process has not seen
	// is looked up again, at most a few times a second
	maxAge := 200 * time.Millisecond

	if ok {
		maxAge = maxCacheAge
	}

	if err := c.refreshIfOlder(ctx, maxAge); err != nil {
		return Placement{}, err
	}

	if p, _, ok := c.lookup(tenantID, namespace); ok {
		return p, nil
	}

	return Placement{}, fmt.Errorf("%w: tenant %s namespace %s", ErrNamespaceNotPlaced, tenantID, namespace)
}

// ResolveID is Resolve for a row that names its namespace by surrogate (v2_tenant_namespace.id, as
// the run-side views do): the placement and the namespace's name. A surrogate that is not one of
// tenantID's namespaces is not found: the row's tenant and its namespace must agree. The caller's
// right to the tenant is not checked here; the API's authorization does that against the tenant
// the row names (api/v1/server/authz).
func (c *PartitionCache) ResolveID(ctx context.Context, tenantID uuid.UUID, tenantNamespaceID int64) (Placement, string, error) {
	key, ok := c.keyOf(tenantID, tenantNamespaceID)

	if !ok {
		if err := c.refreshIfOlder(ctx, 200*time.Millisecond); err != nil {
			return Placement{}, "", err
		}

		if key, ok = c.keyOf(tenantID, tenantNamespaceID); !ok {
			return Placement{}, "", fmt.Errorf("%w: tenant %s namespace id %d", ErrNamespaceNotPlaced, tenantID, tenantNamespaceID)
		}
	}

	p, err := c.Resolve(ctx, key.tenantID, key.namespace)

	return p, key.namespace, err
}

// keyOf is the (tenant, namespace) a surrogate stands for, when it is one of the tenant's.
func (c *PartitionCache) keyOf(tenantID uuid.UUID, tenantNamespaceID int64) (namespaceKey, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	key, ok := c.byID[tenantNamespaceID]

	if !ok || key.tenantID != tenantID {
		return namespaceKey{}, false
	}

	return key, true
}

// lookup returns the namespace's placement and when the copy it came from was read.
func (c *PartitionCache) lookup(tenantID uuid.UUID, namespace string) (Placement, time.Time, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	ns, ok := c.namespaces[namespaceKey{tenantID: tenantID, namespace: namespace}]

	if !ok {
		return Placement{}, time.Time{}, false
	}

	chunkID, ok := c.active[ns.partitionID]

	if !ok {
		return Placement{}, time.Time{}, false
	}

	return Placement{PartitionID: ns.partitionID, TenantNamespaceID: ns.tenantNamespaceID, ChunkID: chunkID, EventSequence: sqlcv2.EventSequenceName(ns.partitionID)}, c.lastRefresh, true
}
