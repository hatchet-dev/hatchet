package rabbitmq

import (
	"context"
	"net/url"
	"sync"
	"time"

	"github.com/hatchet-dev/hatchet/internal/queueutils"

	"github.com/Masterminds/semver/v3"
	"github.com/jackc/puddle/v2"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

const (
	channelPoolQueueDurable = "durable"
	channelPoolQueuePubSub  = "pubsub"
	channelPoolRolePub      = "pub"
	channelPoolRoleSub      = "sub"

	channelPoolAcquiredMetric = "hatchet.msgqueue.rabbitmq.channel_pool.acquired"
	channelPoolMaxMetric      = "hatchet.msgqueue.rabbitmq.channel_pool.max"
)

type channelPool struct {
	*puddle.Pool[*amqp.Channel]

	l *zerolog.Logger

	url string

	conn   *amqp.Connection
	connMu sync.Mutex

	metricReg metric.Registration
}

// redactURL masks the password in a connection URL (as url.URL.Redacted does).
// If the URL cannot be parsed, a placeholder is returned instead.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || (raw != "" && u.Host == "") {
		return "<unparseable url>"
	}

	return u.Redacted()
}

func (p *channelPool) newConnection() error {
	conn, err := amqp.Dial(p.url)

	if err != nil {
		p.l.Error().Msgf("cannot (re)dial: %v: %q", err, redactURL(p.url))
		return err
	}

	p.connMu.Lock()
	p.conn = conn
	p.connMu.Unlock()
	return nil
}

func (p *channelPool) getConnection() *amqp.Connection {
	p.connMu.Lock()
	defer p.connMu.Unlock()

	return p.conn
}

func (p *channelPool) hasActiveConnection() bool {
	p.connMu.Lock()
	defer p.connMu.Unlock()

	return p.conn != nil && !p.conn.IsClosed()
}

// setConsumerTimeout adds x-consumer-timeout to the arguments of a queue, unless
// the connected broker would reject the declaration because of it.
func (p *channelPool) setConsumerTimeout(args amqp.Table) {
	conn := p.getConnection()

	if conn != nil && rejectsConsumerTimeout(conn.Properties) {
		return
	}

	args["x-consumer-timeout"] = consumerTimeout.Milliseconds()
}

// rejectsConsumerTimeout reports whether a broker, identified by its server
// properties, refuses x-consumer-timeout on classic queues. RabbitMQ does from
// 4.3.0 on (PRECONDITION_FAILED), where classic queues no longer have a consumer
// timeout. Other products and unreadable versions are assumed to accept it.
func rejectsConsumerTimeout(props amqp.Table) bool {
	if product, _ := props["product"].(string); product != "RabbitMQ" {
		return false
	}

	version, _ := props["version"].(string)
	v, err := semver.NewVersion(version)

	if err != nil {
		return false
	}

	// compared by number, so that 4.3 pre-releases count as 4.3
	return v.Major() > 4 || (v.Major() == 4 && v.Minor() >= 3)
}

func (p *channelPool) Close() {
	if p.metricReg != nil {
		_ = p.metricReg.Unregister()
		p.metricReg = nil
	}

	if p.Pool != nil {
		p.Pool.Close()
	}
}

func newChannelPool(ctx context.Context, l *zerolog.Logger, url string, maxChannels int32, queue, role string) (*channelPool, error) {
	p := &channelPool{
		l:   l,
		url: url,
	}

	err := p.newConnection()

	if err != nil {
		return nil, err
	}

	constructor := func(context.Context) (*amqp.Channel, error) {
		conn := p.getConnection()

		ch, err := conn.Channel()

		if err != nil {
			l.Error().Msgf("cannot create channel: %v", err)
			return nil, err
		}

		return ch, nil
	}

	destructor := func(ch *amqp.Channel) {
		if !ch.IsClosed() {
			err := ch.Close()

			if err != nil {
				l.Error().Msgf("error closing channel: %v", err)
			}
		}
	}

	// periodically check if the connection is still open
	go func() {
		retries := 0
		ticker := time.NewTicker(1 * time.Second)

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}

			conn := p.getConnection()

			if conn.IsClosed() {
				err := p.newConnection()

				if err != nil {
					l.Error().Msgf("cannot (re)dial: %v: %q", err, redactURL(p.url))
					queueutils.SleepWithExponentialBackoff(10*time.Millisecond, 5*time.Second, retries)
					retries++
					continue
				}

				retries = 0
			}
		}
	}()

	// FIXME: this is probably too many channels
	maxPoolSize := maxChannels

	pool, err := puddle.NewPool(&puddle.Config[*amqp.Channel]{
		Constructor: constructor,
		Destructor:  destructor,
		MaxSize:     maxPoolSize,
	})

	if err != nil {
		l.Error().Err(err).Msg("cannot create connection pool")
		return nil, nil
	}

	p.Pool = pool
	p.registerMetrics(queue, role)

	return p, nil
}

func (p *channelPool) registerMetrics(queue, role string) {
	meter := otel.Meter("hatchet.run/metrics")

	acquired, err := meter.Int64ObservableGauge(
		channelPoolAcquiredMetric,
		metric.WithDescription("AMQP channels currently acquired from the RabbitMQ channel pool"),
		metric.WithUnit("{channel}"),
	)
	if err != nil {
		p.l.Warn().Err(err).Msg("cannot create channel pool acquired gauge")
		return
	}

	maxChans, err := meter.Int64ObservableGauge(
		channelPoolMaxMetric,
		metric.WithDescription("Configured maximum AMQP channels in the RabbitMQ channel pool"),
		metric.WithUnit("{channel}"),
	)
	if err != nil {
		p.l.Warn().Err(err).Msg("cannot create channel pool max gauge")
		return
	}

	attrs := metric.WithAttributes(
		attribute.String("queue", queue),
		attribute.String("pool", role),
	)

	reg, err := meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		if p.Pool == nil {
			return nil
		}

		st := p.Stat()
		o.ObserveInt64(acquired, int64(st.AcquiredResources()), attrs)
		o.ObserveInt64(maxChans, int64(st.MaxResources()), attrs)

		return nil
	}, acquired, maxChans)
	if err != nil {
		p.l.Warn().Err(err).Msg("cannot register channel pool metric callback")
		return
	}

	p.metricReg = reg
}
