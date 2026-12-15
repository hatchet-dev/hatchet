package v2

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	lru "github.com/hashicorp/golang-lru/v2"
	"golang.org/x/sync/errgroup"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

var (
	// ErrChunkNotOffloaded: the chunk has no object yet (PENDING, OPEN, CLOSING or SEALED): its
	// events are in Postgres, and in Postgres only.
	ErrChunkNotOffloaded = errors.New("chunk is not in the object store")
	// ErrChunkExpired: nothing of the chunk remains (the tombstone), or its object is gone.
	ErrChunkExpired = errors.New("chunk expired")
	// ErrNoObjectStore: no object store is configured, so no chunk is ever offloaded.
	ErrNoObjectStore = errors.New("no v2 object store is configured")
)

// ColdChunkReader reads the events of a chunk from its object in the object store (06-offload.md):
// the cold path behind every read that lands on a chunk whose Postgres copy is gone (the OLAP
// readers reach it through their ChunkReader, olap_cold.go; the dispatcher's event reads directly).
// Two consumers:
// task activity (a task's own topic in each chunk of its span: the Activity tab, replay, the
// lifecycle join of a listed row) through ReadTopic, and user events (a tenant's
// USER_EVENT_RECEIVED by time: the Events page) through ReadNamespace, where the time range is a
// topic range because a user event's topic is its UUIDv7 id. Each call is one chunk and independent
// of the others, so a caller fans a span out over its chunks.
type ColdChunkReader interface {
	// ReadTopic is a topic's events in the chunk, in id order, kind-filtered when kinds is set.
	ReadTopic(ctx context.Context, chunkID, tenantNamespaceID int64, topicID uuid.UUID, kinds []EventKind) ([]StoredEvent, error)
	// ReadNamespace is a namespace's events whose topic lies in [fromTopic, toTopic), in
	// primary-key order, kind-filtered when kinds is set, at most limit when positive.
	ReadNamespace(ctx context.Context, chunkID, tenantNamespaceID int64, fromTopic, toTopic uuid.UUID, kinds []EventKind, limit int) ([]StoredEvent, error)
	// ReadEvent is one event by primary key; nil when the chunk does not hold it.
	ReadEvent(ctx context.Context, chunkID, tenantNamespaceID int64, topicID uuid.UUID, eventID int64) (*StoredEvent, error)
}

// blockFetchConcurrency bounds the ranged GETs one call issues at once.
const blockFetchConcurrency = 4

type chunkReader struct {
	*sharedRepository
	cache *blockCache
	// objects remembers the chunks read (key and block index): a chunk in the object store is
	// immutable, so a read inside a caller's transaction costs the chunk-row query once per process
	// rather than a second connection per call
	objects *lru.Cache[int64, *chunkObject]
}

// objectCacheSize bounds the chunk objects remembered (a few hundred KB each at most).
const objectCacheSize = 4096

func newChunkReader(shared *sharedRepository, cacheBytes int64) *chunkReader {
	objects, _ := lru.New[int64, *chunkObject](objectCacheSize)

	return &chunkReader{sharedRepository: shared, cache: newBlockCache(cacheBytes), objects: objects}
}

// chunkObject is what a cold read needs of a chunk.
type chunkObject struct {
	id      int64
	key     string
	entries []blockEntry
	// cachedAt bounds how long a cached object is served without re-reading the row: an expiry
	// (the object deleted, the row a tombstone) is seen within objectCacheTTL
	cachedAt time.Time
}

const objectCacheTTL = 5 * time.Minute

// object resolves the chunk's row and its block index (from the row, else from the object's footer).
func (r *chunkReader) object(ctx context.Context, chunkID int64) (*chunkObject, error) {
	store := r.objectStore()

	if store == nil {
		return nil, ErrNoObjectStore
	}

	if obj, ok := r.objects.Get(chunkID); ok && time.Since(obj.cachedAt) < objectCacheTTL {
		return obj, nil
	}

	rows, err := r.queries.GetChunkObjects(ctx, r.pool, []int64{chunkID})

	if err != nil {
		return nil, fmt.Errorf("could not read chunk %d: %w", chunkID, err)
	}

	if len(rows) == 0 {
		return nil, ErrChunkExpired
	}

	row := rows[0]

	switch row.State {
	case sqlcv2.V2ChunkStateEXPIRED:
		return nil, ErrChunkExpired
	case sqlcv2.V2ChunkStateUPLOADED, sqlcv2.V2ChunkStateCOLDSTORAGE:
	case sqlcv2.V2ChunkStatePENDING, sqlcv2.V2ChunkStateOPEN, sqlcv2.V2ChunkStateCLOSING, sqlcv2.V2ChunkStateSEALED:
		return nil, ErrChunkNotOffloaded
	default:
		return nil, fmt.Errorf("chunk %d: unknown state %s", chunkID, row.State)
	}

	obj := &chunkObject{id: chunkID, key: row.ObjectKey.String, cachedAt: time.Now()}

	if row.BlockIndex != nil {
		if obj.entries, err = parseBlockIndex(row.BlockIndex); err != nil {
			return nil, fmt.Errorf("chunk %d: %w", chunkID, err)
		}

		r.objects.Add(chunkID, obj)

		return obj, nil
	}

	// aged out of the row: the footer, cached like a block
	if footer, ok := r.cache.get(chunkID, -1); ok {
		obj.entries, err = parseBlockIndex(footer)
		return obj, err
	}

	tail, err := store.GetSuffix(ctx, obj.key, footerProbeLen)

	if err != nil {
		return nil, r.storeErr(ctx, chunkID, err)
	}

	footer, need, err := footerFromSuffix(tail)

	if err != nil {
		return nil, fmt.Errorf("chunk %d: %w", chunkID, err)
	}

	if need > 0 {
		if tail, err = store.GetSuffix(ctx, obj.key, need); err != nil {
			return nil, r.storeErr(ctx, chunkID, err)
		}

		if footer, _, err = footerFromSuffix(tail); err != nil {
			return nil, fmt.Errorf("chunk %d: %w", chunkID, err)
		}
	}

	footer = slices.Clone(footer)
	r.cache.put(chunkID, -1, footer)

	if obj.entries, err = parseBlockIndex(footer); err != nil {
		return nil, err
	}

	r.objects.Add(chunkID, obj)

	return obj, nil
}

// storeErr turns a missing object into the tombstone: the first reader to find the object deleted
// (a bucket lifecycle rule) expires the chunk row, so later reads say "expired" at once.
func (r *chunkReader) storeErr(ctx context.Context, chunkID int64, err error) error {
	if errors.Is(err, ErrObjectNotFound) {
		r.objects.Remove(chunkID)

		if _, eerr := r.queries.ExpireChunks(ctx, r.pool, []int64{chunkID}); eerr != nil {
			r.l.Warn().Err(eerr).Int64("chunk_id", chunkID).Msg("v2 cold read: could not expire a chunk whose object is gone")
		}

		return ErrChunkExpired
	}

	return fmt.Errorf("chunk %d: %w", chunkID, err)
}

// blocksFor is the range of blocks that may hold keys in [from, to]: records are in key order, so a
// key lies in the last block whose first key is below it and in every following block whose first
// key is at or below it (a topic that straddles blocks).
func (o *chunkObject) blocksFor(fromNS int64, fromTopic uuid.UUID, toNS int64, toTopic uuid.UUID) (int, int) {
	n := len(o.entries)
	start := sort.Search(n, func(i int) bool {
		e := o.entries[i]
		return compareKey(e.tenantNamespaceID, e.topicID, fromNS, fromTopic) >= 0
	}) - 1

	if start < 0 {
		start = 0
	}

	end := sort.Search(n, func(i int) bool {
		e := o.entries[i]
		return compareKey(e.tenantNamespaceID, e.topicID, toNS, toTopic) > 0
	})

	if end <= start {
		end = start + 1
	}

	return start, min(end, n)
}

// blocks fetches and inflates blocks [start, end), from the cache when it has them.
func (r *chunkReader) blocks(ctx context.Context, obj *chunkObject, start, end int) ([][]byte, error) {
	out := make([][]byte, end-start)
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(blockFetchConcurrency)

	for i := start; i < end; i++ {
		if b, ok := r.cache.get(obj.id, i); ok {
			out[i-start] = b
			continue
		}

		g.Go(func() error {
			e := obj.entries[i]
			raw, err := r.objectStore().GetRange(gctx, obj.key, e.offset, int64(e.length))

			if err != nil {
				return r.storeErr(ctx, obj.id, err)
			}

			block, err := decodeBlock(raw)

			if err != nil {
				return fmt.Errorf("chunk %d block %d: %w", obj.id, i, err)
			}

			r.cache.put(obj.id, i, block)
			out[i-start] = block

			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return nil, err
	}

	return out, nil
}

func kindOK(kinds []EventKind, k EventKind) bool {
	return len(kinds) == 0 || slices.Contains(kinds, k)
}

func (r *chunkReader) ReadTopic(ctx context.Context, chunkID, tenantNamespaceID int64, topicID uuid.UUID, kinds []EventKind) ([]StoredEvent, error) {
	obj, err := r.object(ctx, chunkID)

	if err != nil {
		return nil, err
	}

	if len(obj.entries) == 0 {
		return nil, nil
	}

	start, end := obj.blocksFor(tenantNamespaceID, topicID, tenantNamespaceID, topicID)
	blocks, err := r.blocks(ctx, obj, start, end)

	if err != nil {
		return nil, err
	}

	var out []StoredEvent

	for _, block := range blocks {
		err := eachRecord(block, func(ev StoredEvent) bool {
			c := compareKey(ev.TenantNamespaceID, ev.TopicID, tenantNamespaceID, topicID)

			if c > 0 {
				return false
			}

			if c == 0 && kindOK(kinds, ev.Kind) {
				out = append(out, ev)
			}

			return true
		})

		if err != nil {
			return nil, fmt.Errorf("chunk %d: %w", chunkID, err)
		}
	}

	return out, nil
}

func (r *chunkReader) ReadNamespace(ctx context.Context, chunkID, tenantNamespaceID int64, fromTopic, toTopic uuid.UUID, kinds []EventKind, limit int) ([]StoredEvent, error) {
	obj, err := r.object(ctx, chunkID)

	if err != nil {
		return nil, err
	}

	if len(obj.entries) == 0 {
		return nil, nil
	}

	start, end := obj.blocksFor(tenantNamespaceID, fromTopic, tenantNamespaceID, toTopic)

	// a block whose first key is at or past (ns, toTopic) holds nothing of the range
	for end > start+1 {
		e := obj.entries[end-1]

		if compareKey(e.tenantNamespaceID, e.topicID, tenantNamespaceID, toTopic) < 0 {
			break
		}

		end--
	}

	var out []StoredEvent

	// a few blocks at a time, so a small limit over a wide range fetches and holds only what it
	// needs (the range may be most of a chunk)
	for lo := start; lo < end; lo += blockFetchConcurrency {
		blocks, err := r.blocks(ctx, obj, lo, min(lo+blockFetchConcurrency, end))

		if err != nil {
			return nil, err
		}

		for _, block := range blocks {
			done := false

			err := eachRecord(block, func(ev StoredEvent) bool {
				if compareKey(ev.TenantNamespaceID, ev.TopicID, tenantNamespaceID, toTopic) >= 0 {
					done = true
					return false
				}

				if compareKey(ev.TenantNamespaceID, ev.TopicID, tenantNamespaceID, fromTopic) >= 0 && kindOK(kinds, ev.Kind) {
					out = append(out, ev)

					if limit > 0 && len(out) >= limit {
						done = true
						return false
					}
				}

				return true
			})

			if err != nil {
				return nil, fmt.Errorf("chunk %d: %w", chunkID, err)
			}

			if done {
				return out, nil
			}
		}
	}

	return out, nil
}

func (r *chunkReader) ReadEvent(ctx context.Context, chunkID, tenantNamespaceID int64, topicID uuid.UUID, eventID int64) (*StoredEvent, error) {
	events, err := r.ReadTopic(ctx, chunkID, tenantNamespaceID, topicID, nil)

	if err != nil {
		return nil, err
	}

	for i := range events {
		if events[i].ID == eventID {
			return &events[i], nil
		}
	}

	return nil, nil
}

// blockCache is the per-process LRU of inflated blocks (and footers, at block -1), bounded in bytes.
type blockCache struct {
	mu    sync.Mutex
	max   int64
	size  int64
	order *list.List
	items map[blockKey]*list.Element
}

type blockKey struct {
	chunkID int64
	block   int
}

type blockItem struct {
	key  blockKey
	data []byte
}

func newBlockCache(maxBytes int64) *blockCache {
	return &blockCache{max: maxBytes, order: list.New(), items: make(map[blockKey]*list.Element)}
}

func (c *blockCache) get(chunkID int64, block int) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	el, ok := c.items[blockKey{chunkID, block}]

	if !ok {
		return nil, false
	}

	c.order.MoveToFront(el)

	return el.Value.(*blockItem).data, true
}

func (c *blockCache) put(chunkID int64, block int, data []byte) {
	if int64(len(data)) > c.max {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	key := blockKey{chunkID, block}

	if el, ok := c.items[key]; ok {
		c.size += int64(len(data)) - int64(len(el.Value.(*blockItem).data))
		el.Value.(*blockItem).data = data
		c.order.MoveToFront(el)
	} else {
		c.items[key] = c.order.PushFront(&blockItem{key: key, data: data})
		c.size += int64(len(data))
	}

	for c.size > c.max {
		last := c.order.Back()
		it := last.Value.(*blockItem)
		c.order.Remove(last)
		delete(c.items, it.key)
		c.size -= int64(len(it.data))
	}
}
