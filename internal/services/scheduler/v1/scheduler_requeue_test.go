package scheduler

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/golang-lru/v2/expirable"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	v1 "github.com/hatchet-dev/hatchet/pkg/scheduling/v1"
)

// blockingMessageQueue accepts SendMessage and never returns, matching a Postgres
// message queue that cannot keep up with publishes.
type blockingMessageQueue struct {
	msgqueue.MessageQueue
	started chan struct{}
	once    sync.Once
}

func (b *blockingMessageQueue) SendMessage(context.Context, msgqueue.Queue, *msgqueue.Message) error {
	b.once.Do(func() { close(b.started) })
	select {}
}

func (b *blockingMessageQueue) IsReady() bool { return true }

// TestScheduleStepRunsDoesNotBlockWhenNoWorkerEventsCannotFlush reproduces the
// scheduler OOM: every worker slot is full, so each queue result is unassigned,
// and the Postgres publish path does not accept more monitoring events. Those
// REQUEUED_NO_WORKER publishes must not park a goroutine per queue result.
func TestScheduleStepRunsDoesNotBlockWhenNoWorkerEventsCannotFlush(t *testing.T) {
	mq := &blockingMessageQueue{started: make(chan struct{})}
	l := zerolog.Nop()
	s := &Scheduler{
		l:                      &l,
		pubBuffer:              msgqueue.NewMQPubBuffer(mq),
		tasksWithNoWorkerCache: expirable.NewLRU[string, struct{}](10000, nil, 5*time.Minute),
	}
	t.Cleanup(s.pubBuffer.Stop)

	tenantId := uuid.New()
	results := &v1.QueueResults{
		TenantId:   tenantId,
		Unassigned: make([]*sqlcv1.V1QueueItem, 0, 64),
	}
	for i := 0; i < 64; i++ {
		results.Unassigned = append(results.Unassigned, &sqlcv1.V1QueueItem{
			TenantID:       tenantId,
			TaskID:         int64(i + 1),
			ExternalID:     uuid.New(),
			RetryCount:     0,
			TaskInsertedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true},
		})
	}

	before := runtime.NumGoroutine()

	const callers = 40
	var wg sync.WaitGroup
	wg.Add(callers)
	for i := 0; i < callers; i++ {
		go func() {
			defer wg.Done()
			_ = s.scheduleStepRuns(context.Background(), tenantId, results)
		}()
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("scheduleStepRuns blocked in the monitoring publish: goroutines %d -> %d", before, runtime.NumGoroutine())
	}

	// Allow the pub-buffer flusher and evictor, but not one stuck goroutine per caller.
	growth := runtime.NumGoroutine() - before
	require.LessOrEqual(t, growth, 15, "goroutines grew by %d (before %d, after %d)", growth, before, runtime.NumGoroutine())
}

func TestProcessQueueResultsBoundsInFlightHandlers(t *testing.T) {
	const limit = 4
	const total = 20

	var maxInFlight atomic.Int32
	var inFlight atomic.Int32
	started := make(chan struct{}, total)
	release := make(chan struct{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	results := make(chan *v1.QueueResults, total)
	tenantId := uuid.New()
	for i := 0; i < total; i++ {
		results <- &v1.QueueResults{TenantId: tenantId}
	}

	done := make(chan struct{})
	go func() {
		processQueueResults(ctx, results, limit, func(*v1.QueueResults) {
			n := inFlight.Add(1)
			for {
				old := maxInFlight.Load()
				if n <= old || maxInFlight.CompareAndSwap(old, n) {
					break
				}
			}

			started <- struct{}{}
			<-release
			inFlight.Add(-1)
		})
		close(done)
	}()

	for i := 0; i < limit; i++ {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for the first handlers to start")
		}
	}

	time.Sleep(50 * time.Millisecond)
	require.LessOrEqual(t, int(maxInFlight.Load()), limit)

	close(release)

	timeout := time.After(2 * time.Second)
	for i := limit; i < total; i++ {
		select {
		case <-started:
		case <-timeout:
			t.Fatal("timed out waiting for the remaining handlers to start")
		}
	}

	require.Equal(t, int32(limit), maxInFlight.Load())

	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("processQueueResults did not return after cancel")
	}
}
