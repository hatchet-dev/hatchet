package client

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventcontracts "github.com/hatchet-dev/hatchet/internal/services/ingestor/contracts"
)

type fakeLogEvents struct {
	eventcontracts.EventsServiceClient

	mu      sync.Mutex
	bulkErr error
	batches [][]string
	puts    []string

	// entered receives once the first BulkPutLog call starts; release lets it return
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newFakeLogEvents() *fakeLogEvents {
	return &fakeLogEvents{entered: make(chan struct{}), release: make(chan struct{})}
}

func (f *fakeLogEvents) BulkPutLog(_ context.Context, in *eventcontracts.BulkPutLogRequest, _ ...grpc.CallOption) (*eventcontracts.BulkPutLogResponse, error) {
	f.once.Do(func() {
		close(f.entered)
		<-f.release
	})

	f.mu.Lock()
	defer f.mu.Unlock()

	if f.bulkErr != nil {
		return nil, f.bulkErr
	}

	batch := make([]string, len(in.Logs))
	for i, line := range in.Logs {
		batch[i] = line.Message
	}

	f.batches = append(f.batches, batch)

	return &eventcontracts.BulkPutLogResponse{}, nil
}

func (f *fakeLogEvents) PutLog(_ context.Context, in *eventcontracts.PutLogRequest, _ ...grpc.CallOption) (*eventcontracts.PutLogResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.puts = append(f.puts, in.Message)

	return &eventcontracts.PutLogResponse{}, nil
}

func (f *fakeLogEvents) batchSizes() []int {
	f.mu.Lock()
	defer f.mu.Unlock()

	sizes := make([]int, len(f.batches))
	for i, batch := range f.batches {
		sizes[i] = len(batch)
	}

	return sizes
}

func newTestLogClient(fake *fakeLogEvents) *eventClientImpl {
	l := zerolog.Nop()

	return newEventClient(fake, &sharedClientOpts{l: &l, ctxLoader: newContextLoader("token", nil)})
}

func queueLines(c *eventClientImpl, messages ...string) {
	for _, msg := range messages {
		c.QueueLog("task-run", msg, nil, nil, timestamppb.Now())
	}
}

func numbered(prefix string, n int) []string {
	res := make([]string, n)
	for i := range res {
		res[i] = fmt.Sprintf("%s-%d", prefix, i)
	}
	return res
}

func flush(t *testing.T, c *eventClientImpl) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	require.NoError(t, c.flushLogs(ctx))
}

// Lines queued while a batch is in flight go out together, at most maxLogBatchLines per request.
func TestQueueLogCoalescesLinesQueuedDuringASend(t *testing.T) {
	fake := newFakeLogEvents()
	c := newTestLogClient(fake)

	queueLines(c, "first")
	<-fake.entered

	queueLines(c, numbered("queued", 250)...)
	close(fake.release)

	flush(t, c)

	assert.Equal(t, []int{1, 100, 100, 50}, fake.batchSizes())

	fake.mu.Lock()
	defer fake.mu.Unlock()

	var sent []string
	for _, batch := range fake.batches {
		sent = append(sent, batch...)
	}

	assert.Equal(t, append([]string{"first"}, numbered("queued", 250)...), sent, "lines keep their order")
}

func TestQueueLogKeepsBatchesWithinTheByteBudget(t *testing.T) {
	fake := newFakeLogEvents()
	c := newTestLogClient(fake)

	queueLines(c, "first")
	<-fake.entered

	third := strings.Repeat("x", maxLogBatchBytes/3)
	oversized := strings.Repeat("y", maxLogBatchBytes+1)

	queueLines(c, third, third, third, oversized, "small")
	close(fake.release)

	flush(t, c)

	assert.Equal(t, []int{1, 2, 1, 1, 1}, fake.batchSizes(), "two thirds fit a batch, an oversized line goes alone")
}

func TestQueueLogDropsLinesOnceTheQueueIsFull(t *testing.T) {
	fake := newFakeLogEvents()
	c := newTestLogClient(fake)

	queueLines(c, "in flight")
	<-fake.entered

	queueLines(c, numbered("queued", maxQueuedLogs+5)...)
	close(fake.release)

	flush(t, c)

	total := 0
	for _, size := range fake.batchSizes() {
		total += size
	}

	assert.Equal(t, 1+maxQueuedLogs, total)
}

func TestQueueLogFallsBackToPutLogOnceBulkIsUnimplemented(t *testing.T) {
	fake := newFakeLogEvents()
	fake.bulkErr = status.Error(codes.Unimplemented, "unknown method BulkPutLog")
	close(fake.release)

	c := newTestLogClient(fake)

	queueLines(c, "a", "b")
	flush(t, c)

	queueLines(c, "c")
	flush(t, c)

	fake.mu.Lock()
	defer fake.mu.Unlock()

	assert.Equal(t, []string{"a", "b", "c"}, fake.puts)
	assert.True(t, c.bulkPutLogUnsupported.Load())
}

func TestQueueLogDoesNotFallBackOnOtherErrors(t *testing.T) {
	fake := newFakeLogEvents()
	fake.bulkErr = status.Error(codes.Unavailable, "engine restarting")
	close(fake.release)

	c := newTestLogClient(fake)

	queueLines(c, "a")
	flush(t, c)

	fake.mu.Lock()
	defer fake.mu.Unlock()

	assert.Empty(t, fake.puts)
	assert.False(t, c.bulkPutLogUnsupported.Load())
}

func TestFlushLogsGivesUpWhenTheContextEnds(t *testing.T) {
	fake := newFakeLogEvents()
	c := newTestLogClient(fake)

	queueLines(c, "stuck")
	<-fake.entered

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	assert.ErrorIs(t, c.flushLogs(ctx), context.Canceled)

	close(fake.release)
	flush(t, c)
}
