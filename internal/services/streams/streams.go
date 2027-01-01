// Package streams implements the V1Streams gRPC service: durable, topic-based
// message streams.
package streams

import (
	"context"
	"errors"

	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	v1connect "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1/v1connect"
	"github.com/hatchet-dev/hatchet/internal/services/shared/rpcstream"
	"github.com/hatchet-dev/hatchet/internal/services/shared/streams"
	streamsv2 "github.com/hatchet-dev/hatchet/internal/services/streams/v2"
	"github.com/hatchet-dev/hatchet/pkg/analytics"
	"github.com/hatchet-dev/hatchet/pkg/logger"
	"github.com/hatchet-dev/hatchet/pkg/o11yusage"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
)

// Service is the durable streams gRPC service. CancelStreamSessions lets the
// engine hang up Subscribe RPCs on shutdown; RegisterSubscribe is Subscribe for
// a caller in the same process.
type Service interface {
	v1connect.V1StreamsHandler
	RegisterSubscribe(ctx context.Context, req *contracts.SubscribeStreamRequest) (*rpcstream.ChannelStream, error)
	CancelStreamSessions()
	Cleanup() error
}

type ServiceOptFunc func(*ServiceOpts)

type ServiceOpts struct {
	pubsub    msgqueue.PubSub
	repov1    v1.Repository
	l         *zerolog.Logger
	usage     *o11yusage.Aggregator
	analytics analytics.Analytics
}

func WithPubSub(pubsub msgqueue.PubSub) ServiceOptFunc {
	return func(opts *ServiceOpts) {
		opts.pubsub = pubsub
	}
}

func WithRepositoryV1(r v1.Repository) ServiceOptFunc {
	return func(opts *ServiceOpts) {
		opts.repov1 = r
	}
}

// WithUsage meters billable payload bytes; nil meters nothing.
func WithUsage(usage *o11yusage.Aggregator) ServiceOptFunc {
	return func(opts *ServiceOpts) {
		opts.usage = usage
	}
}

func WithAnalytics(a analytics.Analytics) ServiceOptFunc {
	return func(opts *ServiceOpts) {
		opts.analytics = a
	}
}

func WithLogger(l *zerolog.Logger) ServiceOptFunc {
	return func(opts *ServiceOpts) {
		opts.l = l
	}
}

func defaultServiceOpts() *ServiceOpts {
	l := logger.NewDefaultLogger("streams")

	return &ServiceOpts{
		l:         &l,
		analytics: analytics.NoOpAnalytics{},
	}
}

type ServiceImpl struct {
	v1connect.UnimplementedV1StreamsHandler

	pubsub    msgqueue.PubSub
	repo      v1.Repository
	l         *zerolog.Logger
	usage     *o11yusage.Aggregator
	analytics analytics.Analytics

	publisher      *publishBatcher
	streamSessions *streams.Registry
	topicPollers   *topicPollerRegistry

	v2 *streamsv2.Service
}

func NewService(fs ...ServiceOptFunc) (Service, error) {
	opts := defaultServiceOpts()

	for _, f := range fs {
		f(opts)
	}

	return &ServiceImpl{
		pubsub:         opts.pubsub,
		repo:           opts.repov1,
		l:              opts.l,
		usage:          opts.usage,
		analytics:      opts.analytics,
		publisher:      newPublishBatcher(opts.repov1.Streams(), opts.pubsub, opts.l, publishBatchWorkers),
		streamSessions: streams.NewRegistry(),
		topicPollers:   newTopicPollerRegistry(opts.repov1.Streams(), opts.pubsub, opts.l, subscribeTailPollInterval, subscribeIdleHangupTimeout),
		v2:             &streamsv2.Service{},
	}, nil
}

// CancelStreamSessions hangs up every Subscribe RPC. Safe to call repeatedly.
func (s *ServiceImpl) CancelStreamSessions() {
	s.streamSessions.CancelAll()
}

var errNotEntitled = errors.New("durable streams are not enabled for this tenant")

// Cleanup stops the publisher's workers and the wake subscription.
func (s *ServiceImpl) Cleanup() error {
	s.publisher.stop()
	return s.topicPollers.Close()
}
