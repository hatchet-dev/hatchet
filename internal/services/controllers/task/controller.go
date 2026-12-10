package task

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/google/uuid"
	"github.com/hashicorp/go-multierror"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/codes"
	"golang.org/x/sync/errgroup"

	"github.com/hatchet-dev/hatchet/internal/enumerables"
	"github.com/hatchet-dev/hatchet/internal/gocronutils"

	"github.com/hatchet-dev/hatchet/internal/cel"
	"github.com/hatchet-dev/hatchet/internal/datautils"
	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/internal/operation"
	"github.com/hatchet-dev/hatchet/internal/queueutils"
	"github.com/hatchet-dev/hatchet/internal/services/controllers/olap/signal"
	"github.com/hatchet-dev/hatchet/internal/services/controllers/task/trigger"
	"github.com/hatchet-dev/hatchet/internal/services/partition"
	"github.com/hatchet-dev/hatchet/internal/services/shared/recoveryutils"
	tasktypes "github.com/hatchet-dev/hatchet/internal/services/shared/tasktypes/v1"
	"github.com/hatchet-dev/hatchet/internal/syncx"
	"github.com/hatchet-dev/hatchet/pkg/analytics"
	"github.com/hatchet-dev/hatchet/pkg/config/server"
	"github.com/hatchet-dev/hatchet/pkg/config/shared"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	hatcheterrors "github.com/hatchet-dev/hatchet/pkg/errors"
	"github.com/hatchet-dev/hatchet/pkg/integrations/metrics/prometheus"
	"github.com/hatchet-dev/hatchet/pkg/logger"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

const BULK_MSG_BATCH_SIZE = 50

type TasksController interface {
	Start(ctx context.Context) error
}

type TasksControllerImpl struct {
	mq                                       msgqueue.MessageQueue
	pubsub                                   msgqueue.PubSub
	pubBuffer                                *msgqueue.MQPubBuffer
	l                                        *zerolog.Logger
	queueLogger                              *zerolog.Logger
	pgxStatsLogger                           *zerolog.Logger
	repov1                                   v1.Repository
	dv                                       datautils.DataDecoderValidator
	s                                        gocron.Scheduler
	a                                        *hatcheterrors.Wrapped
	p                                        *partition.Partition
	celParser                                *cel.CELParser
	opsPoolPollInterval                      time.Duration
	opsPoolJitter                            time.Duration
	timeoutTaskOperations                    *operation.TenantOperationPool
	reassignTaskOperations                   *operation.TenantOperationPool
	retryTaskOperations                      *operation.TenantOperationPool
	emitSleepOperations                      *operation.TenantOperationPool
	evictExpiredIdempotencyKeysOperations    *operation.TenantOperationPool
	deactivateStaleStepConcurrencyOperations *operation.TenantOperationPool
	expirePausedWorkflowQueueItemsOperations *operation.TenantOperationPool
	restoreEvictedOrchestratorsOperations    *operation.TenantOperationPool
	evictedTaskRuntimeCursors                syncx.Map[uuid.UUID, v1.EvictedTaskRuntimeCursor]

	replayEnabled       bool
	maxRetryAfter       time.Duration
	analyzeCronInterval time.Duration
	signaler            *signal.OLAPSignaler
	tw                  *trigger.TriggerWriter
	promGate            *prometheus.Gate
	internalEventDrain  []v1.DrainOpt
}

type TasksControllerOpt func(*TasksControllerOpts)

type TasksControllerOpts struct {
	mq                  msgqueue.MessageQueue
	pubsub              msgqueue.PubSub
	l                   *zerolog.Logger
	repov1              v1.Repository
	dv                  datautils.DataDecoderValidator
	alerter             hatcheterrors.Alerter
	p                   *partition.Partition
	queueLogger         *zerolog.Logger
	pgxStatsLogger      *zerolog.Logger
	opsPoolJitter       time.Duration
	opsPoolPollInterval time.Duration
	replayEnabled       bool
	maxRetryAfter       time.Duration
	analyzeCronInterval time.Duration
	promGate            *prometheus.Gate
	internalEventDrain  []v1.DrainOpt
}

func defaultTasksControllerOpts() *TasksControllerOpts {
	l := logger.NewDefaultLogger("tasks-controller")
	alerter := hatcheterrors.NoOpAlerter{}

	queueLogger := logger.NewDefaultLogger("queue")
	pgxStatsLogger := logger.NewDefaultLogger("pgx-stats")

	return &TasksControllerOpts{
		l:                   &l,
		dv:                  datautils.NewDataDecoderValidator(),
		alerter:             alerter,
		queueLogger:         &queueLogger,
		pgxStatsLogger:      &pgxStatsLogger,
		opsPoolJitter:       1500 * time.Millisecond,
		opsPoolPollInterval: 2 * time.Second,
		replayEnabled:       true, // default to enabled for backward compatibility
		maxRetryAfter:       30 * 24 * time.Hour,
		analyzeCronInterval: 3 * time.Hour,
	}
}

func WithMessageQueue(mq msgqueue.MessageQueue) TasksControllerOpt {
	return func(opts *TasksControllerOpts) {
		opts.mq = mq
	}
}

func WithPubSub(pubsub msgqueue.PubSub) TasksControllerOpt {
	return func(opts *TasksControllerOpts) {
		opts.pubsub = pubsub
	}
}

func WithLogger(l *zerolog.Logger) TasksControllerOpt {
	return func(opts *TasksControllerOpts) {
		opts.l = l
	}
}

func WithQueueLoggerConfig(lc *shared.LoggerConfigFile) TasksControllerOpt {
	return func(opts *TasksControllerOpts) {
		l := logger.NewStdErr(lc, "queue")
		opts.queueLogger = &l
	}
}

func WithPgxStatsLoggerConfig(lc *shared.LoggerConfigFile) TasksControllerOpt {
	return func(opts *TasksControllerOpts) {
		l := logger.NewStdErr(lc, "pgx-stats")
		opts.pgxStatsLogger = &l
	}
}

func WithAlerter(a hatcheterrors.Alerter) TasksControllerOpt {
	return func(opts *TasksControllerOpts) {
		opts.alerter = a
	}
}

func WithV1Repository(r v1.Repository) TasksControllerOpt {
	return func(opts *TasksControllerOpts) {
		opts.repov1 = r
	}
}

func WithPartition(p *partition.Partition) TasksControllerOpt {
	return func(opts *TasksControllerOpts) {
		opts.p = p
	}
}

func WithDataDecoderValidator(dv datautils.DataDecoderValidator) TasksControllerOpt {
	return func(opts *TasksControllerOpts) {
		opts.dv = dv
	}
}

func WithOpsPoolJitter(cf server.ConfigFileOperations) TasksControllerOpt {
	return func(opts *TasksControllerOpts) {
		opts.opsPoolJitter = time.Duration(cf.Jitter) * time.Millisecond
		opts.opsPoolPollInterval = time.Duration(cf.PollInterval) * time.Second
	}
}

func WithReplayEnabled(enabled bool) TasksControllerOpt {
	return func(opts *TasksControllerOpts) {
		opts.replayEnabled = enabled
	}
}

func WithMaxRetryAfter(d time.Duration) TasksControllerOpt {
	return func(opts *TasksControllerOpts) {
		opts.maxRetryAfter = d
	}
}

func WithAnalyzeCronInterval(interval time.Duration) TasksControllerOpt {
	return func(opts *TasksControllerOpts) {
		opts.analyzeCronInterval = interval
	}
}

// WithInternalEventDrainSlot gates this controller's share of the internal event outbox on a slot; see
// repository.WithDrainSlot.
func WithInternalEventDrainSlot(acquire func() bool, release func()) TasksControllerOpt {
	return func(opts *TasksControllerOpts) {
		opts.internalEventDrain = append(opts.internalEventDrain, v1.WithDrainSlot(acquire, release))
	}
}

func WithPrometheusGate(gate *prometheus.Gate) TasksControllerOpt {
	return func(opts *TasksControllerOpts) {
		opts.promGate = gate
	}
}

// NewMessageHandler returns the task controller's handler without its background operations, so the
// dispatcher can apply worker events in-process. An event can then arrive twice or out of order, here
// and through the task queue; task state stays correct because every change is keyed on (task, retry
// count), which pkg/repository/task_event_order_test.go pins. The returned stop function stops this
// handler's share of the internal event outbox, then the publish buffer the handler sends through;
// call it once nothing can call the handler anymore.
func NewMessageHandler(fs ...TasksControllerOpt) (msgqueue.DstFunc, func(), error) {
	opts := defaultTasksControllerOpts()

	for _, f := range fs {
		f(opts)
	}

	t, err := newTasksController(opts)

	if err != nil {
		return nil, nil, err
	}

	if err := t.openInternalEventOutbox(); err != nil {
		t.pubBuffer.Stop()
		return nil, nil, err
	}

	// the dispatcher's direct writes commit task completions in this process, so it drains the outbox
	// too: its kicks then reach a running loop even when no task controller runs here
	stopOutbox := t.startInternalEventOutbox()

	// the outbox's handler publishes through the pub buffer, so it stops first
	return t.handleBufferedMsgs, func() {
		stopOutbox()
		t.pubBuffer.Stop()
	}, nil
}

// openInternalEventOutbox runs before this process applies any task event, so its completions write to
// the outbox, when writes are on, from the first one.
func (tc *TasksControllerImpl) openInternalEventOutbox() error {
	if ob := tc.repov1.InternalEventOutbox(); ob != nil {
		if err := ob.Open(); err != nil {
			return fmt.Errorf("could not open internal event outbox: %w", err)
		}
	}

	return nil
}

func (tc *TasksControllerImpl) startInternalEventOutbox() (stop func()) {
	if ob := tc.repov1.InternalEventOutbox(); ob != nil {
		return ob.Start(tc.processInternalEvents, tc.internalEventDrain...)
	}

	return func() {}
}

// newTasksController builds the parts of the controller that its message handlers use. The
// scheduler, partition and tenant operation pools are added by New, since only Start uses them
// and the operation pools poll the tenant list as soon as they are created.
func newTasksController(opts *TasksControllerOpts) (*TasksControllerImpl, error) {
	if opts.mq == nil {
		return nil, fmt.Errorf("task queue is required. use WithMessageQueue")
	}

	if opts.pubsub == nil {
		return nil, fmt.Errorf("pubsub is required. use WithPubSub")
	}

	if opts.repov1 == nil {
		return nil, fmt.Errorf("v1 repository is required. use WithV1Repository")
	}

	newLogger := opts.l.With().Str("service", "tasks-controller").Logger()
	opts.l = &newLogger

	a := hatcheterrors.NewWrapped(opts.alerter)
	a.WithData(map[string]interface{}{"service": "tasks-controller"})

	pubBuffer := msgqueue.NewMQPubBuffer(opts.mq)

	signaler := signal.NewOLAPSignaler(opts.mq, opts.pubsub, opts.repov1, opts.l, pubBuffer, opts.promGate)
	tw := trigger.NewTriggerWriter(opts.mq, opts.pubsub, opts.repov1, opts.l, pubBuffer, 0, opts.promGate)

	return &TasksControllerImpl{
		mq:                  opts.mq,
		pubsub:              opts.pubsub,
		pubBuffer:           pubBuffer,
		l:                   opts.l,
		queueLogger:         opts.queueLogger,
		pgxStatsLogger:      opts.pgxStatsLogger,
		repov1:              opts.repov1,
		dv:                  opts.dv,
		a:                   a,
		celParser:           cel.NewCELParser(),
		opsPoolJitter:       opts.opsPoolJitter,
		opsPoolPollInterval: opts.opsPoolPollInterval,
		replayEnabled:       opts.replayEnabled,
		maxRetryAfter:       opts.maxRetryAfter,
		analyzeCronInterval: opts.analyzeCronInterval,
		signaler:            signaler,
		tw:                  tw,
		promGate:            opts.promGate,
		internalEventDrain:  opts.internalEventDrain,
	}, nil
}

func New(fs ...TasksControllerOpt) (*TasksControllerImpl, error) {
	opts := defaultTasksControllerOpts()

	for _, f := range fs {
		f(opts)
	}

	if opts.p == nil {
		return nil, errors.New("partition is required. use WithPartition")
	}

	t, err := newTasksController(opts)

	if err != nil {
		return nil, err
	}

	s, err := gocron.NewScheduler(gocron.WithLocation(time.UTC))

	if err != nil {
		return nil, fmt.Errorf("could not create scheduler: %w", err)
	}

	t.s = s
	t.p = opts.p

	jitter := t.opsPoolJitter
	timeout := time.Second * 30

	// every pool below polls the same per-tenant activity gauge, so they share one result per tick
	// instead of each querying for it
	activityGauge := operation.NewSharedGauge(opts.repov1.Tasks().DefaultTaskActivityGauge)

	t.timeoutTaskOperations = operation.NewTenantOperationPool(opts.p, opts.l, "timeout-step-runs", timeout, "timeout step runs", t.processTaskTimeouts, operation.WithPoolInterval(
		opts.repov1.IntervalSettings(),
		jitter,
		1*time.Second,
		30*time.Second,
		3,
		activityGauge,
	))

	t.emitSleepOperations = operation.NewTenantOperationPool(opts.p, opts.l, "emit-sleep-step-runs", timeout, "emit sleep step runs", t.processSleeps, operation.WithPoolInterval(
		opts.repov1.IntervalSettings(),
		jitter,
		1*time.Second,
		30*time.Second,
		3,
		activityGauge,
	))

	t.reassignTaskOperations = operation.NewTenantOperationPool(opts.p, opts.l, "reassign-step-runs", timeout, "reassign step runs", t.processTaskReassignments, operation.WithPoolInterval(
		opts.repov1.IntervalSettings(),
		jitter,
		1*time.Second,
		30*time.Second,
		3,
		activityGauge,
	))

	t.retryTaskOperations = operation.NewTenantOperationPool(opts.p, opts.l, "retry-step-runs", timeout, "retry step runs", t.processTaskRetryQueueItems, operation.WithPoolInterval(
		opts.repov1.IntervalSettings(),
		jitter,
		1*time.Second,
		30*time.Second,
		3,
		activityGauge,
	))

	t.evictExpiredIdempotencyKeysOperations = operation.NewTenantOperationPool(opts.p, opts.l, "evict-expired-idempotency-keys", timeout, "evict expired idempotency keys", t.evictExpiredIdempotencyKeys, operation.WithPoolInterval(
		opts.repov1.IntervalSettings(),
		jitter,
		1*time.Second,
		30*time.Second,
		3,
		activityGauge,
	))

	t.deactivateStaleStepConcurrencyOperations = operation.NewTenantOperationPool(opts.p, opts.l, "deactivate-stale-step-concurrency", timeout, "deactivate stale step concurrency", t.deactivateStaleStepConcurrency, operation.WithPoolInterval(
		opts.repov1.IntervalSettings(),
		jitter,
		15*time.Minute,
		30*time.Minute,
		3,
		activityGauge,
	))

	t.expirePausedWorkflowQueueItemsOperations = operation.NewTenantOperationPool(opts.p, opts.l, "expire-paused-workflow-queue-items", timeout, "expire paused workflow queue items", t.processPausedWorkflowQueueItemTTL, operation.WithPoolInterval(
		opts.repov1.IntervalSettings(),
		jitter,
		1*time.Second,
		30*time.Second,
		3,
		activityGauge,
	))

	t.restoreEvictedOrchestratorsOperations = operation.NewTenantOperationPool(opts.p, opts.l, "restore-evicted-orchestrators", timeout, "restore stuck evicted durable orchestrators", t.processStuckEvictedDurableOrchestrators, operation.WithPoolInterval(
		opts.repov1.IntervalSettings(),
		jitter,
		30*time.Second,
		2*time.Minute,
		3,
		activityGauge,
	))

	return t, nil
}

func (tc *TasksControllerImpl) Start() (func() error, error) {
	if err := tc.openInternalEventOutbox(); err != nil {
		return nil, err
	}

	mqBuffer := msgqueue.NewMQSubBuffer(msgqueue.TASK_PROCESSING_QUEUE, tc.mq, tc.handleBufferedMsgs)

	tc.s.Start()

	cleanupBuffer, err := mqBuffer.Start()

	if err != nil {
		return nil, fmt.Errorf("could not start message queue buffer: %w", err)
	}

	startupPartitionCtx, cancelStartupPartition := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelStartupPartition()

	// always create table partition on startup
	if err := tc.createTablePartition(startupPartitionCtx); err != nil {
		return nil, fmt.Errorf("could not create table partition: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	spanContext, span := telemetry.NewSpan(ctx, "TasksControllerImpl.Start")

	_, err = gocronutils.NewJitteredDurationJob(
		tc.s,
		time.Minute*15,
		gocron.NewTask(
			tc.runTaskTablePartition(spanContext),
		),
		gocron.WithSingletonMode(gocron.LimitModeReschedule),
	)

	if err != nil {
		wrappedErr := fmt.Errorf("could not schedule task partition method: %w", err)

		cancel()
		span.RecordError(err)
		span.SetStatus(codes.Error, "could not schedule task partition method")
		span.End()

		return nil, wrappedErr
	}

	_, err = gocronutils.NewJitteredDurationJob(
		tc.s,
		tc.repov1.Payloads().ExternalCutoverProcessInterval(),
		gocron.NewTask(
			tc.processPayloadExternalCutovers(spanContext),
		),
		gocron.WithSingletonMode(gocron.LimitModeReschedule),
	)

	if err != nil {
		wrappedErr := fmt.Errorf("could not schedule process payload external cutovers: %w", err)

		cancel()
		span.RecordError(err)
		span.SetStatus(codes.Error, "could not run process payload external cutovers")
		span.End()

		return nil, wrappedErr
	}

	_, err = gocronutils.NewJitteredDurationJob(
		tc.s,
		tc.analyzeCronInterval,
		gocron.NewTask(
			tc.runAnalyze(spanContext),
		),
		gocron.WithSingletonMode(gocron.LimitModeReschedule),
	)

	if err != nil {
		wrappedErr := fmt.Errorf("could not run analyze: %w", err)

		cancel()
		span.RecordError(err)
		span.SetStatus(codes.Error, "could not run analyze")
		span.End()

		return nil, wrappedErr
	}

	_, err = gocronutils.NewJitteredDurationJob(
		tc.s,
		1*time.Minute,
		gocron.NewTask(
			tc.runCleanup(spanContext),
		),
	)

	if err != nil {
		wrappedErr := fmt.Errorf("could not run cleanup: %w", err)

		cancel()
		span.RecordError(err)
		span.SetStatus(codes.Error, "could not run cleanup")
		span.End()

		return nil, wrappedErr
	}

	stopOutbox := tc.startInternalEventOutbox()

	cleanup := func() error {
		cancel()

		if err := cleanupBuffer(); err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, "could not cleanup buffer")
			return err
		}

		// the outbox's handler publishes through the pub buffer, so it stops first
		stopOutbox()

		tc.timeoutTaskOperations.Cleanup()
		tc.reassignTaskOperations.Cleanup()
		tc.retryTaskOperations.Cleanup()
		tc.emitSleepOperations.Cleanup()
		tc.evictExpiredIdempotencyKeysOperations.Cleanup()
		tc.deactivateStaleStepConcurrencyOperations.Cleanup()
		tc.expirePausedWorkflowQueueItemsOperations.Cleanup()
		tc.restoreEvictedOrchestratorsOperations.Cleanup()

		tc.pubBuffer.Stop()

		if err := tc.s.Shutdown(); err != nil {
			err := fmt.Errorf("could not shutdown scheduler: %w", err)

			span.RecordError(err)
			span.SetStatus(codes.Error, "could not shutdown scheduler")
			return err
		}

		span.End()

		return nil
	}

	return cleanup, nil
}

func (tc *TasksControllerImpl) handleBufferedMsgs(tenantId uuid.UUID, msgId string, payloads [][]byte) (err error) {
	defer func() {
		if r := recover(); r != nil {
			recoverErr := recoveryutils.RecoverWithAlert(tc.l, tc.a, r)

			if recoverErr != nil {
				err = recoverErr
			}
		}
	}()

	ctx := context.WithValue(context.Background(), analytics.TenantIDKey, tenantId)

	switch msgId {
	case msgqueue.MsgIDTaskAcked:
		return tc.handleTaskAcked(ctx, tenantId, payloads)
	case msgqueue.MsgIDTaskCompleted:
		return tc.handleTaskCompleted(ctx, tenantId, payloads)
	case msgqueue.MsgIDTaskFailed:
		return tc.handleTaskFailed(ctx, tenantId, payloads)
	case msgqueue.MsgIDTaskCancelled:
		return tc.handleTaskCancelled(ctx, tenantId, payloads)
	case msgqueue.MsgIDCancelTasks:
		return tc.handleCancelTasks(ctx, tenantId, payloads)
	case msgqueue.MsgIDReplayTasks:
		return tc.handleReplayTasks(ctx, tenantId, payloads)
	case msgqueue.MsgIDUserEvent:
		return tc.handleProcessUserEvents(ctx, tenantId, payloads)
	case msgqueue.MsgIDInternalEvent:
		return tc.handleProcessInternalEvents(ctx, tenantId, payloads)
	case msgqueue.MsgIDTaskTrigger:
		return tc.handleProcessTaskTrigger(ctx, tenantId, payloads)
	case msgqueue.MsgIDDurableRunTrigger:
		return tc.handleProcessDurableRunTrigger(ctx, tenantId, payloads)
	case msgqueue.MsgIDDurableRestoreTask:
		return tc.handleDurableRestoreTask(ctx, tenantId, payloads)
	case msgqueue.MsgIDTogglePauseWorkflow:
		return tc.handlePauseWorkflow(ctx, tenantId, payloads)
	case msgqueue.MsgIDRateLimitPausesChanged:
		return tc.handleRateLimitPausesChanged(ctx, tenantId, payloads)
	}

	return fmt.Errorf("unknown message id: %s", msgId)
}

// await the sendMessage to the OLAP_QUEUE so that errors delivering are able to be retried
func (tc *TasksControllerImpl) emitOrchestratorTerminalEvent(
	ctx context.Context,
	tenantId uuid.UUID,
	taskId int64,
	retryCount int32,
	eventType enums.V1EventTypeOlap,
	detail string,
) error {
	payload := tasktypes.CreateMonitoringEventPayload{
		TaskId:         taskId,
		RetryCount:     retryCount,
		EventType:      eventType,
		EventTimestamp: time.Now().UTC(),
		StatusOnly:     true,
	}

	// CANCELLED carries its human-readable reason in EventMessage; FINISHED/FAILED carry the
	// output / error string in EventPayload (matches the dispatcher's mapping).
	if eventType == enums.V1EventTypeOlapCANCELLED {
		payload.EventMessage = detail
	} else {
		payload.EventPayload = detail
	}

	msg, err := tasktypes.MonitoringEventMessageFromInternal(tenantId, payload)

	if err != nil {
		return fmt.Errorf("could not build orchestrator monitoring event: %w", err)
	}

	const maxAttempts = 4

	var lastErr error

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			// 200ms, 600ms, 1.8s
			delay := time.Duration(200*math.Pow(3, float64(attempt-1))) * time.Millisecond

			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}

		if lastErr = tc.mq.SendMessage(ctx, msgqueue.OLAP_QUEUE, msg); lastErr == nil {
			return nil
		}

		tc.l.Warn().Ctx(ctx).Err(lastErr).
			Int64("task_id", taskId).
			Int("attempt", attempt+1).
			Msg("retrying orchestrator terminal monitoring event publish")
	}

	return fmt.Errorf("could not publish orchestrator monitoring event for task %d after %d attempts: %w", taskId, maxAttempts, lastErr)
}

// emitOrchestratorTerminalEvents fans emitOrchestratorTerminalEvent over the DAG-orchestrator
// tasks among released. skipRetried is nil for COMPLETED/CANCELLED; for FAILED it holds task ids
// that were retried (still running) and so must not be marked terminal. The events are status-only:
// the regular reporting path already writes the orchestrator's OLAP task event, and a second one
// would double-count it. Re-running this on a source-message redelivery is safe: releaseTasks is
// row-count-stable and UpdateDAGStatusesFromOrchestratorEvents is a monotonic upsert.
func (tc *TasksControllerImpl) emitOrchestratorTerminalEvents(
	ctx context.Context,
	tenantId uuid.UUID,
	released []*sqlcv1.ReleaseTasksRow,
	detailByTaskId map[int64]string,
	skipRetried map[int64]struct{},
	eventType enums.V1EventTypeOlap,
) error {
	var errs error

	for _, rt := range released {
		if rt == nil || !rt.IsDagOrchestrator || !rt.IsCurrentRetry {
			continue
		}

		if _, retried := skipRetried[rt.ID]; retried {
			continue
		}

		if err := tc.emitOrchestratorTerminalEvent(
			ctx, tenantId, rt.ID, rt.RetryCount, eventType, detailByTaskId[rt.ID],
		); err != nil {
			errs = multierror.Append(errs, err)
		}
	}

	// errs is nil unless a publish failed above
	return errs
}

// orchestratorIdsWithoutWorker returns the orchestrators released with no worker (evicted), whose
// children nothing else cancels. With a worker the operator does, and a second cancel duplicates
// the children's CANCELLED events.
func orchestratorIdsWithoutWorker(released []*sqlcv1.ReleaseTasksRow) []uuid.UUID {
	var ids []uuid.UUID

	for _, rt := range released {
		if rt == nil || !rt.IsDagOrchestrator || !rt.IsCurrentRetry || rt.WorkerID != uuid.Nil {
			continue
		}

		ids = append(ids, rt.ExternalID)
	}

	return ids
}

// cancelChildrenOfOrchestratorsWithoutWorker cancels those orchestrators' unfinished children.
func (tc *TasksControllerImpl) cancelChildrenOfOrchestratorsWithoutWorker(
	ctx context.Context,
	tenantId uuid.UUID,
	released []*sqlcv1.ReleaseTasksRow,
) error {
	orchestratorExternalIds := orchestratorIdsWithoutWorker(released)

	if len(orchestratorExternalIds) == 0 {
		return nil
	}

	children, err := tc.repov1.Tasks().ListUnfinishedDurableOrchestratorChildren(ctx, tenantId, orchestratorExternalIds)

	if err != nil {
		return fmt.Errorf("could not list unfinished orchestrator children: %w", err)
	}

	return tc.publishChildCancellations(ctx, tenantId, children)
}

// publishChildCancellations batches the children: a payload is published whole, so one holding them
// all could exceed msgqueue.MaxMessageSize.
func (tc *TasksControllerImpl) publishChildCancellations(
	ctx context.Context,
	tenantId uuid.UUID,
	children []v1.TaskIdInsertedAtRetryCount,
) error {
	return queueutils.BatchLinear(BULK_MSG_BATCH_SIZE, children, func(batch []v1.TaskIdInsertedAtRetryCount) error {
		msg, err := msgqueue.NewTenantMessage(
			tenantId,
			msgqueue.MsgIDCancelTasks,
			false,
			true,
			tasktypes.CancelTasksPayload{Tasks: batch},
		)

		if err != nil {
			return fmt.Errorf("could not create cancel message for orchestrator children: %w", err)
		}

		if err := tc.mq.SendMessage(ctx, msgqueue.TASK_PROCESSING_QUEUE, msg); err != nil {
			return fmt.Errorf("could not publish cancel message for orchestrator children: %w", err)
		}

		return nil
	})
}

func (tc *TasksControllerImpl) handleTaskAcked(ctx context.Context, tenantId uuid.UUID, payloads [][]byte) error {
	ctx, span := telemetry.NewSpan(ctx, "TasksControllerImpl.handleTaskAcked")
	defer span.End()

	telemetry.WithAttributes(span, telemetry.AttributeKV{Key: "tenant.id", Value: tenantId})

	msgs := msgqueue.JSONConvert[v1.TaskIdInsertedAtRetryCount](payloads)
	ackedTasks := enumerables.Map(msgs, func(msg *v1.TaskIdInsertedAtRetryCount) v1.TaskIdInsertedAtRetryCount { return *msg })

	if err := tc.repov1.Tasks().MarkTaskRuntimesAcked(ctx, tenantId, ackedTasks); err != nil {
		err = fmt.Errorf("could not mark tasks as acked: %w", err)
		span.RecordError(err)
		span.SetStatus(codes.Error, "could not mark tasks as acked")
		return err
	}

	return nil
}

func (tc *TasksControllerImpl) handleTaskCompleted(ctx context.Context, tenantId uuid.UUID, payloads [][]byte) error {
	ctx, span := telemetry.NewSpan(ctx, "TasksControllerImpl.handleTaskCompleted")
	defer span.End()

	telemetry.WithAttributes(span, telemetry.AttributeKV{Key: "tenant.id", Value: tenantId})

	opts := make([]v1.CompleteTaskOpts, 0)

	msgs := msgqueue.JSONConvert[tasktypes.CompletedTaskPayload](payloads)

	for _, msg := range msgs {
		opts = append(opts, v1.CompleteTaskOpts{
			TaskIdInsertedAtRetryCount: &v1.TaskIdInsertedAtRetryCount{
				Id:         msg.TaskId,
				InsertedAt: msg.InsertedAt,
				RetryCount: msg.RetryCount,
			},
			Output:             msg.Output,
			PayloadReferenceId: msg.PayloadReferenceId,
		})
	}

	res, err := tc.repov1.Tasks().CompleteTasks(ctx, tenantId, opts)

	if err != nil {
		err = fmt.Errorf("could not complete tasks: %w", err)
		span.RecordError(err)
		span.SetStatus(codes.Error, "could not complete tasks")
		return err
	}

	// instrumentation
	tenantMetricsEnabled := tc.promGate.Enabled(ctx, tenantId)

	for range res.ReleasedTasks {
		prometheus.SucceededTasks.Inc()
		if tenantMetricsEnabled {
			prometheus.TenantSucceededTasks.WithLabelValues(tenantId.String()).Inc()
		}
	}

	tc.notifyQueuesOnCompletion(ctx, tenantId, res.ReleasedTasks)

	if err := tc.emitOrchestratorTerminalEvents(
		ctx, tenantId, res.ReleasedTasks, nil, nil, enums.V1EventTypeOlapFINISHED,
	); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "could not publish orchestrator terminal event")
		return err
	}

	if res.InternalEventsOutboxed {
		tc.repov1.InternalEventOutbox().Kick(tenantId)
	} else if err := tc.signaler.SendInternalEvents(ctx, tenantId, res.InternalEvents); err != nil {
		return err
	}

	tc.dispatchSatisfiedDurableEntries(ctx, tenantId, res.SatisfiedDurableEventLogEntries)

	return nil
}

// dispatchSatisfiedDurableEntries delivers entries that operator step children satisfied in their
// finalize transaction. Delivery is best-effort here as it is for match-satisfied entries: an evicted
// or disconnected orchestrator picks the entry up from the log when it is restored.
func (tc *TasksControllerImpl) dispatchSatisfiedDurableEntries(ctx context.Context, tenantId uuid.UUID, entries []v1.SatisfiedEntry) {
	if len(entries) == 0 {
		return
	}

	if err := tc.processSatisfiedEventLogEntry(ctx, tenantId, entries); err != nil {
		tc.l.Error().Ctx(ctx).Err(err).Msg("could not dispatch durable entries satisfied by operator step children")
	}
}

func (tc *TasksControllerImpl) handleTaskFailed(ctx context.Context, tenantId uuid.UUID, payloads [][]byte) error {
	ctx, span := telemetry.NewSpan(ctx, "TasksControllerImpl.handleTaskFailed")
	defer span.End()

	telemetry.WithAttributes(span, telemetry.AttributeKV{Key: "tenant.id", Value: tenantId})

	opts := make([]v1.FailTaskOpts, 0)

	msgs := msgqueue.JSONConvert[tasktypes.FailedTaskPayload](payloads)
	idsToErrorMsg := make(map[int64]string)

	for _, msg := range msgs {
		opts = append(opts, v1.FailTaskOpts{
			TaskIdInsertedAtRetryCount: &v1.TaskIdInsertedAtRetryCount{
				Id:         msg.TaskId,
				InsertedAt: msg.InsertedAt,
				RetryCount: msg.RetryCount,
			},
			IsAppError:     msg.IsAppError,
			ErrorMessage:   msg.ErrorMsg,
			IsNonRetryable: msg.IsNonRetryable,
			RetryAfter:     tc.clampRetryAfter(msg.RetryAfterMs),
		})

		if msg.ErrorMsg != "" {
			idsToErrorMsg[msg.TaskId] = msg.ErrorMsg
		}
	}

	res, err := tc.repov1.Tasks().FailTasks(ctx, tenantId, opts)

	if err != nil {
		err = fmt.Errorf("could not fail tasks: %w", err)
		span.RecordError(err)
		span.SetStatus(codes.Error, "could not fail tasks")
		return err
	}

	retried := enumerables.ToSet(res.RetriedTasks, func(r v1.RetriedTask) int64 {
		return r.Id
	})

	type attempt struct {
		id         int64
		retryCount int32
	}

	// retried and stale reports are no longer the task's current retry, so only final failures land here
	failed := make(map[attempt]struct{}, len(res.ReleasedTasks))
	for _, rt := range res.ReleasedTasks {
		if rt != nil && rt.IsCurrentRetry {
			failed[attempt{id: rt.ID, retryCount: rt.RetryCount}] = struct{}{}
		}
	}

	// published after FailTasks so the event can say whether it ended this attempt for good
	for _, msg := range msgs {
		willRetry := !enumerables.HasKey(failed, attempt{id: msg.TaskId, retryCount: msg.RetryCount})

		olapMsg, err := tasktypes.MonitoringEventMessageFromInternal(
			tenantId,
			tasktypes.CreateMonitoringEventPayload{
				TaskId:         msg.TaskId,
				RetryCount:     msg.RetryCount,
				EventType:      enums.V1EventTypeOlapFAILED,
				EventTimestamp: time.Now().UTC(),
				EventPayload:   msg.ErrorMsg,
				WillRetry:      willRetry,
			},
		)

		if err != nil {
			tc.l.Error().Ctx(ctx).Err(err).Msg("could not create monitoring event message")
			err = fmt.Errorf("could not create monitoring event message: %w", err)
			span.RecordError(err)
			span.SetStatus(codes.Error, "could not create monitoring event message")
			continue
		}

		err = tc.pubBuffer.Pub(ctx, msgqueue.OLAP_QUEUE, olapMsg, false)

		if err != nil {
			tc.l.Error().Ctx(ctx).Err(err).Msg("could not publish monitoring event message")
			err = fmt.Errorf("could not publish monitoring event message: %w", err)
			span.RecordError(err)
			span.SetStatus(codes.Error, "could not publish monitoring event message")
			continue
		}
	}

	err = tc.processFailTasksResponse(ctx, tenantId, res)

	if err != nil {
		err = fmt.Errorf("could not process fail tasks response: %w", err)
		span.RecordError(err)
		span.SetStatus(codes.Error, "could not process fail tasks response")
		return err
	}

	// a retried task is still running, so only orchestrators that reached terminal FAILED get the
	// reliable OLAP publish
	if err := tc.emitOrchestratorTerminalEvents(
		ctx, tenantId, res.ReleasedTasks, idsToErrorMsg, retried, enums.V1EventTypeOlapFAILED,
	); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "could not publish orchestrator terminal event")
		return err
	}

	return nil
}

func (tc *TasksControllerImpl) processFailTasksResponse(ctx context.Context, tenantId uuid.UUID, res *v1.FailTasksResponse) error {
	ctx, span := telemetry.NewSpan(ctx, "TasksControllerImpl.processFailTasksResponse")
	defer span.End()

	telemetry.WithAttributes(span, telemetry.AttributeKV{Key: "tenant.id", Value: tenantId})

	retriedTaskIds := enumerables.ToSet(res.RetriedTasks, func(task v1.RetriedTask) int64 {
		return task.Id
	})

	internalEventsWithoutRetries := make([]v1.InternalTaskEvent, 0)

	tenantMetricsEnabled := tc.promGate.Enabled(ctx, tenantId)

	recordFailedTask := func() {
		prometheus.FailedTasks.Inc()
		if tenantMetricsEnabled {
			prometheus.TenantFailedTasks.WithLabelValues(tenantId.String()).Inc()
		}
	}

	for _, e := range res.InternalEvents {
		// if the task is retried, don't send a message to the trigger queue
		if _, ok := retriedTaskIds[e.TaskID]; ok {
			prometheus.RetriedTasks.Inc()
			if tenantMetricsEnabled {
				prometheus.TenantRetriedTasks.WithLabelValues(tenantId.String()).Inc()
			}
			continue
		}

		internalEventsWithoutRetries = append(internalEventsWithoutRetries, e)
		recordFailedTask()
	}

	taskIdsWithInternalEvent := enumerables.ToSet(res.InternalEvents, func(event v1.InternalTaskEvent) int64 {
		return event.TaskID
	})

	// operator step children have no internal event, they satisfy their orchestrator's entry directly
	for _, task := range res.ReleasedTasks {
		if _, isRetried := retriedTaskIds[task.ID]; isRetried || !task.IsCurrentRetry || !v1.IsOperatorStepChild(task) {
			continue
		}

		if _, hasInternalEvent := taskIdsWithInternalEvent[task.ID]; hasInternalEvent {
			continue
		}

		recordFailedTask()
	}

	tc.notifyQueuesOnCompletion(ctx, tenantId, res.ReleasedTasks)

	// TODO: MOVE THIS TO THE DATA LAYER?
	err := tc.signaler.SendInternalEvents(ctx, tenantId, internalEventsWithoutRetries)

	if err != nil {
		err = fmt.Errorf("could not send internal events: %w", err)
		span.RecordError(err)
		span.SetStatus(codes.Error, "could not send internal events")
		return err
	}

	tc.dispatchSatisfiedDurableEntries(ctx, tenantId, res.SatisfiedDurableEventLogEntries)

	var outerErr error

	// send retried tasks to the olap repository
	for _, task := range res.RetriedTasks {
		if task.IsAppError {
			err = tc.pubRetryEvent(ctx, tenantId, task)

			if err != nil {
				err = fmt.Errorf("could not publish retry event: %w", err)
				span.RecordError(err)
				span.SetStatus(codes.Error, "could not publish retry event")
				outerErr = multierror.Append(outerErr, err)
			}
		}
	}

	return outerErr
}

func (tc *TasksControllerImpl) handleTaskCancelled(ctx context.Context, tenantId uuid.UUID, payloads [][]byte) error {
	ctx, span := telemetry.NewSpan(ctx, "TasksControllerImpl.handleTaskCancelled")
	defer span.End()

	telemetry.WithAttributes(span, telemetry.AttributeKV{Key: "tenant.id", Value: tenantId})

	opts := make([]v1.TaskIdInsertedAtRetryCount, 0)

	msgs := msgqueue.JSONConvert[tasktypes.CancelledTaskPayload](payloads)
	shouldTasksNotify := make(map[int64]bool)
	cancelMsgByTaskId := make(map[int64]string)

	for _, msg := range msgs {
		opts = append(opts, v1.TaskIdInsertedAtRetryCount{
			Id:         msg.TaskId,
			InsertedAt: msg.InsertedAt,
			RetryCount: msg.RetryCount,
		})

		shouldTasksNotify[msg.TaskId] = msg.ShouldNotify
		cancelMsgByTaskId[msg.TaskId] = msg.EventMessage
	}

	res, err := tc.repov1.Tasks().CancelTasks(ctx, tenantId, opts)

	if err != nil {
		err = fmt.Errorf("could not cancel tasks: %w", err)
		span.RecordError(err)
		span.SetStatus(codes.Error, "could not cancel tasks")
		return err
	}

	tasksToSendToDispatcher := make([]tasktypes.SignalTaskCancelledPayload, 0)

	for _, task := range res.ReleasedTasks {
		if shouldTasksNotify[task.ID] {
			tasksToSendToDispatcher = append(tasksToSendToDispatcher, tasktypes.SignalTaskCancelledPayload{
				TaskId:     task.ID,
				WorkerId:   task.WorkerID,
				RetryCount: task.RetryCount,
			})
		}
	}

	// send task cancellations to the dispatcher
	err = tc.sendTaskCancellationsToDispatcher(ctx, tenantId, tasksToSendToDispatcher)

	if err != nil {
		err = fmt.Errorf("could not send task cancellations to dispatcher: %w", err)
		span.RecordError(err)
		span.SetStatus(codes.Error, "could not send task cancellations to dispatcher")
		return err
	}

	tc.notifyQueuesOnCompletion(ctx, tenantId, res.ReleasedTasks)

	// TODO: MOVE THIS TO THE DATA LAYER?
	err = tc.signaler.SendInternalEvents(ctx, tenantId, res.InternalEvents)

	if err != nil {
		err = fmt.Errorf("could not send internal events: %w", err)
		span.RecordError(err)
		span.SetStatus(codes.Error, "could not send internal events")
		return err
	}

	tc.dispatchSatisfiedDurableEntries(ctx, tenantId, res.SatisfiedDurableEventLogEntries)

	var outerErr error

	for _, msg := range msgs {
		taskId := msg.TaskId

		olapMsg, err := tasktypes.MonitoringEventMessageFromInternal(
			tenantId,
			tasktypes.CreateMonitoringEventPayload{
				TaskId:         taskId,
				RetryCount:     msg.RetryCount,
				EventType:      msg.EventType,
				EventTimestamp: time.Now(),
				EventMessage:   msg.EventMessage,
			},
		)

		if err != nil {
			tc.l.Error().Ctx(ctx).Err(err).Msg("could not create monitoring event message")
			err = fmt.Errorf("could not create monitoring event message: %w", err)
			span.RecordError(err)
			span.SetStatus(codes.Error, "could not create monitoring event message")
			outerErr = multierror.Append(outerErr, err)
			continue
		}

		err = tc.pubBuffer.Pub(
			ctx,
			msgqueue.OLAP_QUEUE,
			olapMsg,
			false,
		)

		if err != nil {
			tc.l.Error().Ctx(ctx).Err(err).Msg("could not publish monitoring event message")
			err = fmt.Errorf("could not publish monitoring event message: %w", err)
			span.RecordError(err)
			span.SetStatus(codes.Error, "could not publish monitoring event message")
			outerErr = multierror.Append(outerErr, err)
		}
	}

	if emitErr := tc.emitOrchestratorTerminalEvents(
		ctx, tenantId, res.ReleasedTasks, cancelMsgByTaskId, nil, enums.V1EventTypeOlapCANCELLED,
	); emitErr != nil {
		span.RecordError(emitErr)
		span.SetStatus(codes.Error, "could not publish orchestrator terminal event")
		outerErr = multierror.Append(outerErr, emitErr)
	}

	if cancelErr := tc.cancelChildrenOfOrchestratorsWithoutWorker(ctx, tenantId, res.ReleasedTasks); cancelErr != nil {
		span.RecordError(cancelErr)
		span.SetStatus(codes.Error, "could not cancel orchestrator children")
		outerErr = multierror.Append(outerErr, cancelErr)
	}

	// instrumentation
	tenantMetricsEnabled := tc.promGate.Enabled(ctx, tenantId)

	for range res.ReleasedTasks {
		prometheus.CancelledTasks.Inc()
		if tenantMetricsEnabled {
			prometheus.TenantCancelledTasks.WithLabelValues(tenantId.String()).Inc()
		}
	}

	// outerErr accumulates every per-task publish failure above (including the orchestrator
	// terminal events and the child cancellations); returning it lets the source message
	// redeliver on any failure
	return outerErr
}

func (tc *TasksControllerImpl) handleCancelTasks(ctx context.Context, tenantId uuid.UUID, payloads [][]byte) error {
	// sure would be nice if we could use our own durable execution primitives here, but that's a bootstrapping
	// problem that we don't have a clean way to solve (yet)
	msgs := msgqueue.JSONConvert[tasktypes.CancelTasksPayload](payloads)
	pubPayloads := make([]tasktypes.CancelledTaskPayload, 0)

	for _, msg := range msgs {
		for _, task := range msg.Tasks {
			pubPayloads = append(pubPayloads, tasktypes.CancelledTaskPayload{
				TaskId:       task.Id,
				InsertedAt:   task.InsertedAt,
				RetryCount:   task.RetryCount,
				EventType:    enums.V1EventTypeOlapCANCELLED,
				ShouldNotify: true,
			})
		}
	}

	// Batch tasks to cancel in groups of 50 and publish to the message queue. This is a form of backpressure
	// as we don't want to run out of RabbitMQ memory if we publish a very large number of tasks to cancel.
	return queueutils.BatchLinear(BULK_MSG_BATCH_SIZE, pubPayloads, func(pubPayloads []tasktypes.CancelledTaskPayload) error {
		msg, err := msgqueue.NewTenantMessage(
			tenantId,
			msgqueue.MsgIDTaskCancelled,
			false,
			true,
			pubPayloads...,
		)

		if err != nil {
			return fmt.Errorf("could not create message for task cancellation: %w", err)
		}

		return msgqueue.PubTenantMessage(
			ctx,
			tc.l,
			tc.mq,
			tc.pubsub,
			msgqueue.TASK_PROCESSING_QUEUE,
			msg,
		)
	})
}

func (tc *TasksControllerImpl) handleReplayTasks(ctx context.Context, tenantId uuid.UUID, payloads [][]byte) error {
	if !tc.replayEnabled {
		tc.l.Debug().Ctx(ctx).Msg("replay is disabled, skipping handleReplayTasks")
		return nil
	}

	// sure would be nice if we could use our own durable execution primitives here, but that's a bootstrapping
	// problem that we don't have a clean way to solve (yet)
	msgs := msgqueue.JSONConvert[tasktypes.ReplayTasksPayload](payloads)

	taskIdRetryCounts := make([]tasktypes.TaskIdInsertedAtRetryCountWithExternalId, 0)

	for _, msg := range msgs {
		opts := make([]v1.TaskIdInsertedAtRetryCount, len(msg.Tasks))

		for i, task := range msg.Tasks {
			opts[i] = v1.TaskIdInsertedAtRetryCount{
				Id:         task.Id,
				InsertedAt: task.InsertedAt,
				RetryCount: task.RetryCount,
			}
		}

		validTasks, err := tc.repov1.Tasks().FilterValidTasks(ctx, tenantId, opts)
		if err != nil {
			return fmt.Errorf("failed to filter valid tasks for replay: %w", err)
		}

		for _, task := range msg.Tasks {
			if _, ok := validTasks[task.Id]; !ok {
				continue
			}

			taskIdRetryCounts = append(taskIdRetryCounts, tasktypes.TaskIdInsertedAtRetryCountWithExternalId{
				TaskIdInsertedAtRetryCount: v1.TaskIdInsertedAtRetryCount{
					Id:         task.Id,
					InsertedAt: task.InsertedAt,
					RetryCount: task.RetryCount,
				},
				WorkflowRunExternalId: task.WorkflowRunExternalId,
			})
		}
	}

	workflowRunIdToTasks := make(map[string][]v1.TaskIdInsertedAtRetryCount)
	for _, task := range taskIdRetryCounts {
		if task.WorkflowRunExternalId == uuid.Nil {
			// Use a random uuid to effectively send tasks one at a time
			randomUuid := uuid.NewString()
			workflowRunIdToTasks[randomUuid] = append(workflowRunIdToTasks[randomUuid], task.TaskIdInsertedAtRetryCount)
		} else {
			workflowRunIdToTasks[task.WorkflowRunExternalId.String()] = append(workflowRunIdToTasks[task.WorkflowRunExternalId.String()], task.TaskIdInsertedAtRetryCount)
		}
	}

	eg := &errgroup.Group{}

	for _, tasks := range workflowRunIdToTasks {
		replayRes, err := tc.repov1.Tasks().ReplayTasks(ctx, tenantId, tasks)

		if err != nil {
			return fmt.Errorf("failed to replay task: %w", err)
		}

		if len(replayRes.ReplayedTasks) > 0 {
			eg.Go(func() error {
				err := tc.signaler.SignalTasksReplayed(ctx, tenantId, replayRes.ReplayedTasks)

				if err != nil {
					return fmt.Errorf("could not signal replayed tasks: %w", err)
				}

				return nil
			})
		}

		if len(replayRes.UpsertedTasks) > 0 {
			eg.Go(func() error {
				err := tc.signaler.SignalTasksUpdated(ctx, tenantId, replayRes.UpsertedTasks)

				if err != nil {
					return fmt.Errorf("could not signal queued tasks: %w", err)
				}

				return nil
			})
		}

		if len(replayRes.InternalEventResults.CreatedTasks) > 0 {
			eg.Go(func() error {
				err := tc.signaler.SignalTasksCreated(ctx, tenantId, replayRes.InternalEventResults.CreatedTasks)

				if err != nil {
					return fmt.Errorf("could not signal created tasks: %w", err)
				}

				return nil
			})
		}
	}

	return eg.Wait()
}

func (tc *TasksControllerImpl) sendTaskCancellationsToDispatcher(ctx context.Context, tenantId uuid.UUID, releasedTasks []tasktypes.SignalTaskCancelledPayload) error {
	workerIds := make([]uuid.UUID, 0)

	for _, task := range releasedTasks {
		workerIds = append(workerIds, task.WorkerId)
	}

	workerIdToDispatcherId, _, err := tc.repov1.Workers().GetDispatcherIdsForWorkers(ctx, tenantId, workerIds)

	if err != nil {
		return fmt.Errorf("could not list dispatcher ids for workers: %w", err)
	}

	// assemble messages
	dispatcherIdsToPayloads := make(map[uuid.UUID][]tasktypes.SignalTaskCancelledPayload)

	for _, task := range releasedTasks {
		workerId := task.WorkerId
		dispatcherId := workerIdToDispatcherId[workerId]

		dispatcherIdsToPayloads[dispatcherId] = append(dispatcherIdsToPayloads[dispatcherId], task)
	}

	// send messages
	for dispatcherId, payloads := range dispatcherIdsToPayloads {
		msg, err := msgqueue.NewTenantMessage(
			tenantId,
			msgqueue.MsgIDTaskCancelled,
			false,
			true,
			payloads...,
		)

		if err != nil {
			return fmt.Errorf("could not create message for task cancellation: %w", err)
		}

		err = tc.mq.SendMessage(
			ctx,
			msgqueue.QueueTypeFromDispatcherID(dispatcherId),
			msg,
		)

		if err != nil {
			return fmt.Errorf("could not send message for task cancellation: %w", err)
		}
	}

	return nil
}

func (tc *TasksControllerImpl) notifyQueuesOnCompletion(ctx context.Context, tenantId uuid.UUID, releasedTasks []*sqlcv1.ReleaseTasksRow) {
	if len(releasedTasks) == 0 {
		return
	}

	tenant, err := tc.repov1.Tenant().GetTenantByID(ctx, tenantId)

	if err != nil {
		tc.l.Err(err).Ctx(ctx).Msg("could not get tenant")
		return
	}

	if tenant.SchedulerPartitionId.Valid {
		msg, err := tasktypes.NotifyTaskReleased(tenantId, releasedTasks)

		if err != nil {
			tc.l.Err(err).Ctx(ctx).Str("scheduler_partition_id", tenant.SchedulerPartitionId.String).Msg("could not create message for scheduler partition queue")
		} else {
			err = tc.pubsub.Pub(
				ctx,
				msgqueue.SchedulerPartitionTopic(tenant.SchedulerPartitionId.String),
				msg,
			)

			if err != nil {
				tc.l.Err(err).Ctx(ctx).Str("scheduler_partition_id", tenant.SchedulerPartitionId.String).Msg("could not publish message to scheduler partition topic")
			}
		}
	}

	payloads := make([]tasktypes.CandidateFinalizedPayload, 0, len(releasedTasks))

	for _, releasedTask := range releasedTasks {
		payloads = append(payloads, tasktypes.CandidateFinalizedPayload{
			WorkflowRunId: releasedTask.WorkflowRunID,
		})
	}

	msg, err := msgqueue.NewTenantMessage(
		tenantId,
		msgqueue.MsgIDWorkflowRunFinishedCandidate,
		true,
		false,
		payloads...,
	)

	if err != nil {
		tc.l.Err(err).Ctx(ctx).Msg("could not create message for workflow run finished candidate")
		return
	}

	// fanout-only: the dispatcher's workflow run subscriptions consume
	// workflow-run-finished-candidate off the tenant stream
	err = msgqueue.PubTenantMessage(ctx, tc.l, nil, tc.pubsub, nil, msg)

	if err != nil {
		tc.l.Err(err).Ctx(ctx).Msg("could not publish workflow-run-finished-candidate message")
		return
	}
}

// handleProcessUserEvents is responsible for inserting tasks into the database based on event triggers.
func (tc *TasksControllerImpl) handleProcessUserEvents(ctx context.Context, tenantId uuid.UUID, payloads [][]byte) error {
	ctx, span := telemetry.NewSpan(ctx, "TasksControllerImpl.handleProcessUserEvents")
	defer span.End()

	telemetry.WithAttributes(span, telemetry.AttributeKV{Key: "tenant.id", Value: tenantId})

	msgs := msgqueue.JSONConvert[tasktypes.UserEventTaskPayload](payloads)

	if err := tc.handleProcessUserEventTrigger(ctx, tenantId, msgs); err != nil {
		return err
	}

	return tc.handleProcessUserEventMatches(ctx, tenantId, msgs)
}

// handleProcessEventTrigger is responsible for inserting tasks into the database based on event triggers.
func (tc *TasksControllerImpl) handleProcessUserEventTrigger(ctx context.Context, tenantId uuid.UUID, msgs []*tasktypes.UserEventTaskPayload) error {
	eventIdToOpts := make(map[uuid.UUID]v1.EventTriggerOpts)

	for _, msg := range msgs {
		if msg.WasProcessedLocally {
			continue
		}

		opt := v1.EventTriggerOpts{
			ExternalId:            msg.EventExternalId,
			SeenAt:                msg.EventSeenAt,
			Key:                   msg.EventKey,
			Data:                  msg.EventData,
			AdditionalMetadata:    msg.EventAdditionalMetadata,
			Priority:              msg.EventPriority,
			Scope:                 msg.EventScope,
			TriggeringWebhookName: msg.TriggeringWebhookName,
			PayloadReferenceId:    msg.PayloadReferenceId,
		}

		eventIdToOpts[msg.EventExternalId] = opt
	}

	// every event in the batch was already triggered by the ingestor: TriggerFromEvents
	// would open a transaction and run the whole trigger lookup for zero events
	if len(eventIdToOpts) == 0 {
		return nil
	}

	return tc.tw.TriggerFromEvents(ctx, tenantId, eventIdToOpts)
}

// handleProcessUserEventMatches is responsible for signaling or creating tasks based on user event matches.
func (tc *TasksControllerImpl) handleProcessUserEventMatches(ctx context.Context, tenantId uuid.UUID, payloads []*tasktypes.UserEventTaskPayload) error {
	return tc.processUserEventMatches(ctx, tenantId, payloads)
}

// handleProcessEventTrigger is responsible for inserting tasks into the database based on event triggers.
func (tc *TasksControllerImpl) handleProcessInternalEvents(ctx context.Context, tenantId uuid.UUID, payloads [][]byte) error {
	ctx, span := telemetry.NewSpan(ctx, "TasksControllerImpl.handleProcessInternalEvents")
	defer span.End()

	telemetry.WithAttributes(span, telemetry.AttributeKV{Key: "tenant.id", Value: tenantId})

	msgs := msgqueue.JSONConvert[v1.InternalTaskEvent](payloads)

	return tc.processInternalEvents(ctx, tenantId, msgs)
}

// handleProcessEventTrigger is responsible for inserting tasks into the database based on event triggers.
func (tc *TasksControllerImpl) handleProcessTaskTrigger(ctx context.Context, tenantId uuid.UUID, payloads [][]byte) error {
	_, err := tc.tw.TriggerFromWorkflowNames(ctx, tenantId, msgqueue.JSONConvert[v1.WorkflowNameTriggerOpts](payloads))
	return err
}

// handleProcessDurableRunTrigger triggers child tasks / dags from durable run triggers (pretty similar to handleProcessTaskTrigger).
func (tc *TasksControllerImpl) handleProcessDurableRunTrigger(ctx context.Context, tenantId uuid.UUID, payloads [][]byte) error {
	msgs := msgqueue.JSONConvert[tasktypes.DurableRunTriggerMessage](payloads)

	tasks := make([]v1.TriggerPendingRunEntriesOpt, 0, len(msgs))

	for _, msg := range msgs {
		task := &sqlcv1.FlattenExternalIdsRow{
			ID:         msg.DurableTaskId,
			InsertedAt: msg.DurableTaskInsertedAt,
			ExternalID: msg.DurableTaskExternalId,
		}

		pending := make([]v1.PendingDurableRunTrigger, len(msg.Entries))

		for i, e := range msg.Entries {
			pending[i] = v1.PendingDurableRunTrigger{
				NodeId:      e.NodeId,
				BranchId:    e.BranchId,
				TriggerOpts: e.TriggerOpts,
			}
		}

		tasks = append(tasks, v1.TriggerPendingRunEntriesOpt{
			Task:        task,
			PendingRuns: pending,
		})
	}

	createdTasks, createdDags, celFailures, err := tc.repov1.DurableEvents().TriggerPendingRunEntries(ctx, tenantId, tasks)

	if errors.Is(err, v1.ErrResourceExhausted) {
		tc.l.Warn().Ctx(ctx).Str("tenantId", tenantId.String()).Msg("resource exhausted while triggering pending durable run entries. Not retrying")

		return nil
	}

	if err != nil {
		return fmt.Errorf("failed to trigger pending durable run entries: %w", err)
	}

	if len(createdTasks) > 0 || len(createdDags) > 0 {
		if sigErr := tc.signaler.SignalCreated(ctx, tenantId, createdTasks, createdDags); sigErr != nil {
			tc.l.Error().Ctx(ctx).Err(sigErr).Msg("failed to signal created tasks/DAGs for durable run trigger")
		}
	}

	if len(celFailures) > 0 {
		if sigErr := tc.signaler.SignalCELEvaluationFailures(ctx, tenantId, celFailures); sigErr != nil {
			tc.l.Error().Ctx(ctx).Err(sigErr).Msg("failed to signal CEL evaluation failures for durable run trigger")
		}
	}

	return nil
}

func (tc *TasksControllerImpl) handlePauseWorkflow(ctx context.Context, tenantId uuid.UUID, payloads [][]byte) error {
	msgs := msgqueue.JSONConvert[tasktypes.TogglePauseWorkflowPayload](payloads)

	newlyPausedWorkflows := make([]uuid.UUID, 0)
	newlyUnpausedWorkflows := make([]uuid.UUID, 0)

	for _, msg := range msgs {
		if msg.IsPaused {
			newlyPausedWorkflows = append(newlyPausedWorkflows, msg.WorkflowID)
		} else {
			newlyUnpausedWorkflows = append(newlyUnpausedWorkflows, msg.WorkflowID)
		}
	}

	if err := tc.repov1.Workflows().MovePausedWorkflowQueueItems(ctx, tenantId, newlyPausedWorkflows); err != nil {
		return fmt.Errorf("failed to move newly paused workflows: %w", err)
	}

	queueNames, concurrencyStrategyIds, err := tc.repov1.Workflows().RequeuePausedWorkflowQueueItems(ctx, tenantId, newlyUnpausedWorkflows)

	if err != nil {
		return fmt.Errorf("failed to requeued tasks for newly unpaused workflows: %w", err)
	}

	if len(queueNames) > 0 || len(concurrencyStrategyIds) > 0 {
		if err := tc.notifySchedulerOfRequeuedItems(ctx, tenantId, queueNames, concurrencyStrategyIds); err != nil {
			tc.l.Error().Ctx(ctx).Err(err).Msg("failed to notify scheduler after unpausing workflows")
		}
	}

	return nil
}

func (tc *TasksControllerImpl) handleRateLimitPausesChanged(ctx context.Context, tenantId uuid.UUID, payloads [][]byte) error {
	msgs := msgqueue.JSONConvert[tasktypes.RateLimitPausesChangedPayload](payloads)
	statuses := enumerables.Map[*tasktypes.RateLimitPausesChangedPayload, bool](msgs, func(x *tasktypes.RateLimitPausesChangedPayload) bool {
		return x.Paused
	})

	if enumerables.Any(statuses, true) {
		if err := tc.repov1.RateLimit().HoldRateLimitPausedQueuedTasks(ctx, tenantId); err != nil {
			return fmt.Errorf("failed to hold tasks behind newly paused rate limits: %w", err)
		}
	}

	if enumerables.Any(statuses, false) {
		if err := tc.requeueItemsForExpiredRateLimitPauses(ctx, tenantId); err != nil {
			return err
		}
	}

	return nil
}

func (tc *TasksControllerImpl) notifySchedulerOfRequeuedItems(ctx context.Context, tenantId uuid.UUID, queueNames []string, concurrencyStrategyIds []int64) error {
	tenant, err := tc.repov1.Tenant().GetTenantByID(ctx, tenantId)

	if err != nil {
		return fmt.Errorf("could not get tenant for scheduler notification: %w", err)
	}

	if !tenant.SchedulerPartitionId.Valid {
		return nil
	}

	msg, err := msgqueue.NewTenantMessage(
		tenantId,
		msgqueue.MsgIDCheckTenantQueue,
		true,
		false,
		tasktypes.CheckTenantQueuesPayload{
			QueueNames:  queueNames,
			StrategyIds: concurrencyStrategyIds,
		},
	)

	if err != nil {
		return fmt.Errorf("failed to build check-tenant-queue message for queues %v: %w", queueNames, err)
	}

	if err := tc.pubsub.Pub(ctx, msgqueue.SchedulerPartitionTopic(tenant.SchedulerPartitionId.String), msg); err != nil {
		return fmt.Errorf("failed to notify scheduler for queues %v: %w", queueNames, err)
	}

	return nil
}

// processUserEventMatches looks for user event matches
func (tc *TasksControllerImpl) processUserEventMatches(ctx context.Context, tenantId uuid.UUID, events []*tasktypes.UserEventTaskPayload) error {
	candidateMatches := make([]v1.CandidateEventMatch, 0, len(events))

	for _, event := range events {
		candidateMatches = append(candidateMatches, v1.CandidateEventMatch{
			ID:             event.EventExternalId,
			EventTimestamp: time.Now(),
			// NOTE: the event type of the V1TaskEvent is the event key for the match condition
			Key:          event.EventKey,
			ResourceHint: event.EventScope,
			Data:         event.EventData,
		})
	}

	matchResult, err := tc.repov1.Matches().ProcessUserEventMatches(ctx, tenantId, candidateMatches)

	if err != nil {
		return fmt.Errorf("could not process user event matches: %w", err)
	}

	if len(matchResult.CreatedTasks) > 0 {
		err = tc.signaler.SignalTasksCreated(ctx, tenantId, matchResult.CreatedTasks)

		if err != nil {
			return fmt.Errorf("could not signal created tasks: %w", err)
		}
	}

	if len(matchResult.SatisfiedDurableEventLogEntries) > 0 {
		if err := tc.processSatisfiedEventLogEntry(ctx, tenantId, matchResult.SatisfiedDurableEventLogEntries); err != nil {
			tc.l.Error().Err(err).Msg("could not process satisfied entries")
		}
	}

	return nil
}

func (tc *TasksControllerImpl) processInternalEvents(ctx context.Context, tenantId uuid.UUID, events []*v1.InternalTaskEvent) error {
	candidateMatches := make([]v1.CandidateEventMatch, 0)

	for _, event := range events {
		resourceHint := event.TaskExternalID.String()
		candidateMatches = append(candidateMatches, v1.CandidateEventMatch{
			ID:             uuid.New(),
			EventTimestamp: time.Now(),
			// NOTE: the event type of the V1TaskEvent is the event key for the match condition
			Key:          string(event.EventType),
			Data:         event.Data,
			ResourceHint: &resourceHint,
		})
	}

	matchResult, err := tc.repov1.Matches().ProcessInternalEventMatches(ctx, tenantId, candidateMatches)

	if err != nil {
		return fmt.Errorf("could not process internal event matches: %w", err)
	}

	if len(matchResult.CreatedTasks) > 0 {
		err = tc.signaler.SignalTasksCreated(ctx, tenantId, matchResult.CreatedTasks)

		if err != nil {
			return fmt.Errorf("could not signal created tasks: %w", err)
		}
	}

	if len(matchResult.ReplayedTasks) > 0 {
		err = tc.signaler.SignalTasksReplayedFromMatch(ctx, tenantId, matchResult.ReplayedTasks)

		if err != nil {
			return fmt.Errorf("could not signal replayed tasks: %w", err)
		}
	}

	if len(matchResult.SatisfiedDurableEventLogEntries) > 0 {
		if err := tc.processSatisfiedEventLogEntry(ctx, tenantId, matchResult.SatisfiedDurableEventLogEntries); err != nil {
			tc.l.Error().Err(err).Msg("could not process satisfied entries")
		}
	}

	return nil
}

func (tc *TasksControllerImpl) clampRetryAfter(retryAfterMs *int64) *time.Duration {
	if retryAfterMs == nil {
		return nil
	}

	// cap in milliseconds first, since large values overflow time.Duration
	limitMs := math.MaxInt64 / int64(time.Millisecond)

	if tc.maxRetryAfter > 0 {
		limitMs = tc.maxRetryAfter.Milliseconds()
	}

	d := time.Duration(min(max(*retryAfterMs, 0), limitMs)) * time.Millisecond

	return &d
}

func (tc *TasksControllerImpl) pubRetryEvent(ctx context.Context, tenantId uuid.UUID, task v1.RetriedTask) error {
	taskId := task.Id

	retryMsg := fmt.Sprintf("This is retry number %d.", task.AppRetryCount)

	if task.RetryAfter != nil {
		retryDur := time.Until(*task.RetryAfter).Round(time.Millisecond)
		retryMsg = fmt.Sprintf("%s The task requested a retry in %s (%s).", retryMsg, retryDur.String(), task.RetryAfter.Format(time.RFC3339))
	} else if task.RetryBackoffFactor.Valid && task.RetryMaxBackoff.Valid {
		maxBackoffSeconds := int(task.RetryMaxBackoff.Int32)
		backoffFactor := task.RetryBackoffFactor.Float64

		// compute the backoff duration
		durationMilliseconds := 1000 * min(float64(maxBackoffSeconds), math.Pow(backoffFactor, float64(task.AppRetryCount)))
		retryDur := time.Duration(int(durationMilliseconds)) * time.Millisecond
		retryTime := time.Now().Add(retryDur)

		retryMsg = fmt.Sprintf("%s Retrying in %s (%s).", retryMsg, retryDur.String(), retryTime.Format(time.RFC3339))
	}

	olapMsg, err := tasktypes.MonitoringEventMessageFromInternal(
		tenantId,
		tasktypes.CreateMonitoringEventPayload{
			TaskId:         taskId,
			RetryCount:     task.RetryCount,
			EventType:      enums.V1EventTypeOlapRETRYING,
			EventTimestamp: time.Now(),
			EventMessage:   retryMsg,
		},
	)

	if err != nil {
		return fmt.Errorf("could not create monitoring event message: %w", err)
	}

	err = tc.pubBuffer.Pub(
		ctx,
		msgqueue.OLAP_QUEUE,
		olapMsg,
		false,
	)

	if err != nil {
		return fmt.Errorf("could not publish monitoring event message: %w", err)
	}

	// delayed retries are marked QUEUED when their retry queue item is processed
	if !task.RetryBackoffFactor.Valid && task.RetryAfter == nil {
		olapMsg, err = tasktypes.MonitoringEventMessageFromInternal(
			tenantId,
			tasktypes.CreateMonitoringEventPayload{
				TaskId:         taskId,
				RetryCount:     task.RetryCount,
				EventType:      enums.V1EventTypeOlapQUEUED,
				EventTimestamp: time.Now(),
			},
		)

		if err != nil {
			return fmt.Errorf("could not create monitoring event message: %w", err)
		}

		err = tc.pubBuffer.Pub(
			ctx,
			msgqueue.OLAP_QUEUE,
			olapMsg,
			false,
		)

		if err != nil {
			return fmt.Errorf("could not publish monitoring event message: %w", err)
		}
	}

	return nil
}
