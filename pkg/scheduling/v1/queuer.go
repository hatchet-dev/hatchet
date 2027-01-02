package v1

import (
	"context"
	"encoding/json"
	"maps"
	"math/rand/v2"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/internal/enumerables"
	"github.com/hatchet-dev/hatchet/pkg/integrations/metrics/prometheus"
	"github.com/hatchet-dev/hatchet/pkg/logger"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

const (
	// queuePollInterval is the base polling interval for a queue loop.
	queuePollInterval = 1 * time.Second

	// emptyPollsBeforeBackoff is the number of consecutive timer polls which return no queue items
	// before the loop starts backing off. Enqueues wake the loop immediately via notifyQueueCh,
	// so backing off only delays polls of queues with no work.
	emptyPollsBeforeBackoff = 3

	// maxQueuePollInterval caps the backed-off polling interval.
	maxQueuePollInterval = 30 * time.Second
)

type Queuer struct {
	repo       v1.QueueRepository
	optimistic v1.OptimisticSchedulingRepository
	tenantId   uuid.UUID
	queueName  string

	promGate *prometheus.Gate

	l *zerolog.Logger

	s *Scheduler

	lastReplenished *time.Time

	// nextRateLimitRequeueAt (unix nanos) is the earliest tick that runs the rate-limited
	// requeue: the next parked refill time when it is within queuePollInterval, otherwise
	// one queuePollInterval, so the requeue does not run on every notify
	nextRateLimitRequeueAt atomic.Int64

	limit int

	resultsCh chan<- *QueueResults

	// onBatched receives queue items once they are committed to the batched queue, so the
	// tenant manager can start a batch scheduler for their step. May be nil.
	onBatched func([]*sqlcv1.V1QueueItem)

	// notifyQueueCh carries wake-ups to loopQueue. Its buffer of one is the coalescing
	// state: queue drops a wake-up only while one is already buffered, and the tick that
	// consumes the buffered one refills after the drop, so it sees everything the dropped
	// wake-up was about.
	notifyQueueCh chan map[string]string

	cleanup func()

	// shutdownGuard admits and counts flushes, which commit and send to resultsCh
	shutdownGuard *shutdownGuard

	isCleanedUp bool

	unackedMu rwMutex
	unacked   map[int64]struct{}

	unassigned   map[int64]*sqlcv1.V1QueueItem
	unassignedMu mutex

	// unassignedCount mirrors len(unassigned) so it can be read without unassignedMu,
	// which a refill holds across its database read.
	unassignedCount atomic.Int64

	// delayedWakePending is set for the whole wait of a queueAfter wake, so a second
	// request during that wait does not start another one.
	delayedWakePending atomic.Bool

	// only accessed from the loopQueue goroutine
	consecutiveEmptyPolls               int
	earliestRateLimitRefillAt           time.Time
	earliestUnassignedScheduleTimeoutAt time.Time
}

// nextPollInterval returns the duration until the next poll of the queue. The interval doubles
// for every consecutive empty poll beyond emptyPollsBeforeBackoff (capped at
// maxQueuePollInterval), and always includes up to 50% random jitter. Jitter prevents queue
// loops created in the same batch (e.g. on lease acquisition or after a cron sweep touches many
// queues at once) from staying phase-locked and stampeding the connection pool in bursts.
func (q *Queuer) nextPollInterval() time.Duration {
	interval := queuePollInterval

	if q.consecutiveEmptyPolls > emptyPollsBeforeBackoff {
		shift := q.consecutiveEmptyPolls - emptyPollsBeforeBackoff

		// 2^5 = 32x already exceeds any reasonable cap; avoid overflow on long idle streaks
		if shift > 5 {
			shift = 5
		}

		interval = queuePollInterval << shift

		if interval > maxQueuePollInterval {
			interval = maxQueuePollInterval
		}
	}

	jitteredInterval := interval + rand.N(interval/2) //nolint:gosec

	for _, deadline := range []time.Time{q.earliestRateLimitRefillAt, q.earliestUnassignedScheduleTimeoutAt} {
		if !deadline.IsZero() {
			jitteredInterval = min(jitteredInterval, max(time.Until(deadline), queuePollInterval))
		}
	}

	return jitteredInterval
}

func newQueuer(conf *sharedConfig, tenantId uuid.UUID, queueName string, s *Scheduler, resultsCh chan<- *QueueResults, onBatched func([]*sqlcv1.V1QueueItem)) *Queuer {
	defaultLimit := 100

	if conf.singleQueueLimit > 0 {
		defaultLimit = conf.singleQueueLimit
	}

	queueRepo := conf.repo.QueueFactory().NewQueue(tenantId, queueName)

	notifyQueueCh := make(chan map[string]string, 1)

	queueLogger := conf.l.With().
		Str("tenant_id", tenantId.String()).
		Str("queue_name", queueName).
		Logger()

	q := &Queuer{
		repo:          queueRepo,
		optimistic:    conf.repo.Optimistic(),
		tenantId:      tenantId,
		queueName:     queueName,
		promGate:      conf.promGate,
		shutdownGuard: conf.shutdownGuard,
		l:             &queueLogger,
		s:             s,
		limit:         defaultLimit,
		resultsCh:     resultsCh,
		onBatched:     onBatched,
		notifyQueueCh: notifyQueueCh,
		unackedMu:     newRWMu(&queueLogger),
		unacked:       make(map[int64]struct{}),
		unassigned:    make(map[int64]*sqlcv1.V1QueueItem),
		unassignedMu:  newMu(&queueLogger),
	}

	ctx, cancel := context.WithCancel(context.Background())
	cleanupMu := sync.Mutex{}
	q.cleanup = func() {
		cleanupMu.Lock()
		defer cleanupMu.Unlock()

		if q.isCleanedUp {
			return
		}

		q.isCleanedUp = true
		cancel()

		queueRepo.Cleanup()
	}

	go q.loopQueue(ctx)

	return q
}

func (q *Queuer) Cleanup() {
	q.cleanup()
}

// queue wakes loopQueue. It never blocks: when a wake-up is already buffered the new one
// is dropped, which is safe because the buffered one has not been consumed yet, so the tick
// it starts refills after this call returns.
func (q *Queuer) queue(ctx context.Context) {
	telemetryCtx, span := telemetry.NewSpan(ctx, "notify-queue")
	defer span.End()

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "tenant.id", Value: q.tenantId.String()},
		telemetry.AttributeKV{Key: "queue.name", Value: q.queueName},
	)

	select {
	case q.notifyQueueCh <- telemetry.GetCarrier(telemetryCtx):
	default:
	}
}

// queueAfter wakes loopQueue after delay. A queuer with a delayed wake already pending
// keeps that one, so overlapping callers cost a single poll.
func (q *Queuer) queueAfter(ctx context.Context, delay time.Duration) {
	if !q.delayedWakePending.CompareAndSwap(false, true) {
		return
	}

	time.AfterFunc(delay, func() {
		q.delayedWakePending.Store(false)
		q.queue(ctx)
	})
}

func (q *Queuer) hasUnassigned() bool {
	return q.unassignedCount.Load() > 0
}

func (q *Queuer) loopQueue(ctx context.Context) {
	timer := time.NewTimer(q.nextPollInterval())
	defer timer.Stop()

	resetTimer := func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}

		timer.Reset(q.nextPollInterval())
	}

	q.l.Debug().Ctx(ctx).Int("limit", q.limit).Msg("starting queue loop")

	for {
		var carrier map[string]string
		isTimerPoll := false

		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			isTimerPoll = true
		case carrier = <-q.notifyQueueCh:
		}

		// anything that changes worker capacity from here on may happen while this
		// tick's misses are unacked, so we track this and requeue if the epoch changes
		prevEpoch := q.s.capacityEpochNow()

		// reset the timer immediately so early `continue` paths below can't stall the loop; it is
		// reset again after assignment once the empty-poll streak is known
		resetTimer()

		q.l.Debug().Ctx(ctx).Msg("queue loop tick")

		prometheus.QueueInvocations.Inc()
		if q.promGate.Enabled(ctx, q.tenantId) {
			prometheus.TenantQueueInvocations.WithLabelValues(q.tenantId.String()).Inc()
		}

		ctx, span := telemetry.NewSpanWithCarrier(ctx, "queue", carrier)

		telemetry.WithAttributes(span,
			telemetry.AttributeKV{Key: "queue.name", Value: q.queueName},
			telemetry.AttributeKV{Key: "tenant.id", Value: q.tenantId.String()},
		)

		start := time.Now()
		checkpoint := start

		q.requeueRateLimitedItems(ctx)

		qis, err := q.refillQueue(ctx)

		if err != nil {
			span.RecordError(err)
			span.End()

			logger.ShutdownAware(ctx, q.l, err, zerolog.ErrorLevel).Ctx(ctx).Err(err).Msg("error refilling queue")

			continue
		}

		q.l.Debug().Ctx(ctx).Int("refilled_items", len(qis)).Msg("refilled queue")
		telemetry.WithAttributes(span, telemetry.AttributeKV{Key: "queue.item_count", Value: len(qis)})

		// NOTE: we don't terminate early out of this loop because calling `tryAssign` is necessary
		// for calling the scheduling extensions.

		refillTime := time.Since(checkpoint)
		checkpoint = time.Now()

		rls, rlDefinitions, err := q.repo.GetTaskRateLimits(ctx, nil, qis)

		if err != nil {
			span.RecordError(err)
			span.End()

			logger.ShutdownAware(ctx, q.l, err, zerolog.ErrorLevel).Ctx(ctx).Err(err).Msg("error getting rate limits")

			q.unackedToUnassigned(qis)
			continue
		}

		q.s.rl.addDefinitions(rlDefinitions)

		rateLimitTime := time.Since(checkpoint)
		checkpoint = time.Now()

		stepIds := make([]uuid.UUID, 0, len(qis))
		taskIdToDesiredLabelsFromTrigger := make(map[int64][]*sqlcv1.GetDesiredLabelsRow)

		for _, qi := range qis {
			stepIds = append(stepIds, qi.StepID)

			if len(qi.DesiredWorkerLabel) > 0 {
				var desiredLabels []*sqlcv1.GetDesiredLabelsRow

				err = json.Unmarshal(qi.DesiredWorkerLabel, &desiredLabels)

				if err != nil {
					q.l.Error().Ctx(ctx).Err(err).Int64("queue_item_id", qi.ID).Msg("error unmarshalling desired worker labels for queue item")
				}

				taskIdToDesiredLabelsFromTrigger[qi.TaskID] = desiredLabels
			}
		}

		labels, err := q.repo.GetDesiredLabels(ctx, nil, stepIds)

		if err != nil {
			span.RecordError(err)
			span.End()

			logger.ShutdownAware(ctx, q.l, err, zerolog.ErrorLevel).Ctx(ctx).Err(err).Msg("error getting desired labels")

			q.unackedToUnassigned(qis)
			continue
		}

		desiredLabelsTime := time.Since(checkpoint)
		checkpoint = time.Now()

		batchConfigs, err := q.repo.GetStepBatchConfigs(ctx, nil, stepIds)

		if err != nil {
			span.RecordError(err)
			span.End()

			logger.ShutdownAware(ctx, q.l, err, zerolog.ErrorLevel).Err(err).Msg("error getting batch configs")

			q.unackedToUnassigned(qis)
			continue
		}

		batchConfigTime := time.Since(checkpoint)
		checkpoint = time.Now()

		stepRequests, err := q.repo.GetStepSlotRequests(ctx, nil, stepIds)

		if err != nil {
			span.RecordError(err)
			span.End()

			logger.ShutdownAware(ctx, q.l, err, zerolog.ErrorLevel).Ctx(ctx).Err(err).Msg("error getting step slot requests")

			q.unackedToUnassigned(qis)
			continue
		}

		getSlotRequestsTime := time.Since(checkpoint)
		checkpoint = time.Now()

		assignCh := q.s.tryAssign(ctx, qis, labels, stepRequests, rls, taskIdToDesiredLabelsFromTrigger, batchConfigs)
		count := 0

		countMu := sync.Mutex{}
		wg := sync.WaitGroup{}

		startingQiLength := len(qis)
		processedQiLength := 0
		unassignedReturned := 0

		isEmptyPoll := true
		q.earliestUnassignedScheduleTimeoutAt = time.Time{}

		for r := range assignCh {
			isEmptyPoll = isEmptyPoll && r.canWaitForRestoredCapacity()

			for _, qi := range r.unassigned {
				scheduleTimeoutAt := qi.ScheduleTimeoutAt.Time

				if !scheduleTimeoutAt.IsZero() && (q.earliestUnassignedScheduleTimeoutAt.IsZero() || scheduleTimeoutAt.Before(q.earliestUnassignedScheduleTimeoutAt)) {
					q.earliestUnassignedScheduleTimeoutAt = scheduleTimeoutAt
				}
			}

			wg.Add(1)

			// asynchronously flush to database
			go func(ar *assignResults) {
				defer wg.Done()

				// The flush commits, so it registers with the shutdown guard first. Once
				// the pool drains its results it is refused, and its items stay queued for
				// another scheduler. An admitted flush is not cancelled with the loop (a
				// write cancelled while it commits can fail with its assignments in the
				// database, and then no result is sent for them), and the drain waits for
				// its result.
				if !q.shutdownGuard.register() {
					return
				}

				defer q.shutdownGuard.unregister()

				startFlush := time.Now()

				numFlushed := q.flushToDatabase(context.WithoutCancel(ctx), ar)

				countMu.Lock()
				count += numFlushed
				unassignedReturned += len(ar.unassigned)
				processedQiLength += len(ar.assigned) + len(ar.buffered) + len(ar.batched) + len(ar.unassigned) + len(ar.schedulingTimedOut) + len(ar.rateLimited) + len(ar.rateLimitedToMove)
				countMu.Unlock()

				if sinceStart := time.Since(startFlush); sinceStart > 100*time.Millisecond {
					q.l.Warn().Ctx(ctx).Msgf("flushing items to database took longer than 100ms (%d items in %s)", numFlushed, time.Since(startFlush))
				}

				tenantMetricsEnabled := q.promGate.Enabled(ctx, q.tenantId)

				var workflowNames map[uuid.UUID]string

				if tenantMetricsEnabled {
					workflowIds := make([]uuid.UUID, 0, len(ar.assigned))
					seen := make(map[uuid.UUID]struct{}, len(ar.assigned))

					for _, assignedItem := range ar.assigned {
						qi := assignedItem.QueueItem

						if qi.RetryCount != 0 || !qi.TaskInsertedAt.Valid {
							continue
						}

						if _, ok := seen[qi.WorkflowID]; !ok {
							seen[qi.WorkflowID] = struct{}{}
							workflowIds = append(workflowIds, qi.WorkflowID)
						}
					}

					for _, qi := range ar.schedulingTimedOut {
						if _, ok := seen[qi.WorkflowID]; !ok {
							seen[qi.WorkflowID] = struct{}{}
							workflowIds = append(workflowIds, qi.WorkflowID)
						}
					}

					var err error
					workflowNames, err = q.repo.ListWorkflowNamesByIds(ctx, workflowIds)

					if err != nil {
						q.l.Warn().Err(err).Msg("could not list workflow names for metric labels")
					}

					if workflowNames == nil {
						workflowNames = make(map[uuid.UUID]string, len(workflowIds))
					}

					// an unresolved workflow id (deleted workflow, failed lookup) gets an
					// explicit label rather than merging into an empty workflow_name
					for _, id := range workflowIds {
						if _, ok := workflowNames[id]; !ok {
							workflowNames[id] = "unknown"
						}
					}
				}

				if numFlushed > 0 {
					now := time.Now()

					for _, assignedItem := range ar.assigned {
						prometheus.AssignedTasks.Inc()
						if tenantMetricsEnabled {
							prometheus.TenantAssignedTasks.WithLabelValues(q.tenantId.String()).Inc()
						}

						qi := assignedItem.QueueItem

						// we only track queue times if this is the first retry, because the TaskInsertedAt will
						// match the time the first queue item was created. we should eventually write an InsertedAt
						// column to the queue item table to track this better.
						if qi.RetryCount != 0 || !qi.TaskInsertedAt.Valid {
							continue
						}

						prometheus.QueuedToAssigned.Inc()
						if tenantMetricsEnabled {
							prometheus.TenantQueuedToAssigned.WithLabelValues(q.tenantId.String()).Inc()
							prometheus.TenantQueuedToAssignedByWorkflowCounter.WithLabelValues(q.tenantId.String(), workflowNames[qi.WorkflowID]).Inc()
						}

						timeInQueueSeconds := now.Sub(qi.TaskInsertedAt.Time).Seconds()

						if timeInQueueSeconds > 0 {
							prometheus.QueuedToAssignedTimeBuckets.Observe(timeInQueueSeconds)
							if tenantMetricsEnabled {
								prometheus.TenantQueuedToAssignedTimeBuckets.WithLabelValues(q.tenantId.String()).Observe(timeInQueueSeconds)
								prometheus.TenantQueuedToAssignedTimeByWorkflowBuckets.WithLabelValues(q.tenantId.String(), workflowNames[qi.WorkflowID]).Observe(timeInQueueSeconds)
							}
						}
					}
				}

				for _, qi := range ar.schedulingTimedOut {
					prometheus.SchedulingTimedOut.Inc()
					if tenantMetricsEnabled {
						prometheus.TenantSchedulingTimedOut.WithLabelValues(q.tenantId.String()).Inc()
						prometheus.TenantSchedulingTimedOutByWorkflowCounter.WithLabelValues(q.tenantId.String(), workflowNames[qi.WorkflowID]).Inc()
					}
				}

				for range ar.rateLimited {
					prometheus.RateLimited.Inc()
					if tenantMetricsEnabled {
						prometheus.TenantRateLimited.WithLabelValues(q.tenantId.String()).Inc()
					}
				}
			}(r)
		}

		assignTime := time.Since(checkpoint)
		elapsed := time.Since(start)

		if elapsed > 100*time.Millisecond {
			q.l.Warn().Ctx(ctx).Dur(
				"refill_time", refillTime,
			).Dur(
				"rate_limit_time", rateLimitTime,
			).Dur(
				"desired_labels_time", desiredLabelsTime,
			).Dur(
				"get_slot_requests_time", getSlotRequestsTime,
			).Dur(
				"batch_config_time", batchConfigTime,
			).Dur(
				"assign_time", assignTime,
			).Dur("elapsed", elapsed).Int("item_count", len(qis)).Msg("queue processing took longer than 100ms")
		}

		// A burst of wake-ups can read the queue many times within milliseconds, so only polls
		// started by the timer count towards the backoff. ListQueueItems can miss an item that
		// commits late, and relies on the next polls coming soon to find it.
		if !isEmptyPoll {
			q.consecutiveEmptyPolls = 0
		} else if isTimerPoll {
			q.consecutiveEmptyPolls++
		}

		resetTimer()

		// if we processed all queue items, queue again
		prevQis := qis

		go func(originalStart time.Time) { // #nosec G118 -- background re-queue loop, intentionally decoupled from any single request's context
			wg.Wait()
			span.End()

			countMu.Lock()
			if len(prevQis) > 0 && count == len(prevQis) {
				q.queue(context.Background())
			} else if unassignedReturned > 0 && q.s.isWorkerCapacityUpdated(prevEpoch) {
				// we might have missed a capacity update while trying to assign slots, so we requeue
				// again
				q.queue(ctx)
			}

			if startingQiLength != processedQiLength {
				q.l.Error().Ctx(ctx).Int("starting", startingQiLength).Int("processed", processedQiLength).Msg("queue items processed mismatch")
			}

			countMu.Unlock()

			if sinceStart := time.Since(originalStart); sinceStart > 100*time.Millisecond {
				q.l.Warn().Ctx(ctx).Dur(
					"duration", sinceStart,
				).Int("item_count", len(prevQis)).Msg("queue took longer than 100ms to process and flush items")
			}
		}(start)
	}
}

// requeueRateLimitedItems moves due rate-limited items back into the queue once
// nextRateLimitRequeueAt has passed, then schedules the next run: the earliest parked refill
// time if it falls within queuePollInterval, otherwise one queuePollInterval from now.
func (q *Queuer) requeueRateLimitedItems(ctx context.Context) {
	now := time.Now()

	if now.UnixNano() < q.nextRateLimitRequeueAt.Load() {
		return
	}

	next := now.Add(queuePollInterval)

	nextRequeueAfter, err := q.repo.RequeueRateLimitedItems(ctx, q.tenantId, q.queueName)

	if err != nil {
		logger.ShutdownAware(ctx, q.l, err, zerolog.ErrorLevel).Ctx(ctx).Err(err).Msg("error requeuing rate limited items")
	} else if nextRequeueAfter == nil {
		q.earliestRateLimitRefillAt = time.Time{}
	} else {
		q.earliestRateLimitRefillAt = *nextRequeueAfter

		if nextRequeueAfter.Before(next) {
			next = *nextRequeueAfter
		}
	}

	q.nextRateLimitRequeueAt.Store(next.UnixNano())
}

func (q *Queuer) refillQueue(ctx context.Context) ([]*sqlcv1.V1QueueItem, error) {
	q.unackedMu.Lock()
	defer q.unackedMu.Unlock()

	q.unassignedMu.Lock()
	defer q.unassignedMu.Unlock()

	curr := make([]*sqlcv1.V1QueueItem, 0, len(q.unassigned))

	for _, qi := range q.unassigned {
		curr = append(curr, qi)
	}

	// determine whether we need to replenish with the following cases:
	// - we last replenished more than 1 second ago
	// - if we hold fewer unassigned items than the limit, we always attempt to replenish
	replenish := false

	if len(curr) < q.limit {
		replenish = true
	} else if q.lastReplenished != nil {
		if time.Since(*q.lastReplenished) > 990*time.Millisecond {
			replenish = true
		}
	}

	if replenish {
		now := time.Now()
		q.lastReplenished = &now
		limit := 2 * q.limit

		var err error
		curr, err = q.repo.ListQueueItems(ctx, limit)

		if err != nil {
			return nil, err
		}

		// Drop unassigned items this read didn't return. Either their rows left the table outside
		// this queuer (for example, the task was cancelled), or they rank below the read and come
		// back once a read includes them.
		inRead := make(map[int64]struct{}, len(curr))

		for _, qi := range curr {
			inRead[qi.ID] = struct{}{}
		}

		maps.DeleteFunc(q.unassigned, func(id int64, _ *sqlcv1.V1QueueItem) bool {
			_, ok := inRead[id]
			return !ok
		})

		q.unassignedCount.Store(int64(len(q.unassigned)))
	}

	newCurr := enumerables.Filter(curr, func(qi *sqlcv1.V1QueueItem) bool {
		return !enumerables.HasKey(q.unacked, qi.ID)
	})

	// add all newCurr to unacked so we don't assign them again
	for _, qi := range newCurr {
		q.unacked[qi.ID] = struct{}{}
	}

	sort.Slice(newCurr, func(i, j int) bool {
		if newCurr[i].Priority == newCurr[j].Priority {
			return newCurr[i].ID < newCurr[j].ID
		}
		return newCurr[i].Priority > newCurr[j].Priority
	})

	return newCurr, nil
}

func (q *Queuer) ack(r *assignResults) {
	q.unackedMu.Lock()
	defer q.unackedMu.Unlock()

	q.unassignedMu.Lock()
	defer q.unassignedMu.Unlock()

	for _, assignedItem := range r.assigned {
		delete(q.unacked, assignedItem.QueueItem.ID)
		delete(q.unassigned, assignedItem.QueueItem.ID)
	}

	for _, bufferedItem := range r.buffered {
		if bufferedItem == nil || bufferedItem.QueueItem == nil {
			continue
		}

		delete(q.unacked, bufferedItem.QueueItem.ID)
		delete(q.unassigned, bufferedItem.QueueItem.ID)
	}

	for _, batchedItem := range r.batched {
		if batchedItem == nil || batchedItem.qi == nil {
			continue
		}

		delete(q.unacked, batchedItem.qi.ID)
		delete(q.unassigned, batchedItem.qi.ID)
	}

	for _, unassignedItem := range r.unassigned {
		delete(q.unacked, unassignedItem.ID)
		q.unassigned[unassignedItem.ID] = unassignedItem
	}

	for _, schedulingTimedOutItem := range r.schedulingTimedOut {
		delete(q.unacked, schedulingTimedOutItem.ID)
		delete(q.unassigned, schedulingTimedOutItem.ID)
	}

	for _, rateLimitedItemToMove := range r.rateLimitedToMove {
		delete(q.unacked, rateLimitedItemToMove.qi.ID)
		delete(q.unassigned, rateLimitedItemToMove.qi.ID)
	}

	for _, rateLimitedItem := range r.rateLimited {
		delete(q.unacked, rateLimitedItem.qi.ID)
		q.unassigned[rateLimitedItem.qi.ID] = rateLimitedItem.qi
	}

	q.unassignedCount.Store(int64(len(q.unassigned)))
}

func (q *Queuer) unackedToUnassigned(items []*sqlcv1.V1QueueItem) {
	q.unackedMu.Lock()
	defer q.unackedMu.Unlock()

	q.unassignedMu.Lock()
	defer q.unassignedMu.Unlock()

	for _, item := range items {
		delete(q.unacked, item.ID)
		q.unassigned[item.ID] = item
	}

	q.unassignedCount.Store(int64(len(q.unassigned)))
}

func (q *Queuer) flushToDatabase(ctx context.Context, r *assignResults) int {
	// no matter what, we always ack the items in the queuer
	defer q.ack(r)

	ctx, span := telemetry.NewSpan(ctx, "flush-to-database")
	defer span.End()

	itemCount := assignResultsItemCount(r)

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "tenant.id", Value: q.tenantId.String()},
		telemetry.AttributeKV{Key: "queue.name", Value: q.queueName},
		telemetry.AttributeKV{Key: "batch.item_count", Value: itemCount},
		telemetry.AttributeKV{Key: "batch.assigned", Value: len(r.assigned)},
		telemetry.AttributeKV{Key: "batch.unassigned", Value: len(r.unassigned)},
		telemetry.AttributeKV{Key: "batch.scheduling_timed_out", Value: len(r.schedulingTimedOut)},
		telemetry.AttributeKV{Key: "batch.rate_limited", Value: len(r.rateLimited)},
		telemetry.AttributeKV{Key: "batch.rate_limited_to_move", Value: len(r.rateLimitedToMove)},
	)

	begin := time.Now()

	q.l.Debug().
		Ctx(ctx).Int("assigned", len(r.assigned)).
		Int("buffered", len(r.buffered)).
		Int("batched", len(r.batched)).
		Int("unassigned", len(r.unassigned)).
		Int("scheduling_timed_out", len(r.schedulingTimedOut)).
		Msg("flushing to database")

	if len(r.assigned) == 0 && len(r.buffered) == 0 && len(r.batched) == 0 && len(r.unassigned) == 0 && len(r.schedulingTimedOut) == 0 && len(r.rateLimited) == 0 && len(r.rateLimitedToMove) == 0 {
		return 0
	}

	// bulk write to v1_buffer_queue_item table

	opts := &v1.AssignResults{
		Assigned:           make([]*v1.AssignedItem, 0, len(r.assigned)),
		Buffered:           make([]*v1.AssignedItem, 0, len(r.buffered)),
		Batched:            make([]*sqlcv1.V1QueueItem, 0, len(r.batched)),
		Unassigned:         r.unassigned,
		SchedulingTimedOut: r.schedulingTimedOut,
		RateLimited:        make([]*v1.RateLimitResult, 0, len(r.rateLimited)),
		RateLimitedToMove:  make([]*v1.RateLimitResult, 0, len(r.rateLimitedToMove)),
	}

	stepRunIdsToAcks := make(map[int64]int, len(r.assigned))

	for _, assignedItem := range r.assigned {
		stepRunIdsToAcks[assignedItem.QueueItem.TaskID] = assignedItem.AckId

		opts.Assigned = append(opts.Assigned, &v1.AssignedItem{
			WorkerId:  assignedItem.WorkerId,
			QueueItem: assignedItem.QueueItem,
		})
	}

	for _, bufferedItem := range r.buffered {
		if bufferedItem == nil {
			continue
		}

		opts.Buffered = append(opts.Buffered, &v1.AssignedItem{
			WorkerId:  bufferedItem.WorkerId,
			QueueItem: bufferedItem.QueueItem,
		})
	}

	for _, batchedItem := range r.batched {
		if batchedItem == nil || batchedItem.qi == nil {
			continue
		}

		opts.Batched = append(opts.Batched, batchedItem.qi)
	}

	for _, rateLimitedItem := range r.rateLimited {
		opts.RateLimited = append(opts.RateLimited, &v1.RateLimitResult{
			V1QueueItem:    rateLimitedItem.qi,
			ExceededKey:    rateLimitedItem.exceededKey,
			ExceededUnits:  rateLimitedItem.exceededUnits,
			ExceededVal:    rateLimitedItem.exceededVal,
			NextRefillAt:   rateLimitedItem.nextRefillAt,
			PausedUntil:    rateLimitedItem.pausedUntil,
			TaskId:         rateLimitedItem.qi.TaskID,
			TaskInsertedAt: rateLimitedItem.qi.TaskInsertedAt,
			RetryCount:     rateLimitedItem.qi.RetryCount,
		})
	}

	for _, rateLimitedItemToMove := range r.rateLimitedToMove {
		opts.RateLimitedToMove = append(opts.RateLimitedToMove, &v1.RateLimitResult{
			V1QueueItem:    rateLimitedItemToMove.qi,
			ExceededKey:    rateLimitedItemToMove.exceededKey,
			ExceededUnits:  rateLimitedItemToMove.exceededUnits,
			ExceededVal:    rateLimitedItemToMove.exceededVal,
			NextRefillAt:   rateLimitedItemToMove.nextRefillAt,
			PausedUntil:    rateLimitedItemToMove.pausedUntil,
			TaskId:         rateLimitedItemToMove.qi.TaskID,
			TaskInsertedAt: rateLimitedItemToMove.qi.TaskInsertedAt,
			RetryCount:     rateLimitedItemToMove.qi.RetryCount,
		})
	}

	var succeeded []*v1.AssignedItem
	var failed []*v1.AssignedItem
	var err error

	succeeded, failed, err = q.repo.MarkQueueItemsProcessed(ctx, opts)

	if err != nil {
		logger.ShutdownAware(ctx, q.l, err, zerolog.ErrorLevel).Ctx(ctx).Err(err).Msg("error marking queue items processed")

		// Release any rate limits reserved for items that were supposed to be moved to the batched queue table.
		for _, batchedItem := range r.batched {
			if batchedItem != nil && batchedItem.rateLimitNack != nil {
				batchedItem.rateLimitNack()
			}
		}

		nackIds := make([]int, 0, len(r.assigned))

		for _, assignedItem := range r.assigned {
			nackIds = append(nackIds, assignedItem.AckId)
		}

		q.s.nack(nackIds)

		return 0
	}

	// DB write succeeded: finalize rate limits reserved for items moved to the batched queue table.
	for _, batchedItem := range r.batched {
		if batchedItem != nil && batchedItem.rateLimitAck != nil {
			batchedItem.rateLimitAck()
		}
	}

	if q.onBatched != nil && len(opts.Batched) > 0 {
		q.onBatched(opts.Batched)
	}

	writeDuration := time.Since(begin)
	checkpoint := time.Now()

	nackIds := make([]int, 0, len(failed))
	ackIds := make([]int, 0, len(succeeded))

	for _, failedItem := range failed {
		nackId := stepRunIdsToAcks[failedItem.QueueItem.TaskID]
		nackIds = append(nackIds, nackId)
	}

	for _, assignedItem := range succeeded {
		ackId := stepRunIdsToAcks[assignedItem.QueueItem.TaskID]
		ackIds = append(ackIds, ackId)
	}

	q.s.nack(nackIds)

	nackDuration := time.Since(checkpoint)
	checkpoint = time.Now()

	q.s.ack(ackIds)

	ackDuration := time.Since(checkpoint)
	checkpoint = time.Now()

	q.resultsCh <- &QueueResults{
		TenantId:           q.tenantId,
		Assigned:           succeeded,
		Buffered:           opts.Buffered,
		SchedulingTimedOut: r.schedulingTimedOut,
		RateLimited:        append(opts.RateLimited, opts.RateLimitedToMove...),
		Unassigned:         r.unassigned,
	}

	chWriteDuration := time.Since(checkpoint)

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "result.succeeded", Value: len(succeeded)},
		telemetry.AttributeKV{Key: "result.failed", Value: len(failed)},
		telemetry.AttributeKV{Key: "duration.write_ms", Value: writeDuration.Milliseconds()},
		telemetry.AttributeKV{Key: "duration.nack_ms", Value: nackDuration.Milliseconds()},
		telemetry.AttributeKV{Key: "duration.ack_ms", Value: ackDuration.Milliseconds()},
		telemetry.AttributeKV{Key: "duration.channel_write_ms", Value: chWriteDuration.Milliseconds()},
	)

	q.l.Debug().Ctx(ctx).Int("succeeded", len(succeeded)).Int("failed", len(failed)).Msg("flushed to database")

	if time.Since(begin) > 100*time.Millisecond {
		q.l.Warn().Ctx(ctx).Dur(
			"write_duration", writeDuration,
		).Dur(
			"nack_duration", nackDuration,
		).Dur(
			"ack_duration", ackDuration,
		).Dur(
			"ch_write_duration", chWriteDuration,
		).Int(
			"item_count", itemCount,
		).Int(
			"assigned", len(r.assigned),
		).Int(
			"unassigned", len(r.unassigned),
		).Int(
			"scheduling_timed_out", len(r.schedulingTimedOut),
		).Int(
			"rate_limited", len(r.rateLimited),
		).Int(
			"rate_limited_to_move", len(r.rateLimitedToMove),
		).Int(
			"succeeded", len(succeeded),
		).Int(
			"failed", len(failed),
		).Msgf("flushing %d items to database took longer than 100ms", itemCount)
	}

	return len(succeeded) + len(r.buffered) + len(r.batched) + len(r.schedulingTimedOut)
}

func (q *Queuer) runOptimisticQueue(
	ctx context.Context,
	tx *v1.OptimisticTx,
	qis []*sqlcv1.V1QueueItem,
	localWorkerIds map[uuid.UUID]struct{},
) ([]*v1.AssignedItem, []*QueueResults, []*sqlcv1.V1QueueItem, error) {
	rls, rlDefinitions, err := q.repo.GetTaskRateLimits(ctx, tx, qis)

	if err != nil {
		return nil, nil, nil, err
	}

	// not deferred to post-commit: a new key's row must exist before use() below, and a rolled-back trigger only leaves an unused row
	q.s.rl.addDefinitions(rlDefinitions)

	stepIds := make([]uuid.UUID, 0, len(qis))
	taskIdToDesiredLabelsFromTrigger := make(map[int64][]*sqlcv1.GetDesiredLabelsRow)

	for _, qi := range qis {
		stepIds = append(stepIds, qi.StepID)

		if len(qi.DesiredWorkerLabel) > 0 {
			var desiredLabels []*sqlcv1.GetDesiredLabelsRow

			err = json.Unmarshal(qi.DesiredWorkerLabel, &desiredLabels)

			if err != nil {
				q.l.Error().Ctx(ctx).Err(err).Int64("queue_item_id", qi.ID).Msg("error unmarshalling desired worker labels for queue item")
			}

			taskIdToDesiredLabelsFromTrigger[qi.TaskID] = desiredLabels
		}

	}
	batchConfigs, err := q.repo.GetStepBatchConfigs(ctx, tx, stepIds)
	if err != nil {
		return nil, nil, nil, err
	}

	labels, err := q.repo.GetDesiredLabels(ctx, tx, stepIds)

	if err != nil {
		return nil, nil, nil, err
	}

	stepRequests, err := q.repo.GetStepSlotRequests(ctx, tx, stepIds)
	if err != nil {
		return nil, nil, nil, err
	}

	assignCh := q.s.tryAssign(ctx, qis, labels, stepRequests, rls, taskIdToDesiredLabelsFromTrigger, batchConfigs)

	var allLocalAssigned []*v1.AssignedItem
	var allQueueResults []*QueueResults
	var allBatched []*sqlcv1.V1QueueItem

	for r := range assignCh {
		// no parallelization since we're in a transaction
		assigned, queueResults, err := q.flushToDatabaseOptimistic(ctx, r, tx, localWorkerIds)

		if err != nil {
			return nil, nil, nil, err
		}

		allLocalAssigned = append(allLocalAssigned, assigned...)
		allQueueResults = append(allQueueResults, queueResults)

		for _, batchedItem := range r.batched {
			if batchedItem != nil && batchedItem.qi != nil {
				allBatched = append(allBatched, batchedItem.qi)
			}
		}
	}

	// batched items aren't committed until the caller commits tx, so the caller notifies for them
	return allLocalAssigned, allQueueResults, allBatched, nil
}

func (q *Queuer) flushToDatabaseOptimistic(
	ctx context.Context,
	r *assignResults,
	tx *v1.OptimisticTx,
	localWorkerIds map[uuid.UUID]struct{},
) ([]*v1.AssignedItem, *QueueResults, error) {
	begin := time.Now()

	ctx, span := telemetry.NewSpan(ctx, "Queuer.flushToDatabaseOptimistic")
	defer span.End()

	itemCount := assignResultsItemCount(r)

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "tenant.id", Value: q.tenantId.String()},
		telemetry.AttributeKV{Key: "queue.name", Value: q.queueName},
		telemetry.AttributeKV{Key: "batch.item_count", Value: itemCount},
		telemetry.AttributeKV{Key: "batch.assigned", Value: len(r.assigned)},
		telemetry.AttributeKV{Key: "batch.unassigned", Value: len(r.unassigned)},
		telemetry.AttributeKV{Key: "batch.scheduling_timed_out", Value: len(r.schedulingTimedOut)},
		telemetry.AttributeKV{Key: "batch.rate_limited", Value: len(r.rateLimited)},
		telemetry.AttributeKV{Key: "batch.rate_limited_to_move", Value: len(r.rateLimitedToMove)},
	)

	q.l.Debug().Ctx(ctx).Int("assigned", len(r.assigned)).Int("unassigned", len(r.unassigned)).Int("scheduling_timed_out", len(r.schedulingTimedOut)).Msg("flushing to database")

	if len(r.assigned) == 0 && len(r.unassigned) == 0 && len(r.schedulingTimedOut) == 0 && len(r.rateLimited) == 0 && len(r.rateLimitedToMove) == 0 && len(r.batched) == 0 {
		return nil, nil, nil
	}

	opts := &v1.AssignResults{
		Assigned:           make([]*v1.AssignedItem, 0, len(r.assigned)),
		Unassigned:         r.unassigned,
		SchedulingTimedOut: r.schedulingTimedOut,
		RateLimited:        make([]*v1.RateLimitResult, 0, len(r.rateLimited)),
		RateLimitedToMove:  make([]*v1.RateLimitResult, 0, len(r.rateLimitedToMove)),
		Batched:            make([]*sqlcv1.V1QueueItem, 0, len(r.batched)),
	}

	stepRunIdsToAcks := make(map[int64]int, len(r.assigned))

	for _, assignedItem := range r.assigned {
		stepRunIdsToAcks[assignedItem.QueueItem.TaskID] = assignedItem.AckId

		opts.Assigned = append(opts.Assigned, &v1.AssignedItem{
			WorkerId:  assignedItem.WorkerId,
			QueueItem: assignedItem.QueueItem,
		})
	}

	for _, rateLimitedItem := range r.rateLimited {
		opts.RateLimited = append(opts.RateLimited, &v1.RateLimitResult{
			V1QueueItem:    rateLimitedItem.qi,
			ExceededKey:    rateLimitedItem.exceededKey,
			ExceededUnits:  rateLimitedItem.exceededUnits,
			ExceededVal:    rateLimitedItem.exceededVal,
			NextRefillAt:   rateLimitedItem.nextRefillAt,
			PausedUntil:    rateLimitedItem.pausedUntil,
			TaskId:         rateLimitedItem.qi.TaskID,
			TaskInsertedAt: rateLimitedItem.qi.TaskInsertedAt,
			RetryCount:     rateLimitedItem.qi.RetryCount,
		})
	}

	for _, rateLimitedItemToMove := range r.rateLimitedToMove {
		opts.RateLimitedToMove = append(opts.RateLimitedToMove, &v1.RateLimitResult{
			V1QueueItem:    rateLimitedItemToMove.qi,
			ExceededKey:    rateLimitedItemToMove.exceededKey,
			ExceededUnits:  rateLimitedItemToMove.exceededUnits,
			ExceededVal:    rateLimitedItemToMove.exceededVal,
			NextRefillAt:   rateLimitedItemToMove.nextRefillAt,
			PausedUntil:    rateLimitedItemToMove.pausedUntil,
			TaskId:         rateLimitedItemToMove.qi.TaskID,
			TaskInsertedAt: rateLimitedItemToMove.qi.TaskInsertedAt,
			RetryCount:     rateLimitedItemToMove.qi.RetryCount,
		})
	}

	for _, batchedItem := range r.batched {
		if batchedItem == nil || batchedItem.qi == nil {
			continue
		}
		opts.Batched = append(opts.Batched, batchedItem.qi)

		if batchedItem.rateLimitAck != nil {
			tx.AddPostCommit(batchedItem.rateLimitAck)
		}

		if batchedItem.rateLimitNack != nil {
			tx.AddPostRollback(batchedItem.rateLimitNack)
		}
	}
	var succeeded []*v1.AssignedItem
	var failed []*v1.AssignedItem
	var err error

	succeeded, failed, err = q.optimistic.MarkQueueItemsProcessed(ctx, tx, q.tenantId, opts)

	if err != nil {
		logger.ShutdownAware(ctx, q.l, err, zerolog.ErrorLevel).Ctx(ctx).Err(err).Msg("error marking queue items processed")

		nackIds := make([]int, 0, len(r.assigned))

		for _, assignedItem := range r.assigned {
			nackIds = append(nackIds, assignedItem.AckId)
		}

		q.s.nack(nackIds)

		return nil, nil, err
	}

	writeDuration := time.Since(begin)
	checkpoint := time.Now()

	nackIds := make([]int, 0, len(failed))
	ackIds := make([]int, 0, len(succeeded))

	for _, failedItem := range failed {
		nackId := stepRunIdsToAcks[failedItem.QueueItem.TaskID]
		nackIds = append(nackIds, nackId)
	}

	for _, assignedItem := range succeeded {
		ackId := stepRunIdsToAcks[assignedItem.QueueItem.TaskID]
		ackIds = append(ackIds, ackId)
	}

	q.s.nack(nackIds)

	nackDuration := time.Since(checkpoint)
	checkpoint = time.Now()

	q.s.ack(ackIds)

	ackDuration := time.Since(checkpoint)
	checkpoint = time.Now()

	succeededLocal := make([]*v1.AssignedItem, 0, len(succeeded))

	for _, assignedItem := range succeeded {
		workerId := assignedItem.WorkerId

		if _, ok := localWorkerIds[workerId]; ok {
			assignedItem.IsAssignedLocally = true
			succeededLocal = append(succeededLocal, assignedItem)
		}
	}

	chWriteDuration := time.Since(checkpoint)

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "result.succeeded", Value: len(succeeded)},
		telemetry.AttributeKV{Key: "result.failed", Value: len(failed)},
		telemetry.AttributeKV{Key: "result.succeeded_local", Value: len(succeededLocal)},
		telemetry.AttributeKV{Key: "duration.write_ms", Value: writeDuration.Milliseconds()},
		telemetry.AttributeKV{Key: "duration.nack_ms", Value: nackDuration.Milliseconds()},
		telemetry.AttributeKV{Key: "duration.ack_ms", Value: ackDuration.Milliseconds()},
		telemetry.AttributeKV{Key: "duration.channel_write_ms", Value: chWriteDuration.Milliseconds()},
	)

	q.l.Debug().Ctx(ctx).Int("succeeded", len(succeeded)).Int("failed", len(failed)).Msg("flushed to database")

	if time.Since(begin) > 100*time.Millisecond {
		q.l.Warn().Ctx(ctx).Dur(
			"write_duration", writeDuration,
		).Dur(
			"nack_duration", nackDuration,
		).Dur(
			"ack_duration", ackDuration,
		).Dur(
			"ch_write_duration", chWriteDuration,
		).Int(
			"item_count", itemCount,
		).Int(
			"assigned", len(r.assigned),
		).Int(
			"unassigned", len(r.unassigned),
		).Int(
			"scheduling_timed_out", len(r.schedulingTimedOut),
		).Int(
			"rate_limited", len(r.rateLimited),
		).Int(
			"rate_limited_to_move", len(r.rateLimitedToMove),
		).Int(
			"succeeded", len(succeeded),
		).Int(
			"failed", len(failed),
		).Int(
			"succeeded_local", len(succeededLocal),
		).Msgf("flushing %d items to database took longer than 100ms", itemCount)
	}

	return succeededLocal, &QueueResults{
		TenantId:           q.tenantId,
		Assigned:           succeeded,
		SchedulingTimedOut: r.schedulingTimedOut,
		RateLimited:        append(opts.RateLimited, opts.RateLimitedToMove...),
		Unassigned:         r.unassigned,
	}, nil
}

func assignResultsItemCount(r *assignResults) int {
	return len(r.assigned) + len(r.unassigned) + len(r.schedulingTimedOut) + len(r.rateLimited) + len(r.rateLimitedToMove)
}
