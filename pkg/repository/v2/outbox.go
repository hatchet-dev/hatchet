package v2

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/trace"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

// subscriptionBuffer is how many published messages a topic holds before it falls back to reading
// the table. A scheduler pass takes about a millisecond, so this covers bursts well past the
// reference load.
const subscriptionBuffer = 8192

// recentIDs is how many handled message ids a consumer remembers, to drop a wake-up that arrives
// after the table read that already handled its message.
const recentIDs = 16384

// Outbox is the v2 engine's private outbox (v2_outbox_message, see sql/schema/v2.sql): a fork of
// the pgoutbox pattern tuned for the hot path.
//
//   - Producers queue their message inserts onto the same pipeline as the event and view writes,
//     so a write to the log and its hand-off cost one round trip. Once the batch has committed
//     they publish the inserted rows on the engine's pub/sub (NATS in production).
//   - That wake-up carries the message, so a live consumer acts without reading the table.
//   - Consumers take no per-topic lease and open no explicit transaction. Exclusivity comes from
//     v2 ownership (a namespace's scheduler owns the partition; a dispatch topic belongs to one
//     process), so a pass is ONE batch: the consumer's writes, an optional fencing check and the
//     claim of what was consumed.
//
// The table is the source of truth and the pub/sub only an accelerator: it is at most once and
// unordered across publishers. A wake-up can be lost (a publisher that died between its commit
// and its publish, a pub/sub outage, a full buffer); the row cannot, short of a server restart
// (the table is unlogged), and every consumer re-reads its topic from the table when it starts,
// after a failed pass and on a timer, and rebuilds when the server it talks to has changed.
type Outbox struct {
	pool    *pgxpool.Pool
	pubsub  msgqueue.PubSub
	queries *sqlcv2.Queries
	l       *zerolog.Logger

	subsMu sync.Mutex
	subs   map[string]*subscription
}

func NewOutbox(pool *pgxpool.Pool, pubsub msgqueue.PubSub, l *zerolog.Logger) *Outbox {
	return &Outbox{
		pool:    pool,
		pubsub:  pubsub,
		queries: sqlcv2.New(),
		l:       l,
		subs:    make(map[string]*subscription),
	}
}

// notification is what a producer publishes for a message it inserted.
type notification struct {
	Topic   string          `json:"topic"`
	ID      int64           `json:"id"`
	Payload json.RawMessage `json:"payload"`
}

// Publications are the messages one pipeline inserts. Usage, around the pipeline's own life:
//
//	pubs := outbox.NewPublications()
//	pubs.AddForEvent(ctx, p, topic, msg, sequence)   // queue inserts, in pipeline order
//	p.Send(...)
//	pubs.Read()                                      // in queue order with the pipeline's other reads
//	p.Close()                                        // the commit
//	pubs.Publish(ctx)                                // only after a successful Close
type Publications struct {
	o     *Outbox
	reads []func() error
	rows  []notification
}

func (o *Outbox) NewPublications() *Publications {
	return &Publications{o: o}
}

func (pubs *Publications) collect(id int64, topic string, payload []byte, err error) error {
	if err != nil {
		return err
	}

	pubs.rows = append(pubs.rows, notification{Topic: topic, ID: id, Payload: payload})

	return nil
}

// AddForEvent queues a message directly behind the event insert it belongs to: its event_id is
// filled in SQL from the sequence's current value, which is that event's id.
func (pubs *Publications) AddForEvent(ctx context.Context, p *Pipeline, topic string, msg any, eventSequence string) error {
	payload, err := json.Marshal(msg)

	if err != nil {
		return fmt.Errorf("could not marshal outbox message for topic %s: %w", topic, err)
	}

	res := pubs.o.queries.InsertOutboxMessage(ctx, p.DB(), []sqlcv2.InsertOutboxMessageParams{{Topic: topic, Payload: payload, EventSequence: eventSequence}})

	pubs.reads = append(pubs.reads, func() (err error) {
		res.QueryRow(func(_ int, row *sqlcv2.InsertOutboxMessageRow, rowErr error) {
			if rowErr != nil {
				err = rowErr
				return
			}

			err = pubs.collect(row.ID, row.Topic, row.Payload, nil)
		})

		return err
	})

	return nil
}

// Add queues a message that refers to no event of the pipeline.
func (pubs *Publications) Add(ctx context.Context, p *Pipeline, topic string, msg any) error {
	payload, err := json.Marshal(msg)

	if err != nil {
		return fmt.Errorf("could not marshal outbox message for topic %s: %w", topic, err)
	}

	res := pubs.o.queries.InsertOutboxMessagePlain(ctx, p.DB(), []sqlcv2.InsertOutboxMessagePlainParams{{Topic: topic, Payload: payload}})

	pubs.reads = append(pubs.reads, func() (err error) {
		res.QueryRow(func(_ int, row *sqlcv2.InsertOutboxMessagePlainRow, rowErr error) {
			if rowErr != nil {
				err = rowErr
				return
			}

			err = pubs.collect(row.ID, row.Topic, row.Payload, nil)
		})

		return err
	})

	return nil
}

// Read reads back the inserted rows. It must be called after the pipeline is sent, in queue order
// with the pipeline's other result reads.
func (pubs *Publications) Read() error {
	for _, read := range pubs.reads {
		if err := read(); err != nil {
			return err
		}
	}

	pubs.reads = nil

	return nil
}

// Publish sends the wake-ups. Call it only once the pipeline has committed. A failed publish is
// logged and otherwise ignored: the row is there and its consumer's next re-read finds it.
func (pubs *Publications) Publish(ctx context.Context) {
	for i := range pubs.rows {
		n := &pubs.rows[i]

		body, err := json.Marshal(n)

		if err != nil {
			pubs.o.l.Error().Err(err).Str("topic", n.Topic).Msg("v2 outbox: could not encode wake-up")
			continue
		}

		err = pubs.o.pubsub.Pub(ctx, msgqueue.V2OutboxTopic(n.Topic), &msgqueue.Message{
			ID:       "v2-outbox",
			Payloads: [][]byte{body},
		})

		if err != nil {
			pubs.o.l.Warn().Err(err).Str("topic", n.Topic).Int64("message_id", n.ID).Msg("v2 outbox: could not publish wake-up; the consumer will find the row on its next re-read")
		}
	}

	pubs.rows = nil
}

// OutboxMessage is one consumed message.
type OutboxMessage struct {
	ID      int64
	Payload []byte
}

// ConsumeResult is what a handler hands back for one batch of messages.
type ConsumeResult struct {
	// Read, if set, runs after the batch is sent and before the consumed messages' delete result
	// is read; it reads the results of the statements the handler queued, in queue order.
	Read func() error
	// Committed, if set, runs once the batch has committed.
	Committed func(ctx context.Context)
	// RolledBack, if set, runs when the batch failed, so in-memory state can be undone.
	RolledBack func()
	// Publications, if set, are messages the handler queued: they are read back after the
	// handler's own reads and published once the batch has committed.
	Publications *Publications
	// Keep lists messages of a DeferDelete pass that the handler will delete itself, in a later
	// batch of its own. They are not delivered again while their rows are still in the table.
	Keep []int64
	// Durable makes this pass wait for its WAL flush even when the consumer commits passes
	// asynchronously: set when the pass wrote something that is not rebuilt from elsewhere.
	Durable bool
}

// ConsumeHandler turns a batch of messages into writes queued on p. The writes, the fencing
// check and the delete of the messages commit together or not at all.
type ConsumeHandler func(ctx context.Context, msgs []OutboxMessage, p *Pipeline) (*ConsumeResult, error)

type ConsumeOpts struct {
	// BatchSize is the most messages handled in one pass.
	BatchSize int32
	// PollInterval is the slow timer on which the topic is re-read from the table whatever the
	// notifications said. It only bounds the damage of a bug in the fast path.
	PollInterval time.Duration
	// Fence, if set, queues a statement that fails the batch when this consumer has lost the
	// right to consume the topic.
	Fence func(ctx context.Context, p *Pipeline)
	// Obsolete, if set, reports that a pass failed because one of its messages can no longer
	// apply. Such a message is dropped instead of being retried forever: a failed pass of several
	// messages is retried one message at a time to find it.
	Obsolete func(err error) bool
	// Tick, if set, runs a pass with no messages this often, for work that is driven by time
	// (the scheduler's acknowledgement timeouts).
	Tick time.Duration
	// Restarted, if set, is called when the server the consumer talks to is not the one it last
	// saw (a restart, a failover): the outbox table is unlogged, so messages may be gone. It is
	// followed at once by a pass with no messages, in which the consumer acts on what it rebuilt.
	Restarted func()
	// DeferDelete is for a consumer whose handler writes nothing (a dispatcher delivering to a
	// worker): a pass makes no round trip, and the handled messages are deleted afterwards, off
	// the delivery path. Such a consumer delivers at least once.
	DeferDelete bool
	// AsyncCommit commits each pass without waiting for its WAL flush. Only for a consumer whose
	// writes are rebuilt from durable state after a server crash: what such a crash can lose is
	// the tail of the WAL, i.e. passes nobody has durably acted on yet.
	AsyncCommit bool
	// SpanName names the per-pass trace span.
	SpanName string
}

// subscription is the notified, not yet handled messages of one topic.
type subscription struct {
	mu     sync.Mutex
	buf    []OutboxMessage
	resync bool
	wake   chan struct{}
}

func (s *subscription) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// push hands a notified message to the topic's consumer. A message announced without its body, or
// one that does not fit the buffer, turns into a re-read of the table.
func (s *subscription) push(msg OutboxMessage) {
	s.mu.Lock()

	if msg.Payload == nil || len(s.buf) >= subscriptionBuffer {
		s.resync = true
	} else {
		s.buf = append(s.buf, msg)
	}

	s.mu.Unlock()
	s.signal()
}

func (s *subscription) markResync() {
	s.mu.Lock()
	s.resync = true
	s.mu.Unlock()
	s.signal()
}

// take returns up to n buffered messages, and whether the table must be read first.
func (s *subscription) take(n int) ([]OutboxMessage, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.resync {
		// whatever is buffered is in the table too
		s.resync = false
		s.buf = s.buf[:0]

		return nil, true
	}

	if len(s.buf) == 0 {
		return nil, false
	}

	if n > len(s.buf) {
		n = len(s.buf)
	}

	msgs := make([]OutboxMessage, n)
	copy(msgs, s.buf)
	s.buf = append(s.buf[:0], s.buf[n:]...)

	return msgs, false
}

// idRing remembers the last ids handled.
type idRing struct {
	set  map[int64]struct{}
	ring []int64
	next int
}

func newIDRing(n int) *idRing {
	return &idRing{set: make(map[int64]struct{}, n), ring: make([]int64, n)}
}

func (r *idRing) has(id int64) bool {
	_, ok := r.set[id]
	return ok
}

func (r *idRing) add(id int64) {
	if r.has(id) {
		return
	}

	if old := r.ring[r.next]; old != 0 {
		delete(r.set, old)
	}

	r.ring[r.next] = id
	r.set[id] = struct{}{}
	r.next = (r.next + 1) % len(r.ring)
}

// Consume drains topic until ctx ends. One topic has one consumer per process.
func (o *Outbox) Consume(ctx context.Context, topic string, opts ConsumeOpts, handler ConsumeHandler) error {
	if opts.BatchSize <= 0 {
		opts.BatchSize = 500
	}

	if opts.PollInterval <= 0 {
		opts.PollInterval = 5 * time.Second
	}

	if opts.SpanName == "" {
		opts.SpanName = "v2-outbox-consume"
	}

	// start from the table: whatever was written before this consumer existed
	sub := &subscription{wake: make(chan struct{}, 1), resync: true}

	o.subsMu.Lock()
	if _, exists := o.subs[topic]; exists {
		o.subsMu.Unlock()
		return fmt.Errorf("topic %s already has a consumer in this process", topic)
	}
	o.subs[topic] = sub
	o.subsMu.Unlock()

	defer func() {
		o.subsMu.Lock()
		delete(o.subs, topic)
		o.subsMu.Unlock()
	}()

	unsubscribe, err := o.pubsub.Sub(msgqueue.V2OutboxTopic(topic), func(msg *msgqueue.Message) error {
		for _, body := range msg.Payloads {
			n := &notification{}

			if err := json.Unmarshal(body, n); err != nil {
				o.l.Error().Err(err).Str("topic", topic).Msg("v2 outbox: dropping malformed wake-up")
				continue
			}

			sub.push(OutboxMessage{ID: n.ID, Payload: n.Payload})
		}

		return nil
	})

	if err != nil {
		return fmt.Errorf("could not subscribe to wake-ups of topic %s: %w", topic, err)
	}

	defer unsubscribe() // nolint:errcheck

	// messages a DeferDelete handler keeps for a later batch of its own: never delivered again
	// while their rows are still there
	held := make(map[int64]struct{})

	var acks chan []int64

	if opts.DeferDelete {
		acks = make(chan []int64, 1024)

		go o.deleteDelivered(ctx, topic, acks)
	}

	recent := newIDRing(recentIDs)

	var epoch time.Time

	// pageAfter is where the current table sweep continues; zero starts a sweep from the head
	var pageAfter int64

	// the poll timer is never pushed back by traffic: a topic that is busy for longer than the
	// interval still re-reads the table, which is what finds a message whose wake-up was lost
	poll := time.NewTimer(opts.PollInterval)
	defer poll.Stop()

	var tick <-chan time.Time

	if opts.Tick > 0 {
		ticker := time.NewTicker(opts.Tick)
		defer ticker.Stop()

		tick = ticker.C
	}

	// run handles one batch (possibly empty) and reports whether to go on without waiting
	run := func(msgs []OutboxMessage) bool {
		if err := o.passOrDrop(ctx, topic, opts, handler, msgs, acks, held); err != nil {
			if ctx.Err() != nil {
				return false
			}

			o.l.Error().Err(err).Str("topic", topic).Msg("v2 outbox: pass failed")

			// the messages are still in the table: read them back after a pause
			sub.markResync()
			sleepCtx(ctx, 200*time.Millisecond)

			return true
		}

		for _, m := range msgs {
			recent.add(m.ID)
		}

		return true
	}

	for ctx.Err() == nil {
		select {
		case <-poll.C:
			poll.Reset(opts.PollInterval)
			sub.markResync()
		default:
		}

		msgs, resync := sub.take(int(opts.BatchSize))

		if resync {
			// every re-read also asks which server this is: the table is unlogged, so a server
			// that restarted or was replaced may have emptied it
			current, err := o.queries.GetServerEpoch(ctx, o.pool)

			if err == nil {
				restarted := !epoch.IsZero() && !current.Time.Equal(epoch)
				epoch = current.Time

				if restarted {
					o.l.Warn().Str("topic", topic).Msg("v2 outbox: the database server restarted or changed; rebuilding")

					if opts.Restarted != nil {
						opts.Restarted()
					}

					if !run(nil) {
						break
					}
				}
			}

			var rows []*sqlcv2.ReadOutboxMessagesRow

			if err == nil {
				rows, err = o.queries.ReadOutboxMessages(ctx, o.pool, sqlcv2.ReadOutboxMessagesParams{Topic: topic, AfterID: pageAfter, BatchSize: opts.BatchSize})
			}

			if err != nil {
				if ctx.Err() != nil {
					break
				}

				o.l.Error().Err(err).Str("topic", topic).Msg("v2 outbox: could not read topic")
				sub.markResync()
				sleepCtx(ctx, time.Second)

				continue
			}

			msgs = make([]OutboxMessage, 0, len(rows))
			present := make(map[int64]struct{}, len(rows))

			for _, row := range rows {
				present[row.ID] = struct{}{}

				if _, kept := held[row.ID]; !kept {
					msgs = append(msgs, OutboxMessage{ID: row.ID, Payload: row.Payload})
				}
			}

			// a kept message whose row is gone has been deleted by its handler: forget it
			if len(rows) < int(opts.BatchSize) {
				for id := range held {
					if _, ok := present[id]; !ok {
						delete(held, id)
					}
				}
			}

			// a full page means there is more behind it: the sweep goes on past this page, so a
			// head full of messages this process holds or has handled cannot hide what follows
			if len(rows) == int(opts.BatchSize) {
				pageAfter = rows[len(rows)-1].ID
				sub.markResync()
			} else {
				pageAfter = 0
			}
		}

		// drop what an earlier pass already handled (a notification overtaken by a table read)
		fresh := msgs[:0]

		for _, m := range msgs {
			if _, kept := held[m.ID]; !kept && !recent.has(m.ID) {
				fresh = append(fresh, m)
			}
		}

		msgs = fresh

		if len(msgs) == 0 {
			if resync {
				// the table had nothing new; look at the buffer again before sleeping
				continue
			}

			select {
			case <-ctx.Done():
			case <-sub.wake:
			case <-tick:
				if !run(nil) {
					return ctx.Err()
				}
			case <-poll.C:
				poll.Reset(opts.PollInterval)
				sub.markResync()
			}

			continue
		}

		if !run(msgs) {
			break
		}
	}

	return ctx.Err()
}

// deleteDelivered removes the messages a DeferDelete consumer has handled, a few at a time.
func (o *Outbox) deleteDelivered(ctx context.Context, topic string, acks <-chan []int64) {
	for {
		var ids []int64

		select {
		case <-ctx.Done():
			return
		case ids = <-acks:
		}

		// take whatever else is ready, so that a burst is one statement
	drain:
		for len(ids) < 1000 {
			select {
			case more := <-acks:
				ids = append(ids, more...)
			default:
				break drain
			}
		}

		// until deleted they stay in the table, skipped as already handled; nothing else deletes
		// them, so the attempt is repeated
		for ctx.Err() == nil {
			err := o.queries.DeleteOutboxMessages(ctx, o.pool, sqlcv2.DeleteOutboxMessagesParams{Topic: topic, Ids: ids})

			if err == nil {
				break
			}

			o.l.Error().Err(err).Str("topic", topic).Msg("v2 outbox: could not delete delivered messages; retrying")
			sleepCtx(ctx, time.Second)
		}
	}
}

// passOrDrop runs a pass and, when it failed because a message is obsolete, finds that message by
// running the batch one message at a time and drops it.
func (o *Outbox) passOrDrop(ctx context.Context, topic string, opts ConsumeOpts, handler ConsumeHandler, msgs []OutboxMessage, acks chan<- []int64, held map[int64]struct{}) error {
	err := o.pass(ctx, topic, opts, handler, msgs, acks, held)

	if err == nil || opts.Obsolete == nil || !opts.Obsolete(err) || len(msgs) == 0 {
		return err
	}

	if len(msgs) > 1 {
		for i := range msgs {
			if err := o.passOrDrop(ctx, topic, opts, handler, msgs[i:i+1], acks, held); err != nil {
				return err
			}
		}

		return nil
	}

	o.l.Warn().Err(err).Str("topic", topic).Int64("message_id", msgs[0].ID).Msg("v2 outbox: dropping obsolete message")

	return o.queries.DeleteOutboxMessage(ctx, o.pool, sqlcv2.DeleteOutboxMessageParams{Topic: topic, ID: msgs[0].ID})
}

func sleepCtx(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// tracedMessage is the one field every outbox message shares.
type tracedMessage struct {
	Trace map[string]string `json:"trace"`
}

// pass handles one batch of messages. msgs is empty for a pass that time or a server restart
// started; such a pass, and any pass whose handler queued nothing, makes no round trip unless
// there are messages to claim.
func (o *Outbox) pass(ctx context.Context, topic string, opts ConsumeOpts, handler ConsumeHandler, msgs []OutboxMessage, acks chan<- []int64, held map[int64]struct{}) error {
	var span trace.Span

	if len(msgs) > 0 {
		// the pass continues the trace of its first message; at the rates where latency is read a
		// pass is one message, so a task's hops line up as one trace
		var first tracedMessage

		_ = json.Unmarshal(msgs[0].Payload, &first)

		if len(first.Trace) > 0 {
			ctx, span = telemetry.NewSpanWithCarrier(ctx, opts.SpanName, first.Trace)
		} else {
			ctx, span = telemetry.NewSpan(ctx, opts.SpanName)
		}

		defer span.End()

		telemetry.WithAttributes(span,
			telemetry.AttributeKV{Key: "v2.outbox.topic", Value: topic},
			telemetry.AttributeKV{Key: "v2.outbox.messages", Value: len(msgs)},
		)
	}

	ids := make([]int64, len(msgs))

	for i, m := range msgs {
		ids[i] = m.ID
	}

	// the handler's statements go onto their own pipeline, so that the batch can be led by what
	// the handler's result calls for
	work := NewPipeline()

	res, err := handler(ctx, msgs, work)

	if err != nil {
		return fmt.Errorf("handler failed: %w", err)
	}

	if res == nil {
		res = &ConsumeResult{}
	}

	claim := len(ids) > 0 && !opts.DeferDelete

	// done is what follows a pass that went through: publish what it inserted, tell the handler,
	// and hand the delivered messages to the deleter, except the ones the handler keeps
	done := func() {
		if res.Publications != nil {
			res.Publications.Publish(ctx)
		}

		if res.Committed != nil {
			res.Committed(ctx)
		}

		if len(ids) == 0 || acks == nil {
			return
		}

		for _, id := range res.Keep {
			held[id] = struct{}{}
		}

		deliver := make([]int64, 0, len(ids))

		for _, id := range ids {
			if _, kept := held[id]; !kept {
				deliver = append(deliver, id)
			}
		}

		if len(deliver) == 0 {
			return
		}

		select {
		case acks <- deliver:
		case <-ctx.Done():
		}
	}

	if work.Len() == 0 && !claim {
		// nothing to write and nothing to claim: the pass is done without a round trip
		done()

		return nil
	}

	p := NewPipeline()

	if opts.AsyncCommit && !res.Durable {
		o.queries.SetSynchronousCommit(ctx, p.DB(), []string{"off"})
	}

	if opts.Fence != nil {
		opts.Fence(ctx, p)
	}

	if claim {
		// claim the messages first: the rest of the batch applies only if every one was still there
		o.queries.ConsumeOutboxMessages(ctx, p.DB(), []sqlcv2.ConsumeOutboxMessagesParams{{Topic: topic, Ids: ids}})
	}

	p.Append(work)

	fail := func(err error) error {
		if res.RolledBack != nil {
			res.RolledBack()
		}

		return err
	}

	if err := p.Send(ctx, o.pool); err != nil {
		return fail(err)
	}

	var readErr error

	if res.Read != nil {
		readErr = res.Read()
	}

	if readErr == nil && res.Publications != nil {
		readErr = res.Publications.Read()
	}

	// Close is the batch's verdict: the implicit transaction committed if and only if it is nil
	if err := p.Close(); err != nil {
		return fail(fmt.Errorf("could not flush batch: %w", err))
	}

	if readErr != nil {
		// The batch committed (the messages are consumed, the writes are in) but its results
		// could not be decoded, so whatever the handler would have done with them is skipped.
		// That is a bug in a query or its reader, never a transient condition; say so loudly
		// rather than pretend the pass rolled back.
		o.l.Error().Err(readErr).Str("topic", topic).Msg("v2 outbox: batch committed but its results could not be read")
	}

	done()

	return nil
}

// NewOutboxWithoutWakeUps is an outbox whose consumers only poll: for tools and tests that write
// through the repository and have no pub/sub.
func NewOutboxWithoutWakeUps(pool *pgxpool.Pool, l *zerolog.Logger) *Outbox {
	return NewOutbox(pool, silentPubSub{}, l)
}

type silentPubSub struct{}

func (silentPubSub) Pub(context.Context, msgqueue.Topic, *msgqueue.Message) error { return nil }

func (silentPubSub) Sub(msgqueue.Topic, msgqueue.MsgHandler) (func() error, error) {
	return func() error { return nil }, nil
}

func (silentPubSub) IsReady() bool { return true }
