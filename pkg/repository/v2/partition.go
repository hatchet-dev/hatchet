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

// Placement identifies the partition, active chunk, and event sequence for a namespace.
type Placement struct {
	PartitionID   int16
	ChunkID       int64
	EventSequence string
}

type namespaceKey struct {
	tenantID  uuid.UUID
	namespace string
}

// PartitionCache caches namespace-to-partition placements and each partition's active chunk ID.
type PartitionCache struct {
	shared  *sharedRepository
	tenants TenantRepository
	running atomic.Bool

	mu         sync.RWMutex
	namespaces map[namespaceKey]int16
	active     map[int16]int64

	refreshMu   sync.Mutex
	lastRefresh time.Time
}

func newPartitionCache(shared *sharedRepository, tenants TenantRepository) *PartitionCache {
	return &PartitionCache{
		shared:     shared,
		tenants:    tenants,
		namespaces: make(map[namespaceKey]int16),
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

	TickIfAnyTenant(ctx, c.tenants, interval, func(ctx context.Context) {
		if err := c.Refresh(ctx); err != nil && ctx.Err() == nil {
			c.shared.l.Error().Err(err).Msg("v2: could not refresh partition cache")
		}
	})
}

func (c *PartitionCache) Refresh(ctx context.Context) error {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	return c.refreshLocked(ctx)
}

// refreshIfOlder refreshes only if the cache is older than maxAge, coalescing concurrent cache misses.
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

	namespaces := make(map[namespaceKey]int16, len(placements))

	for _, p := range placements {
		if p.State != sqlcv2.V2NamespaceStateACTIVE {
			continue
		}

		namespaces[namespaceKey{tenantID: p.TenantID, namespace: p.Namespace}] = p.PartitionID
	}

	c.mu.Lock()
	c.active = active
	c.namespaces = namespaces
	c.lastRefresh = time.Now()
	c.mu.Unlock()

	return nil
}

// ErrNamespaceNotPlaced is returned when a namespace has no active placement.
var ErrNamespaceNotPlaced = fmt.Errorf("namespace is not placed on a partition")

// Resolve returns the cached placement for (tenantID, namespace), refreshing on a miss.
// If namespace is DefaultNamespace and unplaced, Resolve assigns it in the database (call only for v2 tenants).
// Writes using a stale chunk ID fail with SQLSTATE V2C01 once that chunk is sealed.
func (c *PartitionCache) Resolve(ctx context.Context, tenantID uuid.UUID, namespace string) (Placement, error) {
	if p, ok := c.lookup(tenantID, namespace); ok {
		return p, nil
	}

	// Throttle miss-driven refreshes so bursts of unknown namespaces do not hammer the database.
	if err := c.refreshIfOlder(ctx, 200*time.Millisecond); err != nil {
		return Placement{}, err
	}

	if p, ok := c.lookup(tenantID, namespace); ok {
		return p, nil
	}

	if namespace == DefaultNamespace {
		if _, err := c.shared.queries.AssignNamespace(ctx, c.shared.pool, sqlcv2.AssignNamespaceParams{TenantID: tenantID, Namespace: namespace}); err != nil {
			return Placement{}, fmt.Errorf("could not place namespace: %w", err)
		}

		if err := c.Refresh(ctx); err != nil {
			return Placement{}, err
		}

		if p, ok := c.lookup(tenantID, namespace); ok {
			return p, nil
		}
	}

	return Placement{}, fmt.Errorf("%w: tenant %s namespace %s", ErrNamespaceNotPlaced, tenantID, namespace)
}

func (c *PartitionCache) lookup(tenantID uuid.UUID, namespace string) (Placement, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	partitionID, ok := c.namespaces[namespaceKey{tenantID: tenantID, namespace: namespace}]

	if !ok {
		return Placement{}, false
	}

	chunkID, ok := c.active[partitionID]

	if !ok {
		return Placement{}, false
	}

	return Placement{PartitionID: partitionID, ChunkID: chunkID, EventSequence: sqlcv2.EventSequenceName(partitionID)}, true
}
