//go:build !e2e && !load && !rampup && !integration

package repository

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/hatchet-dev/pgoutbox"
	outboxsqlc "github.com/hatchet-dev/pgoutbox/sqlc"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	dto "github.com/prometheus/client_model/go"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/integrations/metrics/prometheus"
)

// fakeOutbox flushes a one-message batch per ProcessMessages call through the registered flusher,
// so every pass runs whichever handler the outbox picks.
type fakeOutbox struct {
	pgoutbox.Outbox

	mu       sync.Mutex
	flushers map[string]pgoutbox.Flusher
	calls    atomic.Int64
	added    map[string][][]byte
}

func (f *fakeOutbox) AddMessages(_ context.Context, _ pgx.Tx, topic string, msgs []pgoutbox.MessageOpts, _ ...pgoutbox.AddOpt) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.added == nil {
		f.added = map[string][][]byte{}
	}

	for _, m := range msgs {
		f.added[topic] = append(f.added[topic], m.Payload)
	}

	return nil
}

type fakeFlushContext struct {
	context.Context
}

func (fakeFlushContext) Tx() pgx.Tx { return nil }

func (f *fakeOutbox) AddFlusher(topic string, flusher pgoutbox.Flusher) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.flushers[topic] = flusher
}

func (f *fakeOutbox) ProcessMessages(ctx context.Context, topic string, _ ...pgoutbox.ProcessOpt) ([]*outboxsqlc.Message, error) {
	f.calls.Add(1)

	f.mu.Lock()
	flusher := f.flushers[topic]
	f.mu.Unlock()

	payload, err := json.Marshal(internalEventOutboxMessage{TenantID: uuid.New()})

	if err != nil {
		return nil, err
	}

	// an empty result ends the pass, so the loop waits for its next poll instead of spinning
	return nil, flusher.Flush(fakeFlushContext{ctx}, []*outboxsqlc.Message{{Payload: payload}})
}

func newTestInternalEventOutbox(writes bool) (*InternalEventOutbox, *fakeOutbox) {
	fake := &fakeOutbox{flushers: map[string]pgoutbox.Flusher{}}
	l := zerolog.Nop()

	o := NewInternalEventOutbox(fake, writes, 5*time.Millisecond, &l)
	o.idleInterval = 5 * time.Millisecond

	return o, fake
}

type countingHandler struct {
	calls atomic.Int64
}

func (h *countingHandler) handle(context.Context, uuid.UUID, []*InternalTaskEvent) error {
	h.calls.Add(1)
	return nil
}

func waitForCalls(t *testing.T, calls *atomic.Int64, after int64) {
	t.Helper()

	require.Eventually(t, func() bool { return calls.Load() > after }, 2*time.Second, time.Millisecond)
}

func TestInternalEventOutboxDrainsUntilTheLastHandlerStops(t *testing.T) {
	for _, writes := range []bool{true, false} {
		o, fake := newTestInternalEventOutbox(writes)
		controller, direct := &countingHandler{}, &countingHandler{}

		stopController := o.Start(controller.handle)
		stopDirect := o.Start(direct.handle)
		waitForCalls(t, &controller.calls, 0)

		// in a process with both, either can stop first and the other's handler takes over
		stopController()
		stopController()
		waitForCalls(t, &direct.calls, 0)

		stopDirect()
		after := fake.calls.Load()
		time.Sleep(30 * time.Millisecond)
		assert.Equal(t, after, fake.calls.Load(), "writes=%t: a loop kept draining after every handler stopped", writes)
	}
}

// blockingHandler holds every batch until released, or until its context is cancelled.
type blockingHandler struct {
	running  chan struct{}
	release  chan struct{}
	finished atomic.Bool
	aborted  atomic.Bool
}

func newBlockingHandler() *blockingHandler {
	return &blockingHandler{running: make(chan struct{}, 100), release: make(chan struct{})}
}

func (h *blockingHandler) handle(ctx context.Context, _ uuid.UUID, _ []*InternalTaskEvent) error {
	h.running <- struct{}{}

	select {
	case <-h.release:
		h.finished.Store(true)
		return nil
	case <-ctx.Done():
		h.aborted.Store(true)
		return ctx.Err()
	}
}

func stopAsync(stop func()) <-chan struct{} {
	done := make(chan struct{})

	go func() {
		stop()
		close(done)
	}()

	return done
}

// A non-last stop returns only once no batch still runs the stopping handler, since its owner then
// tears down what the handler uses.
func TestInternalEventOutboxNonLastStopWaitsForItsBatch(t *testing.T) {
	o, _ := newTestInternalEventOutbox(true)
	first := newBlockingHandler()

	stopFirst := o.Start(first.handle)
	<-first.running

	stopSecond := o.Start((&countingHandler{}).handle)
	defer stopSecond()

	done := stopAsync(stopFirst)

	select {
	case <-done:
		t.Fatal("stop returned while a batch still ran the handler")
	case <-time.After(30 * time.Millisecond):
	}

	close(first.release)
	<-done
	assert.True(t, first.finished.Load())
}

// The last stop lets a running batch finish, since a handler cancelled after committing its matches
// can't redo the signalling that follows.
func TestInternalEventOutboxLastStopLetsTheBatchFinish(t *testing.T) {
	o, _ := newTestInternalEventOutbox(true)
	h := newBlockingHandler()

	stop := o.Start(h.handle)
	<-h.running

	done := stopAsync(stop)

	select {
	case <-done:
		t.Fatal("stop returned while a batch still ran")
	case <-time.After(30 * time.Millisecond):
	}

	close(h.release)
	<-done
	assert.True(t, h.finished.Load())
	assert.False(t, h.aborted.Load())
}

func TestInternalEventOutboxLastStopCancelsABatchPastTheTimeout(t *testing.T) {
	o, _ := newTestInternalEventOutbox(true)
	o.stopTimeout = 20 * time.Millisecond
	h := newBlockingHandler()

	stop := o.Start(h.handle)
	<-h.running

	select {
	case <-stopAsync(stop):
	case <-time.After(2 * time.Second):
		t.Fatal("stop didn't cancel a batch past its timeout")
	}

	assert.True(t, h.aborted.Load())
}

// Close is the backstop for handlers their owner never stopped: it stops the loops regardless, and
// a later Start doesn't bring them back on a closed pool.
func TestInternalEventOutboxCloseStopsLeakedHandlers(t *testing.T) {
	o, fake := newTestInternalEventOutbox(true)
	h := &countingHandler{}

	o.Start(h.handle)
	waitForCalls(t, &h.calls, 0)

	o.Close()
	o.Start(h.handle)

	after := fake.calls.Load()
	time.Sleep(30 * time.Millisecond)
	assert.Equal(t, after, fake.calls.Load())
}

func TestInternalEventOutboxStartRacingTheLastStop(t *testing.T) {
	o, _ := newTestInternalEventOutbox(true)

	var wg sync.WaitGroup

	for range 50 {
		stop := o.Start((&countingHandler{}).handle)

		wg.Add(2)

		go func() {
			defer wg.Done()
			stop()
		}()

		go func() {
			defer wg.Done()
			o.Start((&countingHandler{}).handle)()
		}()
	}

	wg.Wait()
}

func outboxMessage(t *testing.T, id int64, topic string, m internalEventOutboxMessage) *outboxsqlc.Message {
	t.Helper()

	payload, err := json.Marshal(m)
	require.NoError(t, err)

	return &outboxsqlc.Message{ID: id, Topic: topic, Payload: payload, InsertedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true}}
}

func retried(t *testing.T, fake *fakeOutbox) []internalEventOutboxMessage {
	t.Helper()

	res := make([]internalEventOutboxMessage, 0)

	for _, payload := range fake.added[InternalEventRetryTopic(0)] {
		var m internalEventOutboxMessage
		require.NoError(t, json.Unmarshal(payload, &m))
		res = append(res, m)
	}

	return res
}

// flusherWith registers handler and returns the flusher for topic, without loops racing the test.
func flusherWith(t *testing.T, o *InternalEventOutbox, fake *fakeOutbox, topic string, handler InternalEventHandler) pgoutbox.Flusher {
	t.Helper()

	o.Start(handler)()
	o.handlers = []*registeredHandler{{handler: handler}}

	return fake.flushers[topic]
}

// One tenant's failing event must not hold up anything else: the rest of the batch commits, the
// tenant's other messages are run on their own, and only the failing one moves to the retry topic.
func TestInternalEventOutboxRetriesOnlyTheFailingMessage(t *testing.T) {
	o, fake := newTestInternalEventOutbox(true)
	tenant, other := uuid.New(), uuid.New()
	poison := InternalTaskEvent{EventKey: "poison"}
	var handledAlone []string

	flusher := flusherWith(t, o, fake, InternalEventOutboxTopic(0), func(_ context.Context, tenantId uuid.UUID, events []*InternalTaskEvent) error {
		for _, e := range events {
			if e.EventKey == "poison" {
				return errors.New("boom")
			}
		}

		if tenantId == tenant && len(events) == 1 {
			handledAlone = append(handledAlone, events[0].EventKey)
		}

		return nil
	})

	firstAt := time.Now().Add(-time.Hour)
	err := flusher.Flush(fakeFlushContext{context.Background()}, []*outboxsqlc.Message{
		outboxMessage(t, 1, InternalEventOutboxTopic(0), internalEventOutboxMessage{TenantID: tenant, Events: []InternalTaskEvent{poison}, Attempts: 2, FirstAt: firstAt}),
		outboxMessage(t, 2, InternalEventOutboxTopic(0), internalEventOutboxMessage{TenantID: tenant, Events: []InternalTaskEvent{{EventKey: "healthy"}}}),
		outboxMessage(t, 3, InternalEventOutboxTopic(0), internalEventOutboxMessage{TenantID: other, Events: []InternalTaskEvent{{EventKey: "other"}}}),
	})
	require.NoError(t, err)

	assert.Equal(t, []string{"healthy"}, handledAlone)
	assert.Empty(t, fake.added[InternalEventOutboxTopic(0)], "nothing goes back on the live topic")

	r := retried(t, fake)
	require.Len(t, r, 1)
	assert.Equal(t, "poison", r[0].Events[0].EventKey)
	assert.Equal(t, 3, r[0].Attempts)
	assert.True(t, r[0].RetryAt.After(time.Now()))
	assert.True(t, firstAt.Equal(r[0].FirstAt), "a retry keeps the original write time")
}

func TestInternalEventOutboxHoldsBackARetryUntilItIsDue(t *testing.T) {
	o, fake := newTestInternalEventOutbox(true)
	h := &countingHandler{}
	flusher := flusherWith(t, o, fake, InternalEventRetryTopic(0), h.handle)
	waiting := internalEventOutboxMessage{TenantID: uuid.New(), Attempts: 4, RetryAt: time.Now().Add(time.Minute)}

	require.NoError(t, flusher.Flush(fakeFlushContext{context.Background()}, []*outboxsqlc.Message{outboxMessage(t, 1, InternalEventRetryTopic(0), waiting)}))

	assert.Zero(t, h.calls.Load())

	r := retried(t, fake)
	require.Len(t, r, 1)
	assert.Equal(t, 4, r[0].Attempts, "a retry held back isn't an attempt")
}

// A cancelled batch is shutdown, not a failure: it rolls back whole and nothing moves to retries.
func TestInternalEventOutboxCancelledBatchIsNotRetried(t *testing.T) {
	o, fake := newTestInternalEventOutbox(true)
	flusher := flusherWith(t, o, fake, InternalEventOutboxTopic(0), func(ctx context.Context, _ uuid.UUID, _ []*InternalTaskEvent) error { return ctx.Err() })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := flusher.Flush(fakeFlushContext{ctx}, []*outboxsqlc.Message{outboxMessage(t, 1, InternalEventOutboxTopic(0), internalEventOutboxMessage{TenantID: uuid.New()})})

	assert.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, fake.added)
}

func TestInternalEventOutboxMovesUndecodableMessagesToRetries(t *testing.T) {
	o, fake := newTestInternalEventOutbox(true)
	flusher := flusherWith(t, o, fake, InternalEventOutboxTopic(3), (&countingHandler{}).handle)

	require.NoError(t, flusher.Flush(fakeFlushContext{context.Background()}, []*outboxsqlc.Message{{ID: 1, Topic: InternalEventOutboxTopic(3), Payload: []byte("not json")}}))

	assert.Equal(t, [][]byte{[]byte("not json")}, fake.added[InternalEventRetryTopic(3)])
}

func TestInternalEventRetryDelayIsCapped(t *testing.T) {
	assert.Equal(t, 2*time.Second, internalEventRetryDelay(1))
	assert.Equal(t, 32*time.Second, internalEventRetryDelay(5))
	assert.Equal(t, internalEventRetryCap, internalEventRetryDelay(6))
	assert.Equal(t, internalEventRetryCap, internalEventRetryDelay(1000))
}

// Measured against real pgoutbox, which only ever takes a topic's oldest messages: hundreds of events
// that keep failing must not delay a good event behind them on the same shard.
func TestInternalEventOutboxFailingEventsDontDelayTheirShard(t *testing.T) {
	pool, cleanup := setupPostgresWithMigration(t)
	t.Cleanup(func() { cleanup() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	ob, err := pgoutbox.NewOutbox(ctx, pool, pgoutbox.WithAutoMigrate(false))
	require.NoError(t, err)

	l := zerolog.Nop()
	o := NewInternalEventOutbox(ob, true, time.Second, &l)

	bad := uuid.New()
	good := uuid.New()

	for o.shardFor(good) != o.shardFor(bad) {
		good = uuid.New()
	}

	tx, err := pool.Begin(ctx)
	require.NoError(t, err)

	for range 1000 {
		require.NoError(t, o.enqueue(ctx, tx, bad, []InternalTaskEvent{{EventKey: "poison"}}))
	}

	require.NoError(t, tx.Commit(ctx))

	handledGood := make(chan struct{}, 1)

	stop := o.Start(func(_ context.Context, tenantId uuid.UUID, _ []*InternalTaskEvent) error {
		if tenantId == bad {
			return errors.New("boom")
		}

		select {
		case handledGood <- struct{}{}:
		default:
		}

		return nil
	})
	defer stop()

	// wait for the first poll to fail the poison events once and move every one of them to retries
	countMessages := func(topic string) int {
		var n int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM outbox.messages WHERE topic = $1`, topic).Scan(&n))
		return n
	}

	shard := o.shardFor(bad)
	require.Eventually(t, func() bool {
		return countMessages(InternalEventOutboxTopic(shard)) == 0 && countMessages(InternalEventRetryTopic(shard)) == 1000
	}, 30*time.Second, 50*time.Millisecond)

	tx, err = pool.Begin(ctx)
	require.NoError(t, err)
	require.NoError(t, o.enqueue(ctx, tx, good, []InternalTaskEvent{{EventKey: "good"}}))
	require.NoError(t, tx.Commit(ctx))

	written := time.Now()
	o.Kick(good)

	select {
	case <-handledGood:
		assert.Less(t, time.Since(written), 500*time.Millisecond)
	case <-time.After(5 * time.Second):
		t.Fatal("a good event waited behind failing ones on its shard")
	}
}

// A handler that hangs holds its topic's lock for every engine, so a call is bounded and then retried.
func TestInternalEventOutboxRetriesAHangingHandler(t *testing.T) {
	o, fake := newTestInternalEventOutbox(true)
	o.handlerTimeout = 20 * time.Millisecond

	flusher := flusherWith(t, o, fake, InternalEventOutboxTopic(0), func(ctx context.Context, _ uuid.UUID, _ []*InternalTaskEvent) error {
		<-ctx.Done()
		return ctx.Err()
	})

	require.NoError(t, flusher.Flush(fakeFlushContext{context.Background()}, []*outboxsqlc.Message{outboxMessage(t, 1, InternalEventOutboxTopic(0), internalEventOutboxMessage{TenantID: uuid.New()})}))

	assert.Len(t, retried(t, fake), 1)
}

// A tenant-wide failure would otherwise cost one call per message under the topic lock.
func TestInternalEventOutboxCapsOneByOneReruns(t *testing.T) {
	o, fake := newTestInternalEventOutbox(true)
	tenant := uuid.New()
	var calls atomic.Int64

	flusher := flusherWith(t, o, fake, InternalEventOutboxTopic(0), func(context.Context, uuid.UUID, []*InternalTaskEvent) error {
		calls.Add(1)
		return errors.New("tenant is broken")
	})

	msgs := make([]*outboxsqlc.Message, 0, 10)

	for i := range 10 {
		msgs = append(msgs, outboxMessage(t, int64(i), InternalEventOutboxTopic(0), internalEventOutboxMessage{TenantID: tenant}))
	}

	require.NoError(t, flusher.Flush(fakeFlushContext{context.Background()}, msgs))

	assert.Equal(t, int64(1+maxIndividualReruns), calls.Load())
	assert.Len(t, retried(t, fake), 10)
}

// Processes that never open the outbox (the API, admin commands) must not build its pool, and must keep
// sending internal events over the task queue even with writes on.
func TestLazyInternalEventOutboxBuildsOnlyWhenOpened(t *testing.T) {
	var opened, closed atomic.Int64
	l := zerolog.Nop()

	o := NewLazyInternalEventOutbox(func() (*InternalEventOutboxBackend, error) {
		opened.Add(1)
		return &InternalEventOutboxBackend{Outbox: &fakeOutbox{flushers: map[string]pgoutbox.Flusher{}}, Close: func() { closed.Add(1) }}, nil
	}, true, time.Second, &l)

	assert.False(t, o.writesEnabled(), "writes before the outbox is opened")

	require.NoError(t, o.Open())
	require.NoError(t, o.Open())
	assert.Equal(t, int64(1), opened.Load())
	assert.True(t, o.writesEnabled())

	o.Close()
	assert.Equal(t, int64(1), closed.Load())
	assert.ErrorIs(t, o.Open(), errInternalEventOutboxClosed)
}

func newPostgresInternalEventOutbox(t *testing.T) (*InternalEventOutbox, *pgxpool.Pool) {
	t.Helper()

	pool, cleanup := setupPostgresWithMigration(t)
	t.Cleanup(func() { cleanup() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	ob, err := pgoutbox.NewOutbox(ctx, pool, pgoutbox.WithAutoMigrate(false))
	require.NoError(t, err)

	l := zerolog.Nop()
	o := NewLazyInternalEventOutbox(func() (*InternalEventOutboxBackend, error) {
		return &InternalEventOutboxBackend{Outbox: ob, Pool: pool}, nil
	}, true, time.Second, &l)
	require.NoError(t, o.Open())

	return o, pool
}

func addRetry(t *testing.T, o *InternalEventOutbox, pool *pgxpool.Pool, topic string, retryAt time.Time) {
	t.Helper()

	payload, err := json.Marshal(internalEventOutboxMessage{TenantID: uuid.New(), Attempts: 1, RetryAt: retryAt, FirstAt: time.Now()})
	require.NoError(t, err)

	tx, err := pool.Begin(context.Background())
	require.NoError(t, err)
	require.NoError(t, o.outbox.AddMessages(context.Background(), tx, topic, []pgoutbox.MessageOpts{{Payload: payload}}))
	require.NoError(t, tx.Commit(context.Background()))
}

// A retry topic whose messages are all backing off is left alone: processing it would only delete and
// re-insert every message, every tick, on every engine.
func TestInternalEventRetriesAreOnlyProcessedWhenDue(t *testing.T) {
	o, pool := newPostgresInternalEventOutbox(t)
	ctx := context.Background()
	topic := InternalEventRetryTopic(0)

	pending, due := o.retriesDue(ctx, topic)
	assert.False(t, pending)
	assert.False(t, due)

	addRetry(t, o, pool, topic, time.Now().Add(time.Hour))

	pending, due = o.retriesDue(ctx, topic)
	assert.True(t, pending)
	assert.False(t, due)

	var idBefore int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM outbox.messages WHERE topic = $1`, topic).Scan(&idBefore))

	o.retryInterval = 10 * time.Millisecond
	stop := o.Start(func(context.Context, uuid.UUID, []*InternalTaskEvent) error { return nil })
	time.Sleep(200 * time.Millisecond)
	stop()

	var idAfter int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM outbox.messages WHERE topic = $1`, topic).Scan(&idAfter))
	assert.Equal(t, idBefore, idAfter, "a message that isn't due was rewritten")

	addRetry(t, o, pool, topic, time.Now().Add(-time.Second))

	pending, due = o.retriesDue(ctx, topic)
	assert.True(t, pending)
	assert.True(t, due)
}

func TestInternalEventOutboxReportsDepth(t *testing.T) {
	o, pool := newPostgresInternalEventOutbox(t)
	topic := InternalEventRetryTopic(1)

	addRetry(t, o, pool, topic, time.Now().Add(time.Hour))
	addRetry(t, o, pool, topic, time.Now().Add(time.Hour))

	o.measureDepth(context.Background(), []string{topic, InternalEventOutboxTopic(1)})

	assert.Equal(t, 2.0, gaugeValue(t, prometheus.InternalEventOutboxPending.WithLabelValues(topic)))
	assert.Greater(t, gaugeValue(t, prometheus.InternalEventOutboxOldest.WithLabelValues(topic)), 0.0)
	assert.Equal(t, 0.0, gaugeValue(t, prometheus.InternalEventOutboxPending.WithLabelValues(InternalEventOutboxTopic(1))))
	assert.Equal(t, 0.0, gaugeValue(t, prometheus.InternalEventOutboxOldest.WithLabelValues(InternalEventOutboxTopic(1))))
}

func gaugeValue(t *testing.T, g interface{ Write(*dto.Metric) error }) float64 {
	t.Helper()

	var m dto.Metric
	require.NoError(t, g.Write(&m))

	return m.GetGauge().GetValue()
}

// An event failing for longer than parkAfter stops costing a call every minute: it moves to the parked
// topic, which nothing drains, instead of back to retries.
func TestInternalEventOutboxParksEventsThatKeepFailing(t *testing.T) {
	o, fake := newTestInternalEventOutbox(true)

	flusher := flusherWith(t, o, fake, InternalEventRetryTopic(0), func(context.Context, uuid.UUID, []*InternalTaskEvent) error {
		return errors.New("still broken")
	})

	recent := internalEventOutboxMessage{TenantID: uuid.New(), Attempts: 3, FailedAt: time.Now().Add(-time.Hour)}
	old := internalEventOutboxMessage{TenantID: uuid.New(), Attempts: 900, FailedAt: time.Now().Add(-o.parkAfter - time.Minute)}

	require.NoError(t, flusher.Flush(fakeFlushContext{context.Background()}, []*outboxsqlc.Message{
		outboxMessage(t, 1, InternalEventRetryTopic(0), recent),
		outboxMessage(t, 2, InternalEventRetryTopic(0), old),
	}))

	retries := retried(t, fake)
	require.Len(t, retries, 1)
	assert.Equal(t, recent.TenantID, retries[0].TenantID)

	require.Len(t, fake.added[InternalEventParkedTopic(0)], 1)

	var parked internalEventOutboxMessage
	require.NoError(t, json.Unmarshal(fake.added[InternalEventParkedTopic(0)][0], &parked))
	assert.Equal(t, old.TenantID, parked.TenantID)
}

// A gRPC pod's handler drains only with a free direct-write slot, and gives the slot back after each
// batch; a process that also runs a task controller drains with the controller's handler instead.
func TestInternalEventOutboxDrainsOnlyWithASlot(t *testing.T) {
	o, fake := newTestInternalEventOutbox(false)

	var free atomic.Bool
	var held, handled atomic.Int64

	stop := o.Start(func(context.Context, uuid.UUID, []*InternalTaskEvent) error {
		handled.Add(1)
		return nil
	}, WithDrainSlot(
		func() bool {
			if !free.Load() {
				return false
			}

			held.Add(1)

			return true
		},
		func() { held.Add(-1) },
	))
	defer stop()

	time.Sleep(50 * time.Millisecond)
	assert.Zero(t, fake.calls.Load(), "drained without a slot")

	free.Store(true)
	require.Eventually(t, func() bool { return handled.Load() > 0 }, 5*time.Second, 5*time.Millisecond)

	free.Store(false)
	require.Eventually(t, func() bool { return held.Load() == 0 }, 5*time.Second, 5*time.Millisecond, "a slot was never released")

	var controllerHandled atomic.Int64
	stopController := o.Start(func(context.Context, uuid.UUID, []*InternalTaskEvent) error {
		controllerHandled.Add(1)
		return nil
	})
	defer stopController()

	require.Eventually(t, func() bool { return controllerHandled.Load() > 0 }, 5*time.Second, 5*time.Millisecond)
}

// An undecodable message carries no retry_at, so it waits undecodableGap since its last move instead of
// being rewritten on every tick.
func TestUndecodableRetriesWaitBeforeTheyAreDue(t *testing.T) {
	o, pool := newPostgresInternalEventOutbox(t)
	ctx := context.Background()
	topic := InternalEventRetryTopic(2)

	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	require.NoError(t, o.outbox.AddMessages(ctx, tx, topic, []pgoutbox.MessageOpts{{Payload: []byte(`"from a newer engine"`)}}))
	require.NoError(t, tx.Commit(ctx))

	pending, due := o.retriesDue(ctx, topic)
	assert.True(t, pending)
	assert.False(t, due)

	o.undecodableGap = 0

	_, due = o.retriesDue(ctx, topic)
	assert.True(t, due)
}

// Past the rerun cap, a tenant's remaining messages are retried without being run on their own, so they
// haven't shown they fail and must not be parked, however long ago they were written.
func TestInternalEventOutboxParksOnlyMessagesThatFailedOnTheirOwn(t *testing.T) {
	o, fake := newTestInternalEventOutbox(true)
	tenant := uuid.New()

	flusher := flusherWith(t, o, fake, InternalEventRetryTopic(0), func(context.Context, uuid.UUID, []*InternalTaskEvent) error {
		return errors.New("tenant is broken")
	})

	longAgo := time.Now().Add(-o.parkAfter - time.Hour)
	msgs := make([]*outboxsqlc.Message, 0, maxIndividualReruns+2)

	for i := range maxIndividualReruns + 2 {
		msgs = append(msgs, outboxMessage(t, int64(i), InternalEventRetryTopic(0), internalEventOutboxMessage{TenantID: tenant, FirstAt: longAgo, FailedAt: longAgo}))
	}

	require.NoError(t, flusher.Flush(fakeFlushContext{context.Background()}, msgs))

	assert.Len(t, fake.added[InternalEventParkedTopic(0)], maxIndividualReruns)
	assert.Len(t, retried(t, fake), 2)
}

// An event that waited longer than parkAfter before it was first processed, during an outage for
// instance, starts counting toward parking only from its first failure.
func TestInternalEventOutboxCountsParkingFromTheFirstFailure(t *testing.T) {
	o, fake := newTestInternalEventOutbox(true)

	flusher := flusherWith(t, o, fake, InternalEventOutboxTopic(0), func(context.Context, uuid.UUID, []*InternalTaskEvent) error {
		return errors.New("broken")
	})

	msg := outboxMessage(t, 1, InternalEventOutboxTopic(0), internalEventOutboxMessage{TenantID: uuid.New()})
	msg.InsertedAt.Time = time.Now().Add(-o.parkAfter - time.Hour)

	require.NoError(t, flusher.Flush(fakeFlushContext{context.Background()}, []*outboxsqlc.Message{msg}))

	assert.Empty(t, fake.added[InternalEventParkedTopic(0)])

	retries := retried(t, fake)
	require.Len(t, retries, 1)
	assert.WithinDuration(t, time.Now(), retries[0].FailedAt, time.Minute)
	assert.WithinDuration(t, msg.InsertedAt.Time, retries[0].FirstAt, time.Second)
}
