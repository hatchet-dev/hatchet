package v2

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// reportWriters is how many report writes run at once; past it, reports queue and the next
	// write takes them together
	reportWriters = 10
	// maxReportBatch is how many reports one write takes at most
	maxReportBatch = 40
)

// reportBatcher writes worker reports in batches: whoever submits a report while a writer slot is
// free becomes a writer and writes what is queued, its own report included, in one transaction.
// Under low load a batch is one report; under load, reports queued behind busy writers share a
// transaction instead of each taking their own. No goroutine of its own runs, so nothing outlives
// the callers.
type reportBatcher struct {
	vc      *viewController
	writers chan struct{}

	mu     sync.Mutex
	queued []*reportRequest
}

type reportRequest struct {
	tenantID uuid.UUID
	place    Placement
	op       *writeOp
	// taken is set once a writer has the request; done is closed once its write has returned
	taken bool
	done  chan struct{}
	err   error
}

func newReportBatcher(vc *viewController) *reportBatcher {
	return &reportBatcher{vc: vc, writers: make(chan struct{}, reportWriters)}
}

// write writes the op, batched with whatever other reports are queued, and returns its own
// refusal (IsTaskNotActive) or its write's error, as one would.
func (b *reportBatcher) write(ctx context.Context, tenantID uuid.UUID, place Placement, op *writeOp) error {
	req := &reportRequest{tenantID: tenantID, place: place, op: op, done: make(chan struct{})}

	b.mu.Lock()
	b.queued = append(b.queued, req)
	b.mu.Unlock()

	for {
		select {
		case <-req.done:
			return req.result()
		case b.writers <- struct{}{}:
			b.writeNext(ctx)
			<-b.writers
		}

		// When more reports are queued ahead of this one than a batch takes, the batch just written
		// was without it. The caller writes until its own report is in a batch and no longer: the
		// callers still queued write the rest.
		if b.isTaken(req) {
			<-req.done

			return req.result()
		}
	}
}

func (req *reportRequest) result() error {
	if req.err != nil {
		return req.err
	}

	return req.op.err
}

// writeNext writes one batch of what is queued.
func (b *reportBatcher) writeNext(ctx context.Context) {
	batch := b.take()

	if len(batch) == 0 {
		return
	}

	// a batch carries other callers' reports, which this caller's cancellation must not fail
	b.writeBatch(context.WithoutCancel(ctx), batch)

	for _, req := range batch {
		close(req.done)
	}
}

// writeBatch writes the batch as one transaction. A statement that one report fails fails them all,
// other tenants' included, so the reports are then written one by one and only that one's caller
// gets the error.
func (b *reportBatcher) writeBatch(ctx context.Context, batch []*reportRequest) {
	err := b.vc.writeGroups(ctx, nil, groupReports(batch))

	if len(batch) == 1 || !isStatementError(err) {
		for _, req := range batch {
			req.err = err
		}

		return
	}

	for _, req := range batch {
		req.err = b.vc.write(ctx, req.tenantID, req.place, nil, req.op)
	}
}

// isStatementError: Postgres refused one of the write's statements, so nothing of it committed. A
// sealed chunk is not one: it refuses every report of the batch, and each caller refreshes its
// placement before it writes again (retryOnSealedChunk).
func isStatementError(err error) bool {
	var pgErr *pgconn.PgError

	return errors.As(err, &pgErr) && pgErr.Code != codeSealedChunk
}

// take removes up to maxReportBatch queued reports of the first one's partition: one transaction
// writes into one partition's chunks.
func (b *reportBatcher) take() []*reportRequest {
	b.mu.Lock()
	defer b.mu.Unlock()

	if len(b.queued) == 0 {
		return nil
	}

	partition := b.queued[0].place.PartitionID
	var batch, rest []*reportRequest

	for _, req := range b.queued {
		if len(batch) < maxReportBatch && req.place.PartitionID == partition {
			req.taken = true
			batch = append(batch, req)
		} else {
			rest = append(rest, req)
		}
	}

	b.queued = rest

	return batch
}

func (b *reportBatcher) isTaken(req *reportRequest) bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	return req.taken
}

// groupReports makes one write group per namespace, ordered by tenant then namespace, so two
// batches lock the rows of the namespaces they share in the same order.
func groupReports(batch []*reportRequest) []*writeGroup {
	type key struct {
		tenantID uuid.UUID
		place    Placement
	}

	byKey := make(map[key]*writeGroup)
	var groups []*writeGroup

	for _, req := range batch {
		k := key{tenantID: req.tenantID, place: req.place}
		g, ok := byKey[k]

		if !ok {
			g = &writeGroup{tenantID: req.tenantID, place: req.place}
			byKey[k] = g
			groups = append(groups, g)
		}

		g.ops = append(g.ops, req.op)
	}

	slices.SortFunc(groups, func(a, b *writeGroup) int {
		return cmp.Or(bytes.Compare(a.tenantID[:], b.tenantID[:]), cmp.Compare(a.place.TenantNamespaceID, b.place.TenantNamespaceID))
	})

	return groups
}
