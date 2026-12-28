package v1

import (
	"fmt"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/internal/operator/bulkrunactions"
	adminv2 "github.com/hatchet-dev/hatchet/internal/services/admin/v2"
	"github.com/hatchet-dev/hatchet/internal/services/controllers/task/trigger"
	"github.com/hatchet-dev/hatchet/internal/services/dispatcher"
	"github.com/hatchet-dev/hatchet/internal/services/scheduler/v1"
	"github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1/v1connect"
	"github.com/hatchet-dev/hatchet/pkg/analytics"
	"github.com/hatchet-dev/hatchet/pkg/integrations/metrics/prometheus"
	"github.com/hatchet-dev/hatchet/pkg/logger"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/validator"

	"github.com/rs/zerolog"
)

type AdminService interface {
	v1connect.AdminServiceHandler
	bulkrunactions.RunActions
	Cleanup() error
}

type AdminServiceImpl struct {
	v1connect.UnimplementedAdminServiceHandler

	repo      v1.Repository
	mq        msgqueue.MessageQueue
	pubsub    msgqueue.PubSub
	v         validator.Validator
	analytics analytics.Analytics

	localScheduler  *scheduler.Scheduler
	localDispatcher *dispatcher.DispatcherImpl
	l               *zerolog.Logger

	tw        *trigger.TriggerWriter
	pubBuffer *msgqueue.MQPubBuffer

	maxInternalRetryCount int32

	v2 *adminv2.AdminService
}

type AdminServiceOpt func(*AdminServiceOpts)

type AdminServiceOpts struct {
	repo      v1.Repository
	repov2    repov2.Repository
	mq        msgqueue.MessageQueue
	pubsub    msgqueue.PubSub
	v         validator.Validator
	analytics analytics.Analytics

	localScheduler              *scheduler.Scheduler
	localDispatcher             *dispatcher.DispatcherImpl
	l                           *zerolog.Logger
	optimisticSchedulingEnabled bool

	grpcTriggersEnabled bool
	grpcTriggerSlots    int

	promGate *prometheus.Gate

	maxInternalRetryCount int32
}

func defaultAdminServiceOpts() *AdminServiceOpts {
	v := validator.NewDefaultValidator()
	logger := logger.NewDefaultLogger("v1_admin_service")

	return &AdminServiceOpts{
		v:                     v,
		analytics:             analytics.NoOpAnalytics{},
		l:                     &logger,
		maxInternalRetryCount: 10,
	}
}

func WithRepository(r v1.Repository) AdminServiceOpt {
	return func(opts *AdminServiceOpts) {
		opts.repo = r
	}
}

func WithRepositoryV2(r repov2.Repository) AdminServiceOpt {
	return func(opts *AdminServiceOpts) {
		opts.repov2 = r
	}
}

func WithMessageQueue(mq msgqueue.MessageQueue) AdminServiceOpt {
	return func(opts *AdminServiceOpts) {
		opts.mq = mq
	}
}

func WithPubSub(pubsub msgqueue.PubSub) AdminServiceOpt {
	return func(opts *AdminServiceOpts) {
		opts.pubsub = pubsub
	}
}

func WithValidator(v validator.Validator) AdminServiceOpt {
	return func(opts *AdminServiceOpts) {
		opts.v = v
	}
}

func WithAnalytics(a analytics.Analytics) AdminServiceOpt {
	return func(opts *AdminServiceOpts) {
		opts.analytics = a
	}
}

func WithLocalScheduler(s *scheduler.Scheduler) AdminServiceOpt {
	return func(opts *AdminServiceOpts) {
		opts.localScheduler = s
	}
}

func WithLocalDispatcher(d *dispatcher.DispatcherImpl) AdminServiceOpt {
	return func(opts *AdminServiceOpts) {
		opts.localDispatcher = d
	}
}

func WithOptimisticSchedulingEnabled(enabled bool) AdminServiceOpt {
	return func(opts *AdminServiceOpts) {
		opts.optimisticSchedulingEnabled = enabled
	}
}

func WithLogger(l *zerolog.Logger) AdminServiceOpt {
	return func(opts *AdminServiceOpts) {
		opts.l = l
	}
}

func WithGrpcTriggersEnabled(enabled bool) AdminServiceOpt {
	return func(opts *AdminServiceOpts) {
		opts.grpcTriggersEnabled = enabled
	}
}

func WithGrpcTriggerSlots(slots int) AdminServiceOpt {
	return func(opts *AdminServiceOpts) {
		opts.grpcTriggerSlots = slots
	}
}

func WithPrometheusGate(gate *prometheus.Gate) AdminServiceOpt {
	return func(opts *AdminServiceOpts) {
		opts.promGate = gate
	}
}

func WithMaxInternalRetryCount(count int32) AdminServiceOpt {
	return func(opts *AdminServiceOpts) {
		opts.maxInternalRetryCount = count
	}
}

func NewAdminService(fs ...AdminServiceOpt) (AdminService, error) {
	opts := defaultAdminServiceOpts()

	for _, f := range fs {
		f(opts)
	}

	if opts.repo == nil {
		return nil, fmt.Errorf("repository is required. use WithRepository")
	}

	if opts.repov2 == nil {
		return nil, fmt.Errorf("repository v2 is required. use WithRepositoryV2")
	}

	if opts.mq == nil {
		return nil, fmt.Errorf("task queue is required. use WithMessageQueue")
	}

	if opts.pubsub == nil {
		return nil, fmt.Errorf("pubsub is required. use WithPubSub")
	}

	pubBuffer := msgqueue.NewMQPubBuffer(opts.mq)
	tw := trigger.NewTriggerWriter(opts.mq, opts.pubsub, opts.repo, opts.l, pubBuffer, opts.grpcTriggerSlots, opts.promGate)

	var localScheduler *scheduler.Scheduler

	if opts.optimisticSchedulingEnabled && opts.localScheduler != nil {
		localScheduler = opts.localScheduler
	}

	return &AdminServiceImpl{
		repo:                  opts.repo,
		mq:                    opts.mq,
		pubsub:                opts.pubsub,
		v:                     opts.v,
		analytics:             opts.analytics,
		localScheduler:        localScheduler,
		localDispatcher:       opts.localDispatcher,
		l:                     opts.l,
		tw:                    tw,
		pubBuffer:             pubBuffer,
		maxInternalRetryCount: opts.maxInternalRetryCount,
		v2:                    adminv2.NewAdminService(opts.repo, opts.repov2),
	}, nil
}

// Cleanup stops the pubBuffer goroutines if they exist
func (a *AdminServiceImpl) Cleanup() error {
	if a.pubBuffer != nil {
		a.pubBuffer.Stop()
	}
	return nil
}
