package v2

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// stalledRepo writes every pass at once, except one whose write waits until release is closed.
type stalledRepo struct {
	repov2.Repository
	sched *stalledScheduler
}

func (r *stalledRepo) Scheduler() repov2.SchedulerRepository { return r.sched }

type stalledScheduler struct {
	repov2.SchedulerRepository
	stalled repov2.PassWrite
	// entered is closed once the stalled pass's write has begun, release lets it finish
	entered chan struct{}
	release chan struct{}
}

func (s *stalledScheduler) WriteDecisionsMany(ctx context.Context, writes []repov2.PassWrite) ([]repov2.Written, error) {
	for _, w := range writes {
		if w.Pass.Namespace == s.stalled.Pass.Namespace {
			close(s.entered)
			<-s.release
		}
	}

	return make([]repov2.Written, len(writes)), nil
}

func TestStalledWriteHoldsUpOnlyItsOwnPasses(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	stalled := repov2.PassWrite{Pass: repov2.PassContext{Namespace: repov2.Namespace{Namespace: "stalled"}}}
	sched := &stalledScheduler{stalled: stalled, entered: make(chan struct{}), release: make(chan struct{})}

	w := newPassWriter(&stalledRepo{sched: sched}, &writeStats{})
	go w.run(ctx)

	stalledDone := make(chan error, 1)

	go func() {
		_, err := w.write(ctx, stalled)
		stalledDone <- err
	}()

	// a pass queued while the stalled write drains its queue is in that write: wait until it has
	// left the queue for the database
	<-sched.entered

	// every other namespace's pass is written while the stalled one waits on the database
	for i := range 3 * passWriters {
		other := repov2.PassWrite{Pass: repov2.PassContext{Namespace: repov2.Namespace{Namespace: "other"}}}
		_, err := w.write(ctx, other)
		require.NoError(t, err, "pass %d", i)
	}

	select {
	case <-stalledDone:
		t.Fatal("the stalled pass was written before its write was released")
	default:
	}

	close(sched.release)
	require.NoError(t, <-stalledDone)
}
