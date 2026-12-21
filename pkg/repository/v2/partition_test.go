//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/v2/v2test"
)

// A namespace the process's copy does not hold is read from the database by the lookup that
// misses it.
func TestPartitionCache_UnknownNamespace_IsReadFromTheDatabase(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pool := v2test.New(t)

	tenantID := uuid.New()
	newTenant(t, pool, tenantID)
	require.NoError(t, newTestRepository(pool).Scheduler().PlaceTenants(ctx))

	cache := newTestRepository(pool).Partitions()

	place, err := cache.Resolve(ctx, tenantID, DefaultNamespace)
	require.NoError(t, err)

	open := queryOne[int64](t, pool, `SELECT active_chunk_id FROM v2_partition WHERE id = $1`, place.PartitionID)

	assert.Equal(t, open, place.ChunkID,
		"a placed namespace resolves to its partition's open chunk %d; got chunk %d", open, place.ChunkID)

	_, err = cache.Resolve(ctx, uuid.New(), DefaultNamespace)

	assert.ErrorIs(t, err, ErrNamespaceNotPlaced, "a tenant no scheduler has placed has nowhere to write")
}
