package ingestor

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	lru "github.com/hashicorp/golang-lru/v2"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/internal/services/controllers/task/trigger"
	"github.com/hatchet-dev/hatchet/internal/services/dispatcher"
	"github.com/hatchet-dev/hatchet/internal/services/ingestor/contracts/contractsconnect"
	ingestorv2 "github.com/hatchet-dev/hatchet/internal/services/ingestor/v2"
	"github.com/hatchet-dev/hatchet/internal/services/scheduler/v1"
	"github.com/hatchet-dev/hatchet/pkg/analytics"
	"github.com/hatchet-dev/hatchet/pkg/integrations/metrics/prometheus"
	"github.com/hatchet-dev/hatchet/pkg/logger"
	"github.com/hatchet-dev/hatchet/pkg/o11yusage"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/validator"

	"github.com/rs/zerolog"
)

type Ingestor interface {
	contractsconnect.EventsServiceHandler
	IngestEvent(ctx context.Context, tenant *sqlcv1.Tenant, eventName string, data []byte, metadata []byte, priority *int32, scope, triggeringWebhookName *string) (*sqlcv1.Event, error)
	IngestWebhookValidationFailure(ctx context.Context, tenant *sqlcv1.Tenant, webhookName, errorText string) error
	BulkIngestEvent(ctx context.Context, tenant *sqlcv1.Tenant, eventOpts []*CreateEventOpts) ([]*sqlcv1.Event, error)
	IngestReplayedEvent(ctx context.Context, tenant *sqlcv1.Tenant, replayedEvent *sqlcv1.Event) (*sqlcv1.Event, error)
	IngestCELEvaluationFailure(ctx context.Context, tenantId uuid.UUID, errorText string, source sqlcv1.V1CelEvaluationFailureSource) error
	Cleanup() error
}

type IngestorOptFunc func(*IngestorOpts)

type IngestorOpts struct {
	mqv1                  msgqueue.MessageQueue
	pubsub                msgqueue.PubSub
	repov1                v1.Repository
	analytics             analytics.Analytics
	isLogIngestionEnabled bool

	localScheduler              *scheduler.Scheduler
	localDispatcher             *dispatcher.DispatcherImpl
	optimisticSchedulingEnabled bool
	l                           *zerolog.Logger

	grpcTriggersEnabled bool
	grpcTriggerSlots    int

	promGate *prometheus.Gate

	o11yUsage *o11yusage.Aggregator

	// repov2 serves the calls of tenants on the v2 engine
	repov2 repov2.Repository
}

// WithRepositoryV2 sets the repository that serves tenants on the v2 engine.
func WithRepositoryV2(r repov2.Repository) IngestorOptFunc {
	return func(opts *IngestorOpts) {
		opts.repov2 = r
	}
}

func WithMessageQueueV1(mq msgqueue.MessageQueue) IngestorOptFunc {
	return func(opts *IngestorOpts) {
		opts.mqv1 = mq
	}
}

func WithPubSub(pubsub msgqueue.PubSub) IngestorOptFunc {
	return func(opts *IngestorOpts) {
		opts.pubsub = pubsub
	}
}

func WithRepositoryV1(r v1.Repository) IngestorOptFunc {
	return func(opts *IngestorOpts) {
		opts.repov1 = r
	}
}

func WithLogIngestionEnabled(isEnabled bool) IngestorOptFunc {
	return func(opts *IngestorOpts) {
		opts.isLogIngestionEnabled = isEnabled
	}
}

func WithGrpcTriggersEnabled(enabled bool) IngestorOptFunc {
	return func(opts *IngestorOpts) {
		opts.grpcTriggersEnabled = enabled
	}
}

func WithGrpcTriggerSlots(slots int) IngestorOptFunc {
	return func(opts *IngestorOpts) {
		opts.grpcTriggerSlots = slots
	}
}

func defaultIngestorOpts() *IngestorOpts {
	l := logger.NewDefaultLogger("ingestor")

	return &IngestorOpts{
		isLogIngestionEnabled: true,
		analytics:             analytics.NoOpAnalytics{},
		l:                     &l,
	}
}

func WithOptimisticSchedulingEnabled(enabled bool) IngestorOptFunc {
	return func(opts *IngestorOpts) {
		opts.optimisticSchedulingEnabled = enabled
	}
}

func WithLocalScheduler(s *scheduler.Scheduler) IngestorOptFunc {
	return func(opts *IngestorOpts) {
		opts.localScheduler = s
	}
}

func WithLocalDispatcher(d *dispatcher.DispatcherImpl) IngestorOptFunc {
	return func(opts *IngestorOpts) {
		opts.localDispatcher = d
	}
}

func WithLogger(l *zerolog.Logger) IngestorOptFunc {
	return func(opts *IngestorOpts) {
		opts.l = l
	}
}

func WithAnalytics(a analytics.Analytics) IngestorOptFunc {
	return func(opts *IngestorOpts) {
		opts.analytics = a
	}
}

func WithPrometheusGate(gate *prometheus.Gate) IngestorOptFunc {
	return func(opts *IngestorOpts) {
		opts.promGate = gate
	}
}

func WithO11yUsage(agg *o11yusage.Aggregator) IngestorOptFunc {
	return func(opts *IngestorOpts) {
		opts.o11yUsage = agg
	}
}

type IngestorImpl struct {
	contractsconnect.UnimplementedEventsServiceHandler

	steprunTenantLookupCache *lru.Cache[string, string]

	mqv1   msgqueue.MessageQueue
	pubsub msgqueue.PubSub
	v      validator.Validator
	repov1 v1.Repository

	isLogIngestionEnabled bool

	localScheduler  *scheduler.Scheduler
	localDispatcher *dispatcher.DispatcherImpl
	l               *zerolog.Logger

	analytics analytics.Analytics
	tw        *trigger.TriggerWriter
	pubBuffer *msgqueue.MQPubBuffer
	o11yUsage *o11yusage.Aggregator

	v2 *ingestorv2.Ingestor
}

func NewIngestor(fs ...IngestorOptFunc) (Ingestor, error) {
	opts := defaultIngestorOpts()

	for _, f := range fs {
		f(opts)
	}

	if opts.mqv1 == nil {
		return nil, fmt.Errorf("task queue v1 is required. use WithMessageQueueV1")
	}

	if opts.pubsub == nil {
		return nil, fmt.Errorf("pubsub is required. use WithPubSub")
	}

	if opts.repov1 == nil {
		return nil, fmt.Errorf("repository v1 is required. use WithRepositoryV1")
	}

	// estimate of 1000 * 2 * UUID string size (roughly 104kb max)
	stepRunCache, err := lru.New[string, string](1000)

	if err != nil {
		return nil, fmt.Errorf("could not create step run cache: %w", err)
	}

	var tw *trigger.TriggerWriter
	var pubBuffer *msgqueue.MQPubBuffer

	if opts.grpcTriggersEnabled {
		pubBuffer = msgqueue.NewMQPubBuffer(opts.mqv1)

		tw = trigger.NewTriggerWriter(opts.mqv1, opts.pubsub, opts.repov1, opts.l, pubBuffer, opts.grpcTriggerSlots, opts.promGate)
	}

	var localScheduler *scheduler.Scheduler

	if opts.optimisticSchedulingEnabled && opts.localScheduler != nil {
		localScheduler = opts.localScheduler
	}

	return &IngestorImpl{
		steprunTenantLookupCache: stepRunCache,
		mqv1:                     opts.mqv1,
		pubsub:                   opts.pubsub,
		v:                        validator.NewDefaultValidator(),
		repov1:                   opts.repov1,
		analytics:                opts.analytics,
		isLogIngestionEnabled:    opts.isLogIngestionEnabled,
		l:                        opts.l,
		localScheduler:           localScheduler,
		localDispatcher:          opts.localDispatcher,
		tw:                       tw,
		pubBuffer:                pubBuffer,
		o11yUsage:                opts.o11yUsage,
		v2:                       ingestorv2.NewIngestor(opts.repov2),
	}, nil
}

func (i *IngestorImpl) IngestEvent(ctx context.Context, tenant *sqlcv1.Tenant, key string, data []byte, metadata []byte, priority *int32, scope, triggeringWebhookName *string) (*sqlcv1.Event, error) {
	return i.ingestEventV1(ctx, tenant, key, data, metadata, priority, scope, triggeringWebhookName)
}

func (i *IngestorImpl) IngestWebhookValidationFailure(ctx context.Context, tenant *sqlcv1.Tenant, webhookName, errorText string) error {
	return i.ingestWebhookValidationFailure(tenant.ID, webhookName, errorText)
}

func (i *IngestorImpl) BulkIngestEvent(ctx context.Context, tenant *sqlcv1.Tenant, eventOpts []*CreateEventOpts) ([]*sqlcv1.Event, error) {
	return i.bulkIngestEventV1(ctx, tenant, eventOpts)
}

func (i *IngestorImpl) IngestReplayedEvent(ctx context.Context, tenant *sqlcv1.Tenant, replayedEvent *sqlcv1.Event) (*sqlcv1.Event, error) {
	return i.ingestReplayedEventV1(ctx, tenant, replayedEvent)
}

func (i *IngestorImpl) IngestCELEvaluationFailure(ctx context.Context, tenantId uuid.UUID, errorText string, source sqlcv1.V1CelEvaluationFailureSource) error {
	return i.ingestCELEvaluationFailure(
		ctx,
		tenantId,
		errorText,
		source,
	)
}

// Cleanup stops the pubBuffer goroutines if they exist
func (i *IngestorImpl) Cleanup() error {
	if i.pubBuffer != nil {
		i.pubBuffer.Stop()
	}
	return nil
}
