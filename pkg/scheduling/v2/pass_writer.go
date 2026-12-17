package v2

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// maxWriteDecisions is how many decisions one write takes from the queue at most: past it, a write
// holds its locks long enough to hold up the workers' reports.
const maxWriteDecisions = 1000

// passWriters is how many writes a partition's writer has in flight at once: a write that waits on
// the database holds up only the passes it took, and the others go on in the remaining writes.
const passWriters = 10

var errWriterStopped = errors.New("the partition's writer has stopped")

// passWriter writes the passes of one partition's namespaces. A loop hands it its pass and waits
// for the pass's own result, since it applies what was written before it decides again. The writer
// is passWriters loops on one queue, each writing one transaction at a time that takes every pass
// queued while it was busy: the slower the database, the more each write carries, and a loop that
// waits for its write keeps deciding nothing stale meanwhile. A pass goes to whichever loop is free,
// and waits while none is. The loops need no coordination: a namespace has one pass in flight, so
// its passes are never in two writes at once, and different namespaces' passes touch different rows.
type passWriter struct {
	repo  repov2.Repository
	stats *writeStats
	// slots, when set, is shared by the process's writers: a writer holds one while it writes
	slots chan struct{}
	in    chan *passRequest
	done  chan struct{}
}

type passRequest struct {
	write  repov2.PassWrite
	result chan passResult
}

type passResult struct {
	written repov2.Written
	err     error
}

// newPassWriterFor is the partition's writer under the partition write path, and nil under any
// other: the loops then write their own passes.
func newPassWriterFor(path repov2.WritePath, repo repov2.Repository, stats *writeStats, slots chan struct{}) *passWriter {
	switch path {
	case repov2.WritePathPartition, "":
		return newPassWriter(repo, stats)
	case repov2.WritePathSlots:
		w := newPassWriter(repo, stats)
		w.slots = slots

		return w
	case repov2.WritePathNamespace, repov2.WritePathSQLGuard:
		return nil
	default:
		return nil
	}
}

func newPassWriter(repo repov2.Repository, stats *writeStats) *passWriter {
	return &passWriter{repo: repo, stats: stats, in: make(chan *passRequest), done: make(chan struct{})}
}

func (w *passWriter) run(ctx context.Context) {
	defer close(w.done)

	var wg sync.WaitGroup

	for range passWriters {
		wg.Go(func() { w.loop(ctx) })
	}

	wg.Wait()
}

// loop is one of the writer's loops: it writes the passes it takes until ctx ends.
func (w *passWriter) loop(ctx context.Context) {
	for {
		var batch []*passRequest

		select {
		case <-ctx.Done():
			return
		case req := <-w.in:
			batch = append(batch, req)
		}

		if w.slots != nil {
			// waiting for a slot is what makes the write larger: the passes that queue meanwhile
			// are drained into it
			select {
			case w.slots <- struct{}{}:
			case <-ctx.Done():
				batch[0].result <- passResult{err: ctx.Err()}
				return
			}
		}

		decisions := batch[0].write.Decisions.Len()

	drain:
		for decisions < maxWriteDecisions {
			select {
			case req := <-w.in:
				batch = append(batch, req)
				decisions += req.write.Decisions.Len()
			default:
				break drain
			}
		}

		writes := make([]repov2.PassWrite, len(batch))

		for i, req := range batch {
			writes[i] = req.write
		}

		start := time.Now()
		written, err := w.repo.Scheduler().WriteDecisionsMany(ctx, writes)
		w.stats.wrote(len(batch), decisions, time.Since(start))

		if w.slots != nil {
			<-w.slots
		}

		for i, req := range batch {
			if err != nil {
				req.result <- passResult{err: err}
			} else {
				req.result <- passResult{written: written[i]}
			}
		}
	}
}

// write queues the pass and waits for what it wrote.
func (w *passWriter) write(ctx context.Context, pw repov2.PassWrite) (repov2.Written, error) {
	req := &passRequest{write: pw, result: make(chan passResult, 1)}

	select {
	case w.in <- req:
	case <-ctx.Done():
		return repov2.Written{}, ctx.Err()
	case <-w.done:
		return repov2.Written{}, errWriterStopped
	}

	// once queued, the pass is written or failed whatever the loop's context: wait for which
	select {
	case r := <-req.result:
		return r.written, r.err
	case <-w.done:
		select {
		case r := <-req.result:
			return r.written, r.err
		default:
			return repov2.Written{}, errWriterStopped
		}
	}
}

// writeStats is what the pool's writers wrote since the last report.
type writeStats struct {
	writes    atomic.Int64
	passes    atomic.Int64
	decisions atomic.Int64
	busy      atomic.Int64
}

// wrote counts one write, a transaction, of passes.
func (s *writeStats) wrote(passes, decisions int, took time.Duration) {
	s.writes.Add(1)
	s.passes.Add(int64(passes))
	s.decisions.Add(int64(decisions))
	s.busy.Add(int64(took))
}
