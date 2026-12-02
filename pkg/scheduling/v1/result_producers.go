package v1

import (
	"context"
	"sync"
)

// resultProducers counts the scheduling runs that may still commit assignments and send
// their results to the pool's results channel: queuer flushes, optimistic scheduling runs
// and batch scheduler ticks. A run registers with enter before it commits and unregisters with
// leave once its result is sent. drain refuses new runs and waits for the registered ones,
// so the reader of the results channel knows when nothing more can arrive on it.
//
// A nil *resultProducers gates nothing: every run is admitted and drain returns at once.
type resultProducers struct {
	mu       sync.Mutex
	active   int
	draining bool
	drained  chan struct{} // closed once draining and active reaches zero
}

func newResultProducers() *resultProducers {
	return &resultProducers{drained: make(chan struct{})}
}

// enter registers a run that is about to commit. It returns false once drain was called;
// the run must then not commit, so what it would have assigned stays queued for another
// scheduler.
func (r *resultProducers) enter() bool {
	if r == nil {
		return true
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.draining {
		return false
	}

	r.active++

	return true
}

// extend registers one more send on behalf of a run that is already registered, for a
// send the run hands to another goroutine. The caller must hold a registration: it is what
// keeps the drain from completing before the extension is counted, and an extension taken
// after the drain completed would close drained a second time when it leaves.
func (r *resultProducers) extend() {
	if r == nil {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	r.active++
}

// leave unregisters a run (or an extension) once its result is in the results channel.
func (r *resultProducers) leave() {
	if r == nil {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	r.active--

	if r.draining && r.active == 0 {
		close(r.drained)
	}
}

// drain refuses new runs and waits until the registered ones have sent their results, or
// until ctx ends, in which case it returns ctx's error. Nothing is sent to the results
// channel after a drain that returned nil.
func (r *resultProducers) drain(ctx context.Context) error {
	if r == nil {
		return nil
	}

	r.mu.Lock()

	if !r.draining {
		r.draining = true

		if r.active == 0 {
			close(r.drained)
		}
	}

	r.mu.Unlock()

	select {
	case <-r.drained:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
