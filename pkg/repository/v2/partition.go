package v2

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// Placement identifies the partition, active chunk, and event sequence for a namespace.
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

// namespacePlacement is what the cache keeps per namespace: its partition and its surrogate.
type namespacePlacement struct {
	partitionID       int16
	tenantNamespaceID int64
}

// PartitionCache caches namespace-to-partition placements and each partition's active chunk ID.
type PartitionCache struct {
	shared *sharedRepository
	// running holds a value while a Run loop is refreshing
	running chan struct{}

	mu         sync.RWMutex
	namespaces map[namespaceKey]namespacePlacement
	active     map[int16]int64

	refreshMu   sync.Mutex
	lastRefresh time.Time
}

func newPartitionCache(shared *sharedRepository) *PartitionCache {
	return &PartitionCache{
		shared:     shared,
		running:    make(chan struct{}, 1),
		namespaces: make(map[namespaceKey]namespacePlacement),
		active:     make(map[int16]int64),
	}
}

// Run refreshes the cache every interval until ctx is canceled.
// One loop runs at a time. A concurrent call waits and takes over when the running loop stops, because
// the scheduler and the dispatcher share the cache and shut down at different times.
func (c *PartitionCache) Run(ctx context.Context, interval time.Duration) {
	select {
	case c.running <- struct{}{}:
	case <-ctx.Done():
		return
	}

	defer func() { <-c.running }()

	Tick(ctx, interval, func(ctx context.Context) {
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

	namespaces := make(map[namespaceKey]namespacePlacement, len(placements))

	for _, p := range placements {
		if p.State != sqlcv2.V2NamespaceStateACTIVE {
			continue
		}

		namespaces[namespaceKey{tenantID: p.TenantID, namespace: p.Namespace}] = namespacePlacement{partitionID: p.PartitionID, tenantNamespaceID: p.ID}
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

	ns, ok := c.namespaces[namespaceKey{tenantID: tenantID, namespace: namespace}]

	if !ok {
		return Placement{}, false
	}

	chunkID, ok := c.active[ns.partitionID]

	if !ok {
		return Placement{}, false
	}

	return Placement{PartitionID: ns.partitionID, TenantNamespaceID: ns.tenantNamespaceID, ChunkID: chunkID, EventSequence: sqlcv2.EventSequenceName(ns.partitionID)}, true
}
