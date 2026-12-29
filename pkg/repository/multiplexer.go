package repository

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgxlisten"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/pkg/logger"
)

// multiplexChannel is a single channel used for all multiplexed messages.
const multiplexChannel = "hatchet_listener"

// multiplexedListener listens for messages on a single Postgres channel and
// dispatches them to the appropriate handlers based on the queue name.
type multiplexedListener struct {
	isListening   bool
	isListeningMu sync.Mutex

	pool *pgxpool.Pool

	l *zerolog.Logger

	subscribers   map[string][]*subscriber
	subscribersMu sync.RWMutex

	listenerCtx context.Context
	cancel      context.CancelFunc
}

func newMultiplexedListener(l *zerolog.Logger, pool *pgxpool.Pool) *multiplexedListener {
	listenerCtx, cancel := context.WithCancel(context.Background())

	return &multiplexedListener{
		pool:        pool,
		subscribers: make(map[string][]*subscriber),
		cancel:      cancel,
		listenerCtx: listenerCtx,
		l:           l,
	}
}

func (m *multiplexedListener) startListening() {
	m.isListeningMu.Lock()
	defer m.isListeningMu.Unlock()

	if m.isListening {
		return
	}

	// listen for multiplexed messages
	listener := &pgxlisten.Listener{
		Connect: func(ctx context.Context) (*pgx.Conn, error) {
			// Acquire a new connection each time
			poolConn, err := m.pool.Acquire(ctx)
			if err != nil {
				return nil, err
			}
			// Hijack removes the connection from the pool's accounting: pgxlisten
			// owns it and closes it when the listener exits, so the pool can be
			// closed cleanly and slots aren't leaked across listener reconnects.
			return poolConn.Hijack(), nil
		},
		LogError: func(innerCtx context.Context, err error) {
			logger.ShutdownAware(m.listenerCtx, m.l, err, zerolog.WarnLevel).Err(err).Msg("error in listener")
		},
		ReconnectDelay: 10 * time.Second,
	}

	var handler pgxlisten.HandlerFunc = func(ctx context.Context, notification *pgconn.Notification, conn *pgx.Conn) error {
		// unmarshal the payload
		if notification.Payload == "" {
			return nil
		}

		pubSubMsg := &PubSubMessage{}

		err := json.Unmarshal([]byte(notification.Payload), pubSubMsg)

		if err != nil {
			m.l.Error().Err(err).Msg("error unmarshalling notification payload")
			return err
		}

		m.publishToSubscribers(pubSubMsg)

		return nil
	}

	listener.Handle(multiplexChannel, handler)

	go func() {
		err := listener.Listen(m.listenerCtx)

		if err != nil {
			m.isListeningMu.Lock()
			m.isListening = false
			m.isListeningMu.Unlock()

			logger.ShutdownAware(m.listenerCtx, m.l, err, zerolog.ErrorLevel).Err(err).Msg("error listening for multiplexed messages")
			return
		}
	}()

	m.isListening = true
}

// subscriber is a listen call's handler. An inline one runs on the listener's goroutine, in
// order; any other runs in a goroutine of its own. Neither waits in a buffer, so a burst that
// outruns its handler is never dropped.
type subscriber struct {
	ctx    context.Context
	f      func(ctx context.Context, notification *PubSubMessage) error
	inline bool
}

func (m *multiplexedListener) publishToSubscribers(msg *PubSubMessage) {
	m.subscribersMu.RLock()
	subscribers := slices.Clone(m.subscribers[msg.QueueName])
	m.subscribersMu.RUnlock()

	// called unlocked: a handler may wait on a lock whose holder is subscribing
	for _, s := range subscribers {
		if s.inline {
			m.handle(s, msg)
		} else {
			go m.handle(s, msg)
		}
	}
}

func (m *multiplexedListener) handle(s *subscriber, msg *PubSubMessage) {
	if err := s.f(s.ctx, msg); err != nil {
		m.l.Error().Err(err).Msg("error processing notification")
	}
}

func (m *multiplexedListener) subscribe(queueName string, s *subscriber) {
	m.subscribersMu.Lock()
	defer m.subscribersMu.Unlock()

	m.subscribers[queueName] = append(m.subscribers[queueName], s)
}

func (m *multiplexedListener) unsubscribe(queueName string, s *subscriber) {
	m.subscribersMu.Lock()
	defer m.subscribersMu.Unlock()

	m.subscribers[queueName] = slices.DeleteFunc(m.subscribers[queueName], func(other *subscriber) bool { return other == s })

	if len(m.subscribers[queueName]) == 0 {
		delete(m.subscribers, queueName)
	}
}

// NOTE: name is the target channel, not the global multiplex channel
func (m *multiplexedListener) listen(ctx context.Context, name string, f func(ctx context.Context, notification *PubSubMessage) error) error {
	return m.subscribeUntilDone(ctx, name, &subscriber{ctx: ctx, f: f})
}

// listenInline is listen with the handler called on the listener's goroutine, in order. A slow
// handler holds up every channel's notifications, which wait in Postgres meanwhile.
func (m *multiplexedListener) listenInline(ctx context.Context, name string, f func(ctx context.Context, notification *PubSubMessage) error) error {
	return m.subscribeUntilDone(ctx, name, &subscriber{ctx: ctx, f: f, inline: true})
}

func (m *multiplexedListener) subscribeUntilDone(ctx context.Context, name string, s *subscriber) error {
	m.startListening()

	m.subscribe(name, s)
	defer m.unsubscribe(name, s)

	<-ctx.Done()

	return ctx.Err()
}

// wrapMessage wraps a payload in a PubSubMessage and marshals it.
// Returns the marshaled bytes or an error.
func (m *multiplexedListener) wrapMessage(name string, payload string) ([]byte, error) {
	var jsonPayload json.RawMessage

	// Handle empty payload - use null as valid JSON
	if payload == "" {
		jsonPayload = json.RawMessage("null")
	} else {
		jsonPayload = json.RawMessage(payload)
	}

	pubSubMsg := &PubSubMessage{
		QueueName: name,
		Payload:   jsonPayload,
	}

	return json.Marshal(pubSubMsg)
}

// notify sends a notification through the Postgres channel.
// wrappedPayload should be the already-marshaled PubSubMessage.
func (m *multiplexedListener) notify(ctx context.Context, wrappedPayload []byte) error {
	_, err := m.pool.Exec(ctx, "select pg_notify($1,$2)", multiplexChannel, string(wrappedPayload))
	return err
}
