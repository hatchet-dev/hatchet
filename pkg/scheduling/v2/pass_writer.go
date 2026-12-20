package v2

import (
	"context"
	"sync"

	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

func newPassWriter(repo repov2.Repository) *passWriter {
	return &passWriter{repo: repo, in: make(chan *passRequest), done: make(chan struct{})}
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

		written, err := w.repo.Scheduler().WriteDecisionsMany(ctx, writes)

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
