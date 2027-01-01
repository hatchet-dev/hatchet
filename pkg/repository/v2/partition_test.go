//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

func TestPartitionCache_UnknownNamespace_IsReadFromTheDatabase(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pool := startPostgres(t)

	tenantID := uuid.New()
	placeTenant(t, pool, tenantID)

	cache := newTestRepository(t, pool).Partitions()

	place, err := cache.Resolve(ctx, tenantID, DefaultNamespace)
	require.NoError(t, err)

	open := queryOne[int64](t, pool, `SELECT active_chunk_id FROM v2_partition WHERE id = $1`, place.PartitionID)

	assert.Equal(t, open, place.ChunkID,
		"a placed namespace resolves to its partition's open chunk %d; got chunk %d", open, place.ChunkID)

	_, err = cache.Resolve(ctx, tenantID, "other")

	assert.ErrorIs(t, err, ErrNamespaceNotPlaced, "a namespace nothing has placed has nowhere to write")
}

func TestPartitionCache_FirstResolve_PlacesTheDefaultNamespace(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pool := startPostgres(t)
	tenantID := uuid.New()

	caches := []*PartitionCache{newTestRepository(t, pool).Partitions(), newTestRepository(t, pool).Partitions()}
	places := make([]Placement, len(caches))

	var g errgroup.Group

	for i, cache := range caches {
		g.Go(func() (err error) {
			places[i], err = cache.Resolve(ctx, tenantID, DefaultNamespace)
			return err
		})
	}

	require.NoError(t, g.Wait())
	assert.True(t, placed(t, pool, tenantID))
	assert.Equal(t, places[0], places[1], "both processes write to the same partition and chunk")
}

func TestPartitionCache_RunningLoopStops_WaitingLoopTakesOver(t *testing.T) {
	t.Parallel()

	cache := newTestRepository(t, startPostgres(t)).Partitions()

	first, stopFirst := context.WithCancel(context.Background())
	second, stopSecond := context.WithCancel(context.Background())
	defer stopSecond()

	firstDone := make(chan struct{})

	go func() {
		defer close(firstDone)
		cache.Run(first, 10*time.Millisecond)
	}()

	require.Eventually(t, func() bool { return len(cache.running) == 1 }, 5*time.Second, time.Millisecond)

	go cache.Run(second, 10*time.Millisecond)

	stopFirst()
	<-firstDone

	stopped := time.Now()

	require.Eventually(t, func() bool { return time.Since(stopped) > cache.age() }, 5*time.Second, 10*time.Millisecond,
		"invariant: the cache keeps refreshing while any process component runs it")
}
