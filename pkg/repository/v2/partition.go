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
	PartitionID   int16
	ChunkID       int64
	EventSequence string
}

type namespaceKey struct {
	tenantID  uuid.UUID
	namespace string
}

// maxCacheAge bounds the age of the copy a writer resolves a chunk from. A writer may keep inserting
// into a rolled chunk for as long as its copy predates the roll, and the roller seals that chunk one
// grace period (30 s by default) after the roll, so the bound stays well under the grace. Run
// refreshes the copy far more often; the bound applies when the refresher has stopped or is failing.
const maxCacheAge = 5 * time.Second

// PartitionCache is a process's read-only copy of namespace placement and of each partition's
// active chunk. Writers never decide placement and never roll a chunk; they only follow what the
// scheduling layer wrote.
type PartitionCache struct {
	shared  *sharedRepository
	tenants TenantRepository
	running atomic.Bool

	mu         sync.RWMutex
	namespaces map[namespaceKey]int16
	active     map[int16]int64

	refreshMu   sync.Mutex
	lastRefresh time.Time

	// maxAge is maxCacheAge, shorter in tests
	maxAge time.Duration
}

func newPartitionCache(shared *sharedRepository, tenants TenantRepository) *PartitionCache {
	return &PartitionCache{
		shared:     shared,
		tenants:    tenants,
		namespaces: make(map[namespaceKey]int16),
		active:     make(map[int16]int64),
		maxAge:     maxCacheAge,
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

// refreshLocked reads a new copy. The copy is as old as its first read, however long the reads
// took: a chunk read first may roll while the second read waits.
func (c *PartitionCache) refreshLocked(ctx context.Context) error {
	read := time.Now()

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
	c.lastRefresh = read
	c.mu.Unlock()

	return nil
}

// ErrNamespaceNotPlaced means no scheduler has placed the namespace on a partition yet.
var ErrNamespaceNotPlaced = fmt.Errorf("namespace is not placed on a partition yet")

// Resolve returns where to write an event of the namespace, from a copy at most maxCacheAge old.
func (c *PartitionCache) Resolve(ctx context.Context, tenantID uuid.UUID, namespace string) (Placement, error) {
	p, refreshed, ok := c.lookup(tenantID, namespace)

	if ok && time.Since(refreshed) <= c.maxAge {
		return p, nil
	}

	// a hit from a copy past the bound is refreshed first; a namespace this process has not seen
	// is looked up again, at most a few times a second
	maxAge := 200 * time.Millisecond

	if ok {
		maxAge = c.maxAge
	}

	if err := c.refreshIfOlder(ctx, maxAge); err != nil {
		return Placement{}, err
	}

	p, refreshed, ok = c.lookup(tenantID, namespace)

	if !ok {
		return Placement{}, fmt.Errorf("%w: tenant %s namespace %s", ErrNamespaceNotPlaced, tenantID, namespace)
	}

	// a refresh that waited too long gives a copy that is already past the bound
	if age := time.Since(refreshed); age > c.maxAge {
		return Placement{}, fmt.Errorf("partition cache: the copy is %s old after a refresh, more than %s", age, c.maxAge)
	}

	return p, nil
}

// lookup returns the namespace's placement and when the copy it came from was read.
func (c *PartitionCache) lookup(tenantID uuid.UUID, namespace string) (Placement, time.Time, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	partitionID, ok := c.namespaces[namespaceKey{tenantID: tenantID, namespace: namespace}]

	if !ok {
		return Placement{}, time.Time{}, false
	}

	chunkID, ok := c.active[partitionID]

	if !ok {
		return Placement{}, time.Time{}, false
	}

	return Placement{PartitionID: partitionID, ChunkID: chunkID, EventSequence: sqlcv2.EventSequenceName(partitionID)}, c.lastRefresh, true
}
