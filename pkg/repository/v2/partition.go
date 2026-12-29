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

// namespacePlacement is what the cache keeps per namespace: its partition and its surrogate.
type namespacePlacement struct {
	partitionID       int16
	tenantNamespaceID int64
}

// PartitionCache is a process's read-only copy of namespace placement and of each partition's
// active chunk. Writers never decide placement and never close a chunk; they only follow what
// opt-in and the scheduling layer wrote.
type PartitionCache struct {
	shared  *sharedRepository
	tenants TenantRepository
	running atomic.Bool

	mu         sync.RWMutex
	namespaces map[namespaceKey]namespacePlacement
	active     map[int16]int64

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

// ErrNamespaceNotPlaced means the namespace has no partition. Opt-in places a tenant's default
// namespace, so this is a tenant that is not on v2 or a namespace nothing has placed.
var ErrNamespaceNotPlaced = fmt.Errorf("namespace is not placed on a partition")

// Resolve returns where to write an event of the namespace, from the process's copy, which Run
// keeps about a second behind the database. A write into a chunk that was sealed since the copy was
// read fails with V2C01.
func (c *PartitionCache) Resolve(ctx context.Context, tenantID uuid.UUID, namespace string) (Placement, error) {
	if p, ok := c.lookup(tenantID, namespace); ok {
		return p, nil
	}

	// a namespace the copy does not hold may have been placed since the last refresh: read again,
	// at most a few times a second
	if err := c.refreshIfOlder(ctx, 200*time.Millisecond); err != nil {
		return Placement{}, err
	}

	if p, ok := c.lookup(tenantID, namespace); ok {
		return p, nil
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
