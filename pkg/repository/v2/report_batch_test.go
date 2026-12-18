//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestBatchedReportsEachGetTheirOwnResult(t *testing.T) {
	ctx := context.Background()
	e := newWriteEnv(t)

	assigned := make([]uuid.UUID, 3*maxReportBatch)

	for i := range assigned {
		assigned[i] = e.task(t, "ASSIGNED")
	}

	// a start on a queued task is refused, whichever batch it lands in
	queued := e.task(t, "QUEUED")

	start := func(id uuid.UUID) error {
		attempt := int32(0)
		return e.vc.reports.write(ctx, e.tenantID, e.place, e.vc.startOp(ctx, e.place, id, &attempt, time.Now()))
	}

	errs := make([]error, len(assigned))
	var refused error
	var wg sync.WaitGroup

	for i, id := range assigned {
		wg.Go(func() { errs[i] = start(id) })
	}

	wg.Go(func() { refused = start(queued) })
	wg.Wait()

	for i, id := range assigned {
		require.NoError(t, errs[i])

		status, _ := e.row(t, id)
		require.Equal(t, "RUNNING", status)
	}

	require.True(t, IsTaskNotActive(refused))

	status, _ := e.row(t, queued)
	require.Equal(t, "QUEUED", status)
}
