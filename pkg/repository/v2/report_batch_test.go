//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"context"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// TestBatchedReportsEachGetTheirOwnResult: a refused report is refused to its own caller only,
// whichever batch it lands in.
func TestBatchedReportsEachGetTheirOwnResult(t *testing.T) {
	ctx := context.Background()
	e := newWriteEnv(t)

	assigned := make([]uuid.UUID, 3*maxReportBatch)

	for i := range assigned {
		assigned[i] = e.task(t, "ASSIGNED")
	}

	queued := e.task(t, "QUEUED")
	errs := make([]error, len(assigned))

	var (
		refused error
		wg      sync.WaitGroup
	)

	start := func(id uuid.UUID) error {
		return e.vc.reports.write(ctx, e.tenantID, e.place, e.start(id))
	}

	for i, id := range assigned {
		wg.Go(func() { errs[i] = start(id) })
	}

	wg.Go(func() { refused = start(queued) })
	wg.Wait()

	for i, id := range assigned {
		require.NoError(t, errs[i])
		require.Equal(t, "RUNNING", e.status(t, id))
	}

	require.True(t, IsTaskNotActive(refused))
	require.Equal(t, "QUEUED", e.status(t, queued))
}

// TestFailedReportDoesNotFailItsBatch: a report that Postgres refuses, here for a payload no text
// column holds, fails the transaction it shares with other reports. They are written without it.
func TestFailedReportDoesNotFailItsBatch(t *testing.T) {
	e := newWriteEnv(t)
	f := newWriteEnvOn(t, e.pool, e.repo)

	bad, good := e.task(t, "RUNNING"), f.task(t, "ASSIGNED")
	invalid := "\xff"

	batch := []*reportRequest{
		{tenantID: e.tenantID, place: e.place, op: e.finalize(t, FinalizeTaskOpts{TaskID: bad, Status: TaskFinalStatusFailed, ErrorMessage: &invalid})},
		{tenantID: f.tenantID, place: f.place, op: f.start(good)},
	}

	e.vc.reports.writeBatch(context.Background(), batch)

	require.Error(t, batch[0].result())
	require.Equal(t, "RUNNING", e.status(t, bad))

	require.NoError(t, batch[1].result())
	require.Equal(t, "RUNNING", f.status(t, good))
	require.Equal(t, 2, f.events(t, good), "TASK_CREATED and one TASK_STARTED")
}
