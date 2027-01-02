package dispatcher

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/rs/zerolog"
	"golang.org/x/sync/semaphore"

	"github.com/hatchet-dev/hatchet/internal/enumerables"
	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/internal/services/shared/recoveryutils"
	"github.com/hatchet-dev/hatchet/internal/services/shared/routing"
	"github.com/hatchet-dev/hatchet/internal/services/shared/rpcstream"
	tasktypes "github.com/hatchet-dev/hatchet/internal/services/shared/tasktypes/v1"
	"github.com/hatchet-dev/hatchet/pkg/analytics"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/logger"
	"github.com/hatchet-dev/hatchet/pkg/operator"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

func (d *DispatcherServiceImpl) RegisterDurableEvent(ctx context.Context, req *contracts.RegisterDurableEventRequest) (*contracts.RegisterDurableEventResponse, error) {
	ctx, span := telemetry.NewSpan(ctx, "dispatcher.register-durable-event")
	defer span.End()

	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	if routing.IsV2(ctx) {
		return d.v2.RegisterDurableEvent(ctx, tenantId, req)
	}

	telemetry.WithAttributes(span, telemetry.AttributeKV{Key: "tenant_id", Value: tenantId})
	d.analytics.Count(ctx, analytics.Worker, analytics.Register)
	taskId, err := uuid.Parse(req.TaskId)

	if err != nil {
		d.l.Error().Ctx(ctx).Msgf("task id %s is not a valid uuid", req.TaskId)
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("task id is not a valid uuid"))
	}

	task, err := d.repo.Tasks().GetTaskByExternalId(ctx, tenantId, taskId, false)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("task run not found: %s", taskId))
		}

		return nil, err
	}

	createConditionOpts := make([]v1.CreateExternalSignalConditionOpt, 0)

	for _, condition := range req.Conditions.SleepConditions {
		orGroupId, parseErr := uuid.Parse(condition.Base.OrGroupId)

		if parseErr != nil {
			d.l.Error().Ctx(ctx).Msgf("or group id %s is not a valid uuid", condition.Base.OrGroupId)
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("or group id is not a valid uuid"))
		}

		createConditionOpts = append(createConditionOpts, v1.CreateExternalSignalConditionOpt{
			Kind:            v1.CreateExternalSignalConditionKindSLEEP,
			ReadableDataKey: condition.Base.ReadableDataKey,
			OrGroupId:       orGroupId,
			SleepFor:        &condition.SleepFor,
		})
	}

	for _, condition := range req.Conditions.UserEventConditions {
		orGroupId, parseErr := uuid.Parse(condition.Base.OrGroupId)

		if parseErr != nil {
			d.l.Error().Ctx(ctx).Msgf("or group id %s is not a valid uuid", condition.Base.OrGroupId)
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("or group id is not a valid uuid"))
		}

		createConditionOpts = append(createConditionOpts, v1.CreateExternalSignalConditionOpt{
			Kind:            v1.CreateExternalSignalConditionKindUSEREVENT,
			ReadableDataKey: condition.Base.ReadableDataKey,
			OrGroupId:       orGroupId,
			UserEventKey:    &condition.UserEventKey,
			Expression:      condition.Base.Expression,
		})
	}

	createMatchOpts := make([]v1.ExternalCreateSignalMatchOpts, 0)

	createMatchOpts = append(createMatchOpts, v1.ExternalCreateSignalMatchOpts{
		Conditions:           createConditionOpts,
		SignalTaskId:         task.ID,
		SignalTaskInsertedAt: task.InsertedAt,
		SignalExternalId:     task.ExternalID,
		SignalTaskExternalId: task.ExternalID,
		SignalKey:            req.SignalKey,
	})

	err = d.repo.Matches().RegisterSignalMatchConditions(ctx, tenantId, createMatchOpts)

	if err != nil {
		return nil, err
	}

	return &contracts.RegisterDurableEventResponse{}, nil
}

// map of durable signals to whether the durable signals are finished and have sent a message
// that the signal is finished
type durableEventAcks struct {
	acks map[v1.TaskIdInsertedAtSignalKey]uuid.UUID
	mu   sync.RWMutex
}

func (w *durableEventAcks) addEvent(taskExternalId uuid.UUID, taskId int64, taskInsertedAt pgtype.Timestamptz, signalKey string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.acks[v1.TaskIdInsertedAtSignalKey{
		Id:         taskId,
		InsertedAt: taskInsertedAt,
		SignalKey:  signalKey,
	}] = taskExternalId
}

func (w *durableEventAcks) getNonAckdEvents() []v1.TaskIdInsertedAtSignalKey {
	w.mu.RLock()
	defer w.mu.RUnlock()

	ids := make([]v1.TaskIdInsertedAtSignalKey, 0, len(w.acks))

	for id := range w.acks {
		if w.acks[id] != uuid.Nil {
			ids = append(ids, id)
		}
	}

	return ids
}

func (w *durableEventAcks) getExternalId(taskId int64, taskInsertedAt pgtype.Timestamptz, signalKey string) uuid.UUID {
	w.mu.RLock()
	defer w.mu.RUnlock()

	k := v1.TaskIdInsertedAtSignalKey{
		Id:         taskId,
		InsertedAt: taskInsertedAt,
		SignalKey:  signalKey,
	}

	res := w.acks[k]

	return res
}

func (w *durableEventAcks) ackEvent(taskId int64, taskInsertedAt pgtype.Timestamptz, signalKey string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	k := v1.TaskIdInsertedAtSignalKey{
		Id:         taskId,
		InsertedAt: taskInsertedAt,
		SignalKey:  signalKey,
	}

	delete(w.acks, k)
}

func (d *DispatcherServiceImpl) ListenForDurableEvent(ctx context.Context, server *connect.BidiStream[contracts.ListenForDurableEventRequest, contracts.DurableEvent]) error {
	// other goroutines send on this stream; Close runs after every other deferred call and
	// before the handler returns, so no send can reach the stream once the handler is done
	sender := rpcstream.NewSender[contracts.DurableEvent](ctx, server)
	defer sender.Close()

	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	if routing.IsV2(ctx) {
		return d.v2.ListenForDurableEvent(ctx, tenant.ID, server.Receive, sender.Send)
	}

	return d.listenForDurableEvent(ctx, server.Receive, sender)
}

// listenForDurableEvent runs a ListenForDurableEvent session over the two halves of the
// stream: receive yields the client's listeners (io.EOF or a Canceled code when the client is
// done), sender takes the durable events. It is shared by the gRPC handler and the
// channel-backed RegisterRunStream; sender is closed by the caller.
func (d *DispatcherServiceImpl) listenForDurableEvent(
	ctx context.Context,
	receive func() (*contracts.ListenForDurableEventRequest, error),
	sender *rpcstream.Sender[contracts.DurableEvent],
) error {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID
	d.analytics.Count(ctx, analytics.Worker, analytics.Listen)

	acks := &durableEventAcks{
		acks: make(map[v1.TaskIdInsertedAtSignalKey]uuid.UUID),
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	deregister := d.streamSessions.Register(cancel)
	defer deregister()

	wg := sync.WaitGroup{}
	sendMu := sync.Mutex{}
	iterMu := sync.Mutex{}

	sendEvent := func(e *v1.V1TaskEventWithPayload) error {
		// FIXME: check max size of msg
		// results := cleanResults(e.Results)

		// if results == nil {
		// 	s.l.Warn().Ctx(ctx).Msgf("results size for workflow run %s exceeds 3MB and cannot be reduced", e.WorkflowRunId)
		// 	e.Results = nil
		// }

		externalId := acks.getExternalId(e.TaskID, e.TaskInsertedAt, e.EventKey.String)

		if externalId == uuid.Nil {
			d.l.Warn().Ctx(ctx).Msgf("could not find external id for task %d, signal key %s", e.TaskID, e.EventKey.String)
			return fmt.Errorf("could not find external id for task %d, signal key %s", e.TaskID, e.EventKey.String)
		}

		// send the task to the client
		sendMu.Lock()
		err := sender.Send(&contracts.DurableEvent{
			TaskId:    externalId.String(),
			SignalKey: e.EventKey.String,
			Data:      e.Payload,
		})
		sendMu.Unlock()

		if err != nil {
			d.l.Error().Ctx(ctx).Err(err).Msgf("could not send durable event for task %s, key %s", externalId, e.EventKey.String)
			return err
		}

		acks.ackEvent(e.TaskID, e.TaskInsertedAt, e.EventKey.String)

		return nil
	}

	iter := func(signalEvents []v1.TaskIdInsertedAtSignalKey) error {
		if len(signalEvents) == 0 {
			return nil
		}

		if !iterMu.TryLock() {
			d.l.Warn().Ctx(ctx).Msg("could not acquire lock")
			return nil
		}

		defer iterMu.Unlock()

		signalEvents = signalEvents[:min(1000, len(signalEvents))]
		start := time.Now()

		dbEvents, err := d.repo.Tasks().ListSignalCompletedEvents(ctx, tenantId, signalEvents)

		if err != nil {
			logger.ShutdownAware(ctx, d.l, err, zerolog.ErrorLevel).Ctx(ctx).Err(err).Msg("could not list signal completed events")

			return err
		}

		for _, dbEvent := range dbEvents {
			err := sendEvent(dbEvent)

			if err != nil {
				return err
			}
		}

		if time.Since(start) > 100*time.Millisecond {
			d.l.Warn().Ctx(ctx).Msgf("list durable events for %d signals took %s", len(signalEvents), time.Since(start))
		}

		return nil
	}

	// start a new goroutine to handle client-side streaming
	go func() {
		for {
			req, err := receive()

			if err != nil {
				cancel()
				if errors.Is(err, io.EOF) || connect.CodeOf(err) == connect.CodeCanceled {
					return
				}

				d.l.Error().Ctx(ctx).Err(err).Msg("could not receive message from client")
				return
			}

			taskId, err := uuid.Parse(req.TaskId)

			if err != nil {
				d.l.Warn().Ctx(ctx).Msgf("task id %s is not a valid uuid", req.TaskId)
				continue
			}

			// FIXME: buffer/batch this to make it more efficient
			task, err := d.repo.Tasks().GetTaskByExternalId(ctx, tenantId, taskId, false)

			if err != nil {
				d.l.Error().Ctx(ctx).Err(err).Msg("could not get task by external id")
				continue
			}

			acks.addEvent(taskId, task.ID, task.InsertedAt, req.SignalKey)
		}
	}()

	// new goroutine to poll every second for finished workflow runs which are not ackd
	go func() {
		ticker := time.NewTicker(1 * time.Second)

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				signalEvents := acks.getNonAckdEvents()

				if len(signalEvents) == 0 {
					continue
				}

				if err := iter(signalEvents); err != nil {
					logger.ShutdownAware(ctx, d.l, err, zerolog.ErrorLevel).Ctx(ctx).Err(err).Msg("could not iterate over workflow runs")
				}
			}
		}
	}()

	<-ctx.Done()

	// if err := cleanupQueue(); err != nil {
	// 	return fmt.Errorf("could not cleanup queue: %w", err)
	// }

	waitFor(&wg, 60*time.Second, d.l)

	return nil
}

// durableTaskInvocation represents a single durable-task session. It is transport-agnostic:
// sendFn delivers a response to the client, whether that's a gRPC stream (server.Send) or a
// channel (operator). Everything downstream — handlers and the async response router — only
// needs send() and a slot in durableInvocations.
var errDurableTaskSessionClosed = fmt.Errorf("durable task session closed")

type durableTaskInvocation struct {
	sendFn   func(*contracts.DurableTaskResponse) error
	l        *zerolog.Logger
	sendMu   sync.Mutex
	tenantId uuid.UUID
	closed   bool // channel transport only; guarded by sendMu

	isRunningOnOperator bool

	releasesMu  sync.Mutex
	releases    map[orderedReleaseKey]*orderedRelease
	lastPurgeAt time.Time // guarded by releasesMu
}

type orderedReleaseKey struct {
	taskExternalId  uuid.UUID
	invocationCount int32
}

type orderedRelease struct {
	mu                           sync.Mutex
	maxSatisfiedOrderSentAlready int64
	bufferedSatisfiedEntries     map[int64]*contracts.DurableTaskResponse
	waitingForNextOrderSince     time.Time
	lastActivityAt               time.Time
}

func (rel *orderedRelease) takeReleasable() []*contracts.DurableTaskResponse {
	var toSend []*contracts.DurableTaskResponse

	for {
		next, ok := rel.bufferedSatisfiedEntries[rel.maxSatisfiedOrderSentAlready+1]
		if !ok {
			break
		}
		delete(rel.bufferedSatisfiedEntries, rel.maxSatisfiedOrderSentAlready+1)
		toSend = append(toSend, next)
		rel.maxSatisfiedOrderSentAlready++
	}

	// callers advance maxSatisfiedOrderSentAlready before calling this, so the hold timeout
	// restarts on every release: a replay that keeps releasing in order is never evicted
	if len(rel.bufferedSatisfiedEntries) == 0 {
		rel.waitingForNextOrderSince = time.Time{}
	} else {
		rel.waitingForNextOrderSince = time.Now()
	}

	return toSend
}

func (s *durableTaskInvocation) send(resp *contracts.DurableTaskResponse) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()

	if s.closed {
		return errDurableTaskSessionClosed
	}

	return s.sendFn(resp)
}

// processDurableTaskMessage performs the lazy task-id registration (so async responses route
// back to this invocation) and dispatches the request to the typed handlers. It is shared by
// the gRPC DurableTask loop and the channel-based RegisterDurableTask loop.
func (d *DispatcherServiceImpl) processDurableTaskMessage(
	ctx context.Context,
	invocation *durableTaskInvocation,
	req *contracts.DurableTaskRequest,
	storeThisStreamInDurableInvocationsForTask func(taskExternalId string),
	storeThisStreamInDurableInvocationsForWaitingTask func(taskExternalId string),
) {
	if msg, isRegisterWorker := req.GetMessage().(*contracts.DurableTaskRequest_RegisterWorker); isRegisterWorker {
		if err := d.handleRegisterWorker(ctx, invocation, msg.RegisterWorker); err != nil {
			d.l.Error().Err(err).Msg("error handling durable task request")
		}
		return
	}

	switch msg := req.GetMessage().(type) {
	case *contracts.DurableTaskRequest_Memo:
		storeThisStreamInDurableInvocationsForTask(msg.Memo.DurableTaskExternalId)
	case *contracts.DurableTaskRequest_TriggerRuns:
		storeThisStreamInDurableInvocationsForTask(msg.TriggerRuns.DurableTaskExternalId)
	case *contracts.DurableTaskRequest_WaitFor:
		storeThisStreamInDurableInvocationsForTask(msg.WaitFor.DurableTaskExternalId)
	case *contracts.DurableTaskRequest_WorkerStatus:
		// a worker that reconnects mid-wait only sends status heartbeats, so this is
		// the only chance to route pushed satisfied entries back to its new session
		for _, entry := range msg.WorkerStatus.WaitingEntries {
			storeThisStreamInDurableInvocationsForWaitingTask(entry.DurableTaskExternalId)
		}
	}

	if err := d.handleDurableTaskRequest(ctx, invocation, req); err != nil {
		d.logDurableTaskRequestError(err)
	}
}

func (d *DispatcherServiceImpl) logDurableTaskRequestError(err error) {
	if errors.Is(err, context.Canceled) || errors.Is(err, errDurableTaskSessionClosed) {
		d.l.Debug().Err(err).Msg("durable task request abandoned because its session closed")
		return
	}

	d.l.Error().Err(err).Msg("error handling durable task request")
}

func (s *durableTaskInvocation) getRelease(key orderedReleaseKey) (rel *orderedRelease, wasReplacedByNewerInvocation bool) {
	if s.releases == nil {
		s.releases = make(map[orderedReleaseKey]*orderedRelease)
	}

	if rel, ok := s.releases[key]; ok {
		return rel, false
	}

	for existing := range s.releases {
		if existing.taskExternalId != key.taskExternalId {
			continue
		}

		if existing.invocationCount > key.invocationCount {
			return nil, true
		}

		delete(s.releases, existing)
	}

	rel = &orderedRelease{
		bufferedSatisfiedEntries: make(map[int64]*contracts.DurableTaskResponse),
		lastActivityAt:           time.Now(),
	}
	s.releases[key] = rel
	return rel, false
}

func (s *durableTaskInvocation) clearRelease(key orderedReleaseKey) {
	s.releasesMu.Lock()
	defer s.releasesMu.Unlock()

	delete(s.releases, key)
}

// Older SDKs don't report the highest satisfied_order they received, so a release pruned while its
// task is still waiting would restart at 0 and hold the next satisfied entry until the gap timeout
// evicts the task.
func (s *durableTaskInvocation) keepReleasesOfWaitingTasks(waitingInvocationCounts map[uuid.UUID]int32) {
	s.releasesMu.Lock()
	defer s.releasesMu.Unlock()

	now := time.Now()

	for taskExternalId, invocationCount := range waitingInvocationCounts {
		rel, ok := s.releases[orderedReleaseKey{taskExternalId: taskExternalId, invocationCount: invocationCount}]
		if !ok {
			continue
		}

		rel.mu.Lock()
		rel.lastActivityAt = now
		rel.mu.Unlock()
	}
}

func (s *durableTaskInvocation) pruneIdleReleases(idle time.Duration) {
	s.releasesMu.Lock()
	defer s.releasesMu.Unlock()

	now := time.Now()

	for key, rel := range s.releases {
		rel.mu.Lock()
		idleEnough := len(rel.bufferedSatisfiedEntries) == 0 && now.Sub(rel.lastActivityAt) > idle
		rel.mu.Unlock()

		if idleEnough {
			delete(s.releases, key)
		}
	}
}

func (s *durableTaskInvocation) deliverOrdered(taskExternalId uuid.UUID, invocationCount int32, satisfiedOrder *int64, resp *contracts.DurableTaskResponse) error {
	if satisfiedOrder == nil {
		return s.send(resp)
	}

	order := *satisfiedOrder

	s.releasesMu.Lock()
	rel, wasReplacedByNewerInvocation := s.getRelease(orderedReleaseKey{taskExternalId: taskExternalId, invocationCount: invocationCount})
	s.releasesMu.Unlock()

	if wasReplacedByNewerInvocation {
		// the lower satisfied_orders of a replaced invocation will never arrive, so holding
		// this satisfied entry would only end in a false timeout eviction
		return s.send(resp)
	}

	rel.mu.Lock()
	defer rel.mu.Unlock()

	rel.lastActivityAt = time.Now()

	var toSend []*contracts.DurableTaskResponse

	switch {
	case order <= rel.maxSatisfiedOrderSentAlready:
		// already released (e.g. reconnect / worker-status re-delivery); the worker
		// dedupes by node id, so send it through again.
		toSend = []*contracts.DurableTaskResponse{resp}
	case order == rel.maxSatisfiedOrderSentAlready+1:
		rel.maxSatisfiedOrderSentAlready++
		toSend = append([]*contracts.DurableTaskResponse{resp}, rel.takeReleasable()...)
	default:
		if buffered, exists := rel.bufferedSatisfiedEntries[order]; exists {
			if buffered == nil || resp == nil {
				return nil
			}
			existingRef := buffered.GetEntryCompleted().GetRef()
			incomingRef := resp.GetEntryCompleted().GetRef()
			if existingRef.GetNodeId() != incomingRef.GetNodeId() || existingRef.GetBranchId() != incomingRef.GetBranchId() {
				s.l.Error().Msgf(
					"durable task %s (invocation %d): satisfied_order %d claimed by two different entries (buffered node %d/branch %d vs incoming node %d/branch %d); dropping the newer one",
					taskExternalId, invocationCount, order,
					existingRef.GetNodeId(), existingRef.GetBranchId(), incomingRef.GetNodeId(), incomingRef.GetBranchId(),
				)
			}
			return nil
		}

		rel.bufferedSatisfiedEntries[order] = resp
		if rel.waitingForNextOrderSince.IsZero() {
			rel.waitingForNextOrderSince = time.Now()
		}
	}

	for _, r := range toSend {
		if r == nil {
			continue
		}
		if err := s.send(r); err != nil {
			return err
		}
	}

	return nil
}

// Satisfied entries for a durable task are delivered to the worker in the order they were satisfied
// (1, 2, 3, ...), and this engine-side counter tracks the last one sent on this stream. The
// counter is in memory, so when the worker reconnects (network drop, engine restart) the new
// stream starts the counter at 0 even though the worker may already have received satisfied entries 1
// through N on the old stream. The next entry, N+1, would then be held waiting for 1..N,
// which are never sent again, until the gap timeout evicts the task.
//
// The worker reports the highest satisfied order it has received in its status requests, so the
// counter can move up to that value and release anything held behind it.
func (s *durableTaskInvocation) resumeOrderedRelease(key orderedReleaseKey, highestReceivedSatisfiedOrder int64) error {
	s.releasesMu.Lock()
	rel, wasReplacedByNewerInvocation := s.getRelease(key)
	s.releasesMu.Unlock()

	if wasReplacedByNewerInvocation {
		return nil
	}

	rel.mu.Lock()
	defer rel.mu.Unlock()

	if highestReceivedSatisfiedOrder <= rel.maxSatisfiedOrderSentAlready {
		return nil
	}

	rel.maxSatisfiedOrderSentAlready = highestReceivedSatisfiedOrder
	for order := range rel.bufferedSatisfiedEntries {
		if order <= highestReceivedSatisfiedOrder {
			delete(rel.bufferedSatisfiedEntries, order)
		}
	}

	for _, r := range rel.takeReleasable() {
		if r == nil {
			continue
		}
		if err := s.send(r); err != nil {
			return err
		}
	}

	return nil
}

type timedOutOrderedRelease struct {
	key                   orderedReleaseKey
	missingSatisfiedOrder int64
	heldSatisfiedOrders   []int64
}

func (s *durableTaskInvocation) timedOutOrderedReleases(timeout time.Duration) []timedOutOrderedRelease {
	s.releasesMu.Lock()
	defer s.releasesMu.Unlock()

	now := time.Now()
	var timedOut []timedOutOrderedRelease

	for key, rel := range s.releases {
		rel.mu.Lock()
		hasTimedOut := len(rel.bufferedSatisfiedEntries) > 0 && !rel.waitingForNextOrderSince.IsZero() && now.Sub(rel.waitingForNextOrderSince) > timeout

		if hasTimedOut {
			timedOut = append(timedOut, timedOutOrderedRelease{
				key:                   key,
				missingSatisfiedOrder: rel.maxSatisfiedOrderSentAlready + 1,
				heldSatisfiedOrders:   slices.Sorted(maps.Keys(rel.bufferedSatisfiedEntries)),
			})
		}

		rel.mu.Unlock()
	}

	return timedOut
}

func (d *DispatcherServiceImpl) DurableTask(ctx context.Context, server *connect.BidiStream[contracts.DurableTaskRequest, contracts.DurableTaskResponse]) error {
	// other goroutines send on this stream; Close runs after durableTask has torn the session
	// down and before the handler returns, so no send can reach the stream once the handler is done
	sender := rpcstream.NewSender[contracts.DurableTaskResponse](ctx, server)
	defer sender.Close()

	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	if routing.IsV2(ctx) {
		return d.v2.DurableTask(ctx, tenant.ID, server.Receive, sender.Send)
	}

	return d.durableTask(ctx, server.Receive, sender)
}

// DurableTaskWithReceive runs a durable task session over the two halves of a DurableTask
// stream that another service owns: the operator service authorizes the stream and reads its
// first message itself, then hands the rest over through receive. sender must be closed by the
// caller before its handler returns.
func (d *DispatcherServiceImpl) DurableTaskWithReceive(
	ctx context.Context,
	receive func() (*contracts.DurableTaskRequest, error),
	sender *rpcstream.Sender[contracts.DurableTaskResponse],
) error {
	return d.durableTask(ctx, receive, sender)
}

// durableTask runs a durable task session over the two halves of the DurableTask stream.
func (d *DispatcherServiceImpl) durableTask(
	ctx context.Context,
	receive func() (*contracts.DurableTaskRequest, error),
	sender *rpcstream.Sender[contracts.DurableTaskResponse],
) error {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	deregister := d.streamSessions.Register(cancel)
	defer deregister()

	invocation := &durableTaskInvocation{
		sendFn:   sender.Send,
		tenantId: tenantId,
		l:        d.l,
	}

	registeredTasks := make(map[uuid.UUID]struct{})

	tenantSem, releaseTenantBudget := d.durableBudgets.tenant(tenantId)
	defer releaseTenantBudget()

	streamSem := semaphore.NewWeighted(d.durableBudgets.streamBytes)

	var reqWg sync.WaitGroup

	statuses := newWorkerStatusCoalescer()

	defer func() {
		for taskId := range registeredTasks {
			d.durableInvocations.CompareAndDelete(durableInvocationsKey{
				tenantId: tenantId,
				taskId:   taskId,
			}, invocation)
		}
	}()

	defer reqWg.Wait()

	// A request for a task means this stream runs the task's current invocation, so it overwrites
	// the entry even if another stream stored itself for a later invocation since this stream
	// last saw the task.
	storeThisStreamInDurableInvocationsForTask := func(externalIdStr string) {
		taskExtId, err := uuid.Parse(externalIdStr)
		if err != nil {
			return
		}

		d.durableInvocations.Store(durableInvocationsKey{tenantId: tenantId, taskId: taskExtId}, invocation)
		registeredTasks[taskExtId] = struct{}{}
	}

	storeThisStreamInDurableInvocationsForWaitingTask := func(externalIdStr string) {
		taskExtId, err := uuid.Parse(externalIdStr)
		if err != nil {
			return
		}

		if _, exists := registeredTasks[taskExtId]; !exists {
			d.durableInvocations.Store(durableInvocationsKey{
				tenantId: tenantId,
				taskId:   taskExtId,
			}, invocation)
			registeredTasks[taskExtId] = struct{}{}
		} else {
			// the stale invocation check in handleWorkerStatus may have deleted this task's entry
			d.durableInvocations.LoadOrStore(durableInvocationsKey{tenantId: tenantId, taskId: taskExtId}, invocation)
		}
	}

	type recvResult struct {
		req *contracts.DurableTaskRequest
		err error
	}

	msgCh := make(chan recvResult)

	// Recv runs in its own goroutine because it is only interrupted by the stream
	// ending, not by ctx; this lets the handler observe context cancellation (e.g.
	// server shutdown hanging up this stream) while a Recv is pending. The goroutine
	// does nothing but Recv and hand off, so all processing and the deferred cleanup
	// stay serialized on the handler goroutine. Once the handler returns, the
	// request context is cancelled and the request body is closed, which unblocks
	// the pending channel send (or the next Receive) and lets the goroutine exit.
	go func() {
		for {
			req, err := receive()

			select {
			case msgCh <- recvResult{req: req, err: err}:
			case <-ctx.Done():
				return
			}

			if err != nil {
				return
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return nil
		case r := <-msgCh:
			if r.err != nil {
				if errors.Is(r.err, io.EOF) || connect.CodeOf(r.err) == connect.CodeCanceled {
					return nil
				}

				d.l.Error().Err(r.err).Msg("error receiving durable task request")
				return r.err
			}

			if msg, isRegisterWorker := r.req.GetMessage().(*contracts.DurableTaskRequest_RegisterWorker); isRegisterWorker {
				if err := d.handleRegisterWorker(ctx, invocation, msg.RegisterWorker); err != nil {
					d.l.Error().Err(err).Msg("error handling durable task request")
				}
				continue
			}

			switch msg := r.req.GetMessage().(type) {
			case *contracts.DurableTaskRequest_Memo:
				storeThisStreamInDurableInvocationsForTask(msg.Memo.DurableTaskExternalId)
			case *contracts.DurableTaskRequest_TriggerRuns:
				storeThisStreamInDurableInvocationsForTask(msg.TriggerRuns.DurableTaskExternalId)
			case *contracts.DurableTaskRequest_WaitFor:
				storeThisStreamInDurableInvocationsForTask(msg.WaitFor.DurableTaskExternalId)
			case *contracts.DurableTaskRequest_WorkerStatus:
				// a worker that reconnects mid-wait only sends status heartbeats, so this is
				// the only chance to route pushed satisfied entries back to its new session
				for _, entry := range msg.WorkerStatus.WaitingEntries {
					storeThisStreamInDurableInvocationsForWaitingTask(entry.DurableTaskExternalId)
				}
			}

			// At most one worker-status handler runs per stream; statuses that arrive
			// meanwhile are merged and handled next, so a stalled stream holds one payload
			// batch. merge and reqWg.Add stay on this goroutine so Add never races Wait; the
			// runner exits between batches once ctx ends.
			if msg, isWorkerStatus := r.req.GetMessage().(*contracts.DurableTaskRequest_WorkerStatus); isWorkerStatus {
				if statuses.merge(msg.WorkerStatus) {
					reqWg.Add(1)
					go func() {
						defer reqWg.Done()

						for ctx.Err() == nil {
							status := statuses.next()
							if status == nil {
								return
							}

							req := &contracts.DurableTaskRequest{
								Message: &contracts.DurableTaskRequest_WorkerStatus{WorkerStatus: status},
							}

							if err := d.handleDurableTaskRequest(ctx, invocation, req); err != nil {
								d.logDurableTaskRequestError(err)
							}
						}
					}()
				}

				continue
			}

			// Wait for budget on this loop, not in the handler goroutine: while it waits the stream isn't
			// read, so HTTP/2 flow control stops the worker from sending more instead of requests piling
			// up in memory.
			weight := d.durableBudgets.cost(r.req)

			if err := d.durableBudgets.acquire(ctx, tenantId, "stream", streamSem, weight); err != nil {
				return nil
			}

			if err := d.durableBudgets.acquire(ctx, tenantId, "tenant", tenantSem, weight); err != nil {
				streamSem.Release(weight)
				return nil
			}

			reqWg.Add(1)
			go func(req *contracts.DurableTaskRequest) {
				defer reqWg.Done()
				defer streamSem.Release(weight)
				defer tenantSem.Release(weight)

				if err := d.handleDurableTaskRequest(ctx, invocation, req); err != nil {
					d.logDurableTaskRequestError(err)
				}
			}(r.req)
		}
	}
}

// RegisterDurableTask sets up a channel-backed durable-task session — the in-engine
// equivalent of the DurableTask gRPC stream, for operators that don't hold a gRPC stream.
// The caller writes DurableTaskRequests to the returned requestCh and reads
// DurableTaskResponses from respCh, reusing the same handlers and routing table
// (durableInvocations) as the gRPC path, so async responses (wait-for satisfied, evictions,
// acks) are delivered identically.
//
// externalId is registered up front so responses route immediately; additional task ids are
// registered lazily as messages reference them, matching DurableTask. The session is torn
// down (invocations deregistered, respCh closed) when ctx is cancelled or requestCh is
// closed.
func (d *DispatcherServiceImpl) RegisterDurableTask(ctx context.Context, externalId uuid.UUID) (chan<- *contracts.DurableTaskRequest, <-chan *contracts.DurableTaskResponse, error) {
	tenant, ok := ctx.Value("tenant").(*sqlcv1.Tenant)

	if !ok {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("tenant not found on context"))
	}

	ctx, cancel := context.WithCancel(ctx)
	deregister := d.streamSessions.Register(cancel)

	requestCh := make(chan *contracts.DurableTaskRequest)
	respCh := make(chan *contracts.DurableTaskResponse)

	invocation := &durableTaskInvocation{
		tenantId:            tenant.ID,
		l:                   d.l,
		isRunningOnOperator: true,
		sendFn: func(resp *contracts.DurableTaskResponse) error {
			select {
			case respCh <- resp:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}

	registeredTasks := make(map[uuid.UUID]struct{})

	storeThisStreamInDurableInvocationsForTask := func(externalIdStr string) {
		taskExtId, err := uuid.Parse(externalIdStr)
		if err != nil {
			return
		}

		d.durableInvocations.Store(durableInvocationsKey{tenantId: invocation.tenantId, taskId: taskExtId}, invocation)
		registeredTasks[taskExtId] = struct{}{}
	}

	storeThisStreamInDurableInvocationsForWaitingTask := func(externalIdStr string) {
		taskExtId, err := uuid.Parse(externalIdStr)
		if err != nil {
			return
		}

		if _, exists := registeredTasks[taskExtId]; !exists {
			d.durableInvocations.Store(durableInvocationsKey{tenantId: invocation.tenantId, taskId: taskExtId}, invocation)
			registeredTasks[taskExtId] = struct{}{}
		}
	}

	// register the task up front so async responses route back to this invocation
	// immediately, before the caller sends its first message.
	d.durableInvocations.Store(durableInvocationsKey{tenantId: invocation.tenantId, taskId: externalId}, invocation)
	registeredTasks[externalId] = struct{}{}

	go func() {
		defer deregister()

		// Cancel first: an in-flight send holds sendMu and selects on ctx.Done(), so cancelling
		// before taking sendMu unblocks it and avoids deadlocking against that sender. Marking
		// closed before close() makes later sends return an error instead of panicking.
		defer func() {
			cancel()

			for taskId := range registeredTasks {
				d.durableInvocations.CompareAndDelete(durableInvocationsKey{tenantId: invocation.tenantId, taskId: taskId}, invocation)
			}

			invocation.sendMu.Lock()
			invocation.closed = true
			close(respCh)
			invocation.sendMu.Unlock()
		}()

		for {
			select {
			case <-ctx.Done():
				return
			case req, ok := <-requestCh:
				if !ok {
					return
				}

				d.processDurableTaskMessage(ctx, invocation, req, storeThisStreamInDurableInvocationsForTask, storeThisStreamInDurableInvocationsForWaitingTask)
			}
		}
	}()

	return requestCh, respCh, nil
}

// RegisterDurableTask delegates to the V1 dispatcher service so DispatcherImpl satisfies
// operator.TaskEventWriter, giving operators the in-engine equivalent of the DurableTask RPC.
func (d *DispatcherImpl) RegisterDurableTask(ctx context.Context, externalId uuid.UUID) (chan<- *contracts.DurableTaskRequest, <-chan *contracts.DurableTaskResponse, error) {
	return d.serviceV1.RegisterDurableTask(ctx, externalId)
}

func (d *DispatcherServiceImpl) handleDurableTaskRequest(
	ctx context.Context,
	invocation *durableTaskInvocation,
	req *contracts.DurableTaskRequest,
) (err error) {
	// recover per request, not per goroutine, so a panic doesn't stop the worker-status runner
	defer func() {
		if r := recover(); r != nil {
			_ = recoveryutils.RecoverWithAlert(d.l, d.alerter, r)
			err = fmt.Errorf("recovered from panic handling %T: %v", req.GetMessage(), r)
		}

		if err != nil {
			d.sendRequestFailure(invocation, req, err)
		}
	}()

	ctx, span := telemetry.NewRootSpan(ctx, "dispatcher.handle-durable-task-request")
	defer span.End()

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "tenant_id", Value: invocation.tenantId},
		telemetry.AttributeKV{Key: "message_type", Value: fmt.Sprintf("%T", req.GetMessage())},
	)

	switch msg := req.GetMessage().(type) {
	case *contracts.DurableTaskRequest_Memo:
		return d.handleMemo(ctx, invocation, msg.Memo)
	case *contracts.DurableTaskRequest_TriggerRuns:
		return d.handleTriggerRuns(ctx, invocation, msg.TriggerRuns)
	case *contracts.DurableTaskRequest_WaitFor:
		return d.handleWaitFor(ctx, invocation, msg.WaitFor)
	case *contracts.DurableTaskRequest_EvictInvocation:
		return d.handleEvictInvocation(ctx, invocation, msg.EvictInvocation)
	case *contracts.DurableTaskRequest_WorkerStatus:
		return d.handleWorkerStatus(ctx, invocation, msg.WorkerStatus)
	case *contracts.DurableTaskRequest_CompleteMemo:
		return d.handleCompleteMemo(ctx, invocation, msg.CompleteMemo)
	default:
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("unknown message type: %T", msg))
	}
}

// sendRequestFailure answers a memo, trigger_runs or wait_for request that failed. The worker
// blocks on the ack for each of these, so without an answer it waits until its stream drops.
// The handlers return an error only before sending the ack, since an error after it would
// fail the next request of the same invocation instead. Only a panic after the ack, which is
// an engine bug, still answers a request twice.
func (d *DispatcherServiceImpl) sendRequestFailure(invocation *durableTaskInvocation, req *contracts.DurableTaskRequest, err error) {
	if errors.Is(err, context.Canceled) || errors.Is(err, errDurableTaskSessionClosed) {
		return
	}

	var taskExternalId string
	var invocationCount int32

	switch msg := req.GetMessage().(type) {
	case *contracts.DurableTaskRequest_Memo:
		taskExternalId, invocationCount = msg.Memo.DurableTaskExternalId, msg.Memo.InvocationCount
	case *contracts.DurableTaskRequest_TriggerRuns:
		taskExternalId, invocationCount = msg.TriggerRuns.DurableTaskExternalId, msg.TriggerRuns.InvocationCount
	case *contracts.DurableTaskRequest_WaitFor:
		taskExternalId, invocationCount = msg.WaitFor.DurableTaskExternalId, msg.WaitFor.InvocationCount
	default:
		return
	}

	// only an invalid request's message is the caller's to see; anything else may carry
	// database or transport details
	message := "the engine failed to handle this request"

	var connectErr *connect.Error
	if errors.As(err, &connectErr) && connectErr.Code() == connect.CodeInvalidArgument {
		message = connectErr.Message()
	}

	sendErr := invocation.send(&contracts.DurableTaskResponse{
		Message: &contracts.DurableTaskResponse_Error{
			Error: &contracts.DurableTaskErrorResponse{
				Ref: &contracts.DurableEventLogEntryRef{
					DurableTaskExternalId: taskExternalId,
					InvocationCount:       invocationCount,
				},
				ErrorType:    contracts.DurableTaskErrorType_DURABLE_TASK_ERROR_TYPE_UNSPECIFIED,
				ErrorMessage: message,
			},
		},
	})
	if sendErr != nil {
		d.logDurableTaskRequestError(fmt.Errorf("failed to send request failure: %w", sendErr))
	}
}

func (d *DispatcherServiceImpl) handleRegisterWorker(
	ctx context.Context,
	invocation *durableTaskInvocation,
	req *contracts.DurableTaskRequestRegisterWorker,
) error {
	workerId, err := uuid.Parse(req.WorkerId)
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid worker id: %v", err))
	}

	d.analytics.Count(ctx, analytics.DurableTask, analytics.Register)

	err = d.repo.Workers().UpdateWorkerDurableTaskDispatcherId(ctx, invocation.tenantId, workerId, d.dispatcherId)
	if err != nil {
		return fmt.Errorf("failed to update worker durable task dispatcher id: %w", err)
	}

	return invocation.send(&contracts.DurableTaskResponse{
		Message: &contracts.DurableTaskResponse_RegisterWorker{
			RegisterWorker: &contracts.DurableTaskResponseRegisterWorker{
				WorkerId: req.WorkerId,
			},
		},
	})
}

func newEntryRef(taskExternalId string, invocationCount int32, nodeAndBranch v1.NodeIdBranchIdTuple) *contracts.DurableEventLogEntryRef {
	return &contracts.DurableEventLogEntryRef{
		DurableTaskExternalId: taskExternalId,
		InvocationCount:       invocationCount,
		BranchId:              nodeAndBranch.BranchId,
		NodeId:                nodeAndBranch.NodeId,
	}
}

func (d *DispatcherServiceImpl) sendNonDeterminismError(invocation *durableTaskInvocation, nde *v1.NonDeterminismError, invocationCount int32) error {
	return invocation.send(&contracts.DurableTaskResponse{
		Message: &contracts.DurableTaskResponse_Error{
			Error: &contracts.DurableTaskErrorResponse{
				Ref: &contracts.DurableEventLogEntryRef{
					DurableTaskExternalId: nde.TaskExternalId.String(),
					InvocationCount:       invocationCount,
					BranchId:              nde.BranchId,
					NodeId:                nde.NodeId,
				},
				ErrorType:    contracts.DurableTaskErrorType_DURABLE_TASK_ERROR_TYPE_NONDETERMINISM,
				ErrorMessage: nde.Error(),
			},
		},
	})
}

func (d *DispatcherServiceImpl) sendStaleInvocationEviction(invocation *durableTaskInvocation, sie *v1.StaleInvocationError) error {
	d.durableInvocations.CompareAndDelete(durableInvocationsKey{tenantId: invocation.tenantId, taskId: sie.TaskExternalId}, invocation)

	return invocation.send(&contracts.DurableTaskResponse{
		Message: &contracts.DurableTaskResponse_ServerEvict{
			ServerEvict: &contracts.DurableTaskServerEvictNotice{
				DurableTaskExternalId: sie.TaskExternalId.String(),
				InvocationCount:       sie.ActualInvocationCount,
				Reason:                sie.Error(),
			},
		},
	})
}

// deliverSatisfiedEntries runs after the ack, so it logs its failures instead of returning them:
// a returned error would answer the request a second time (see sendRequestFailure). An entry it
// fails to deliver is delivered again when the worker reports it as waiting.
func (d *DispatcherServiceImpl) deliverSatisfiedEntries(invocation *durableTaskInvocation, taskExternalId string, result *v1.IngestDurableTaskEventResult) {
	switch result.Kind {
	case enums.V1DurableEventLogKindRUN:
		for _, entry := range result.TriggerRunsResult.Entries {
			if entry.IsSatisfied {
				taskExtId, _ := uuid.Parse(taskExternalId)
				if err := deliverSatisfiedDurableEventLogEntryToSession(
					invocation,
					taskExtId,
					result.TriggerRunsResult.InvocationCount,
					entry.BranchId,
					entry.NodeId,
					entry.ResultPayload,
					entry.SatisfiedOrder,
					entry.ChildTaskIsFailure,
					entry.ChildTaskErrorMessage,
				); err != nil {
					d.logDurableTaskRequestError(fmt.Errorf("failed to deliver satisfied entry for node %d: %w", entry.NodeId, err))
					return
				}
			}
		}
	case enums.V1DurableEventLogKindMEMO:
		if result.MemoResult.IsSatisfied {
			taskExtId, _ := uuid.Parse(taskExternalId)
			if err := deliverSatisfiedDurableEventLogEntryToSession(
				invocation,
				taskExtId,
				result.MemoResult.InvocationCount,
				result.MemoResult.BranchId,
				result.MemoResult.NodeId,
				result.MemoResult.ResultPayload,
				nil,
				false,
				nil,
			); err != nil {
				d.logDurableTaskRequestError(fmt.Errorf("failed to deliver satisfied entry for node %d: %w", result.MemoResult.NodeId, err))
			}
		}
	case enums.V1DurableEventLogKindWAITFOR:
		if result.WaitForResult.IsSatisfied {
			taskExtId, _ := uuid.Parse(taskExternalId)
			if err := deliverSatisfiedDurableEventLogEntryToSession(
				invocation,
				taskExtId,
				result.WaitForResult.InvocationCount,
				result.WaitForResult.BranchId,
				result.WaitForResult.NodeId,
				result.WaitForResult.ResultPayload,
				result.WaitForResult.SatisfiedOrder,
				false,
				nil,
			); err != nil {
				d.logDurableTaskRequestError(fmt.Errorf("failed to deliver satisfied entry for node %d: %w", result.WaitForResult.NodeId, err))
			}
		}
	default:
		d.logDurableTaskRequestError(fmt.Errorf("unknown durable event log kind: %s", result.Kind))
	}
}

func (d *DispatcherServiceImpl) handleMemo(
	ctx context.Context,
	invocation *durableTaskInvocation,
	req *contracts.DurableTaskMemoRequest,
) error {
	ctx, span := telemetry.NewSpan(ctx, "dispatcher.handle-memo")
	defer span.End()

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "tenant_id", Value: invocation.tenantId},
		telemetry.AttributeKV{Key: "durable_task_external_id", Value: req.DurableTaskExternalId},
		telemetry.AttributeKV{Key: "invocation_count", Value: req.InvocationCount},
	)

	taskExternalId, err := uuid.Parse(req.DurableTaskExternalId)
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid durable_task_external_id: %v", err))
	}

	if err := v1.ValidateJSONB(req.Payload, "memo payload"); err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}

	d.analytics.Count(ctx, analytics.DurableTask, analytics.Memo)

	task, err := d.repo.Tasks().GetTaskByExternalId(ctx, invocation.tenantId, taskExternalId, false)
	if err != nil {
		return fmt.Errorf("failed to get task: %w", err)
	}

	ingestionResult, err := d.repo.DurableEvents().IngestDurableTaskEvent(ctx, v1.IngestDurableTaskEventOpts{
		BaseIngestEventOpts: &v1.BaseIngestEventOpts{
			TenantId:        invocation.tenantId,
			Task:            task,
			Kind:            enums.V1DurableEventLogKindMEMO,
			InvocationCount: req.InvocationCount,
		},
		Memo: &v1.IngestMemoOpts{
			Payload: req.Payload,
			MemoKey: req.Key,
			Label:   req.Label,
		},
	})

	var nde *v1.NonDeterminismError
	var sie *v1.StaleInvocationError

	switch {
	case err != nil && errors.As(err, &nde):
		return d.sendNonDeterminismError(invocation, nde, req.InvocationCount)
	case err != nil && errors.As(err, &sie):
		return d.sendStaleInvocationEviction(invocation, sie)
	case err != nil:
		return fmt.Errorf("failed to ingest memo event: %w", err)
	}

	err = invocation.send(&contracts.DurableTaskResponse{
		Message: &contracts.DurableTaskResponse_MemoAck{
			MemoAck: &contracts.DurableTaskEventMemoAckResponse{
				Ref: newEntryRef(req.DurableTaskExternalId, req.InvocationCount, v1.NodeIdBranchIdTuple{
					NodeId:   ingestionResult.MemoResult.NodeId,
					BranchId: ingestionResult.MemoResult.BranchId,
				}),
				MemoAlreadyExisted: ingestionResult.MemoResult.AlreadyExisted,
				MemoResultPayload:  ingestionResult.MemoResult.ResultPayload,
			},
		},
	})
	if err != nil {
		return fmt.Errorf("failed to send memo ack: %w", err)
	}

	d.deliverSatisfiedEntries(invocation, req.DurableTaskExternalId, ingestionResult)

	return nil
}

func (d *DispatcherServiceImpl) handleTriggerRuns(
	ctx context.Context,
	invocation *durableTaskInvocation,
	req *contracts.DurableTaskTriggerRunsRequest,
) error {
	ctx, span := telemetry.NewSpan(ctx, "dispatcher.handle-trigger-runs")
	defer span.End()

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "tenant_id", Value: invocation.tenantId},
		telemetry.AttributeKV{Key: "durable_task_external_id", Value: req.DurableTaskExternalId},
		telemetry.AttributeKV{Key: "invocation_count", Value: req.InvocationCount},
		telemetry.AttributeKV{Key: "trigger_opts_count", Value: len(req.TriggerOpts)},
	)

	taskExternalId, err := uuid.Parse(req.DurableTaskExternalId)
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid durable_task_external_id: %v", err))
	}

	for _, w := range req.TriggerOpts {
		d.analytics.Count(ctx, analytics.WorkflowRun, analytics.Create, analytics.Props(
			"parent_is_durable_task", w.ParentTaskRunExternalId != nil,
			"has_priority", w.Priority != nil,
			"is_child", w.ParentId != nil,
			"has_additional_meta", w.AdditionalMetadata != nil,
			"has_desired_worker_id", w.DesiredWorkerId != nil,
			"has_desired_worker_labels", len(w.DesiredWorkerLabels) > 0,
		))
	}

	task, err := d.repo.Tasks().GetTaskByExternalId(ctx, invocation.tenantId, taskExternalId, false)
	if err != nil {
		return fmt.Errorf("failed to get task: %w", err)
	}

	triggerOpts := make([]*v1.WorkflowNameTriggerOpts, 0, len(req.TriggerOpts))
	for _, triggerReq := range req.TriggerOpts {
		triggerTaskData, triggerErr := d.repo.Triggers().NewTriggerTaskData(ctx, invocation.tenantId, triggerReq, task)
		if triggerErr != nil {
			return connect.NewError(connect.CodeInternal, fmt.Errorf("failed to create trigger options: %v", triggerErr))
		}

		if err := v1.ValidateJSONB(triggerTaskData.Data, "payload"); err != nil {
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid trigger for workflow %s: %w", triggerReq.Name, err))
		}

		if err := v1.ValidateJSONB(triggerTaskData.AdditionalMetadata, "additionalMetadata"); err != nil {
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid trigger for workflow %s: %w", triggerReq.Name, err))
		}

		// only a worker or an operator can open a durable task stream
		triggerTaskData.TriggeredByWorker = true

		triggerOpts = append(triggerOpts, &v1.WorkflowNameTriggerOpts{
			TriggerTaskData: triggerTaskData,
		})
	}

	ingestionResult, err := d.repo.DurableEvents().IngestDurableTaskEvent(ctx, v1.IngestDurableTaskEventOpts{
		BaseIngestEventOpts: &v1.BaseIngestEventOpts{
			TenantId:        invocation.tenantId,
			Task:            task,
			Kind:            enums.V1DurableEventLogKindRUN,
			InvocationCount: req.InvocationCount,
		},
		TriggerRuns: &v1.IngestTriggerRunsOpts{
			TriggerOpts: triggerOpts,
		},
	})

	var nde *v1.NonDeterminismError
	var sie *v1.StaleInvocationError

	switch {
	case err != nil && errors.As(err, &nde):
		return d.sendNonDeterminismError(invocation, nde, req.InvocationCount)
	case err != nil && errors.As(err, &sie):
		return d.sendStaleInvocationEviction(invocation, sie)
	case err != nil:
		return fmt.Errorf("failed to ingest trigger runs event: %w", err)
	}

	ackResp := &contracts.DurableTaskEventTriggerRunsAckResponse{
		DurableTaskExternalId: req.DurableTaskExternalId,
		InvocationCount:       req.InvocationCount,
	}

	for _, entry := range ingestionResult.TriggerRunsResult.Entries {
		ackResp.RunEntries = append(ackResp.RunEntries, &contracts.DurableTaskRunAckEntry{
			NodeId:                entry.NodeId,
			BranchId:              entry.BranchId,
			WorkflowRunExternalId: entry.WorkflowRunExternalId.String(),
		})
	}

	if pending := ingestionResult.TriggerRunsResult.PendingTriggers; len(pending) > 0 {
		entries := make([]tasktypes.PendingDurableRunTriggerPayload, len(pending))

		for i, p := range pending {
			entries[i] = tasktypes.PendingDurableRunTriggerPayload{
				NodeId:      p.NodeId,
				BranchId:    p.BranchId,
				TriggerOpts: p.TriggerOpts,
			}
		}

		msg, msgErr := tasktypes.DurableRunTriggerTaskMessage(invocation.tenantId, tasktypes.DurableRunTriggerMessage{
			DurableTaskId:         task.ID,
			DurableTaskInsertedAt: task.InsertedAt,
			DurableTaskExternalId: task.ExternalID,
			Entries:               entries,
		})
		if msgErr != nil {
			return fmt.Errorf("failed to build durable run trigger message: %w", msgErr)
		}

		// publish before acking: if this is lost, the child task never gets created and the
		// durable task would hang forever with no other recovery path, so treat it as fatal
		// to the RPC rather than best-effort
		if sendErr := d.mq.SendMessage(ctx, msgqueue.TASK_PROCESSING_QUEUE, msg); sendErr != nil {
			return fmt.Errorf("failed to enqueue durable run trigger: %w", sendErr)
		}
	}

	err = invocation.send(&contracts.DurableTaskResponse{
		Message: &contracts.DurableTaskResponse_TriggerRunsAck{
			TriggerRunsAck: ackResp,
		},
	})
	if err != nil {
		return fmt.Errorf("failed to send trigger runs ack: %w", err)
	}

	d.deliverSatisfiedEntries(invocation, req.DurableTaskExternalId, ingestionResult)

	return nil
}

func (d *DispatcherServiceImpl) handleWaitFor(
	ctx context.Context,
	invocation *durableTaskInvocation,
	req *contracts.DurableTaskWaitForRequest,
) error {
	ctx, span := telemetry.NewSpan(ctx, "dispatcher.handle-wait-for")
	defer span.End()

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "tenant_id", Value: invocation.tenantId},
		telemetry.AttributeKV{Key: "durable_task_external_id", Value: req.DurableTaskExternalId},
		telemetry.AttributeKV{Key: "invocation_count", Value: req.InvocationCount},
	)

	taskExternalId, err := uuid.Parse(req.DurableTaskExternalId)
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid durable_task_external_id: %v", err))
	}

	var hasSleep, hasUserEvent bool
	if req.WaitForConditions != nil {
		hasSleep = len(req.WaitForConditions.SleepConditions) > 0
		hasUserEvent = len(req.WaitForConditions.UserEventConditions) > 0
	}
	d.analytics.Count(ctx, analytics.DurableTask, analytics.WaitFor, analytics.Props(
		"has_sleep", hasSleep,
		"has_user_event", hasUserEvent,
	))

	task, err := d.repo.Tasks().GetTaskByExternalId(ctx, invocation.tenantId, taskExternalId, false)
	if err != nil {
		return fmt.Errorf("failed to get task: %w", err)
	}

	var createConditionOpts []v1.CreateExternalSignalConditionOpt

	if req.WaitForConditions != nil {
		for _, condition := range req.WaitForConditions.SleepConditions {
			orGroupId, parseErr := uuid.Parse(condition.GetBase().GetOrGroupId())
			if parseErr != nil {
				return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("or group id is not a valid uuid: %v", parseErr))
			}
			createConditionOpts = append(createConditionOpts, v1.CreateExternalSignalConditionOpt{
				Kind:            v1.CreateExternalSignalConditionKindSLEEP,
				ReadableDataKey: condition.Base.ReadableDataKey,
				OrGroupId:       orGroupId,
				SleepFor:        &condition.SleepFor,
			})
		}

		for _, condition := range req.WaitForConditions.UserEventConditions {
			orGroupId, parseErr := uuid.Parse(condition.GetBase().GetOrGroupId())
			if parseErr != nil {
				return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("or group id is not a valid uuid: %v", parseErr))
			}

			var considerEventsSince *time.Time
			if condition.ConsiderEventsSince != nil {
				ces := condition.ConsiderEventsSince.AsTime()
				considerEventsSince = &ces
			}

			createConditionOpts = append(createConditionOpts, v1.CreateExternalSignalConditionOpt{
				Kind:                         v1.CreateExternalSignalConditionKindUSEREVENT,
				ReadableDataKey:              condition.Base.ReadableDataKey,
				OrGroupId:                    orGroupId,
				UserEventKey:                 &condition.UserEventKey,
				UserEventScope:               condition.EventScope,
				UserEventConsiderEventsSince: considerEventsSince,
				Expression:                   condition.Base.Expression,
			})
		}
	}

	var waitForLabel *string
	if label := req.GetLabel(); label != "" {
		waitForLabel = &label
	}

	ingestionResult, err := d.repo.DurableEvents().IngestDurableTaskEvent(ctx, v1.IngestDurableTaskEventOpts{
		BaseIngestEventOpts: &v1.BaseIngestEventOpts{
			TenantId:        invocation.tenantId,
			Task:            task,
			Kind:            enums.V1DurableEventLogKindWAITFOR,
			InvocationCount: req.InvocationCount,
		},
		WaitFor: &v1.IngestWaitForOpts{
			WaitForConditions: createConditionOpts,
			Label:             waitForLabel,
		},
	})

	var nde *v1.NonDeterminismError
	var sie *v1.StaleInvocationError

	switch {
	case err != nil && errors.As(err, &nde):
		return d.sendNonDeterminismError(invocation, nde, req.InvocationCount)
	case err != nil && errors.As(err, &sie):
		return d.sendStaleInvocationEviction(invocation, sie)
	case err != nil:
		return fmt.Errorf("failed to ingest wait_for event: %w", err)
	}

	err = invocation.send(&contracts.DurableTaskResponse{
		Message: &contracts.DurableTaskResponse_WaitForAck{
			WaitForAck: &contracts.DurableTaskEventWaitForAckResponse{
				Ref: newEntryRef(req.DurableTaskExternalId, req.InvocationCount, v1.NodeIdBranchIdTuple{
					NodeId:   ingestionResult.WaitForResult.NodeId,
					BranchId: ingestionResult.WaitForResult.BranchId,
				}),
			},
		},
	})
	if err != nil {
		return fmt.Errorf("failed to send wait_for ack: %w", err)
	}

	d.deliverSatisfiedEntries(invocation, req.DurableTaskExternalId, ingestionResult)

	return nil
}

func (d *DispatcherServiceImpl) handleCompleteMemo(
	ctx context.Context,
	invocation *durableTaskInvocation,
	req *contracts.DurableTaskCompleteMemoRequest,
) error {
	ctx, span := telemetry.NewSpan(ctx, "dispatcher.handle-complete-memo")
	defer span.End()

	telemetry.WithAttributes(span, telemetry.AttributeKV{Key: "tenant_id", Value: invocation.tenantId})

	if req.Ref == nil {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("ref is required"))
	}

	taskExternalId, err := uuid.Parse(req.Ref.DurableTaskExternalId)
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid durable_task_external_id: %v", err))
	}

	if err := v1.ValidateJSONB(req.Payload, "memo payload"); err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}

	d.analytics.Count(ctx, analytics.DurableTask, analytics.Memo)

	err = d.repo.DurableEvents().CompleteMemoEntry(ctx, v1.CompleteMemoEntryOpts{
		TenantId:        invocation.tenantId,
		TaskExternalId:  taskExternalId,
		InvocationCount: req.Ref.InvocationCount,
		BranchId:        req.Ref.BranchId,
		NodeId:          req.Ref.NodeId,
		MemoKey:         req.MemoKey,
		Payload:         req.Payload,
	})
	if err != nil {
		return fmt.Errorf("failed to complete memo entry: %w", err)
	}

	return nil
}

func (d *DispatcherServiceImpl) sendEvictionError(invocation *durableTaskInvocation, req *contracts.DurableTaskEvictInvocationRequest, errMsg string) error {
	return invocation.send(&contracts.DurableTaskResponse{
		Message: &contracts.DurableTaskResponse_Error{
			Error: &contracts.DurableTaskErrorResponse{
				Ref: &contracts.DurableEventLogEntryRef{
					DurableTaskExternalId: req.DurableTaskExternalId,
					InvocationCount:       req.InvocationCount,
				},
				ErrorType:    contracts.DurableTaskErrorType_DURABLE_TASK_ERROR_TYPE_UNSPECIFIED,
				ErrorMessage: errMsg,
			},
		},
	})
}

func (d *DispatcherServiceImpl) handleEvictInvocation(
	ctx context.Context,
	invocation *durableTaskInvocation,
	req *contracts.DurableTaskEvictInvocationRequest,
) error {
	ctx, span := telemetry.NewSpan(ctx, "dispatcher.handle-evict-invocation")
	defer span.End()

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "tenant_id", Value: invocation.tenantId},
		telemetry.AttributeKV{Key: "durable_task_external_id", Value: req.DurableTaskExternalId},
		telemetry.AttributeKV{Key: "invocation_count", Value: req.InvocationCount},
	)

	taskExternalId, err := uuid.Parse(req.DurableTaskExternalId)
	if err != nil {
		return d.sendEvictionError(invocation, req, fmt.Sprintf("invalid durable_task_external_id: %v", err))
	}

	if _, err := d.evictDurableTask(ctx, invocation.tenantId, taskExternalId, req.InvocationCount, durableEvictionMessage(req)); err != nil {
		d.l.Error().Err(err).Msg("failed to evict durable task")
		return d.sendEvictionError(invocation, req, "failed to evict task")
	}

	return invocation.send(&contracts.DurableTaskResponse{
		Message: &contracts.DurableTaskResponse_EvictionAck{
			EvictionAck: &contracts.DurableTaskEvictionAckResponse{
				InvocationCount:       req.InvocationCount,
				DurableTaskExternalId: req.DurableTaskExternalId,
			},
		},
	})
}

func durableEvictionMessage(req *contracts.DurableTaskEvictInvocationRequest) string {
	if reason := req.GetReason(); reason != "" {
		return reason
	}
	return "Task paused and evicted from worker"
}

func (d *DispatcherServiceImpl) evictDurableTask(
	ctx context.Context,
	tenantId uuid.UUID,
	taskExternalId uuid.UUID,
	invocationCount int32,
	reason string,
) (*v1.EvictTaskResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	d.analytics.Count(ctx, analytics.DurableTask, analytics.Evict)

	task, err := d.repo.Tasks().GetTaskByExternalId(ctx, tenantId, taskExternalId, true)
	if errors.Is(err, pgx.ErrNoRows) {
		// This only happens if we dropped the task by retention, so there's nothing we can do here and should stop trying to evict.
		// Reporting it as evicted makes callers send the worker or operator a server eviction notice, so it stops holding the run.
		d.l.Warn().Str("task_external_id", taskExternalId.String()).Msg("skipping eviction of durable task with no task row")
		return &v1.EvictTaskResult{WasEvicted: true}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("task not found: %w", err)
	}

	// An eviction request from an older invocation (e.g. a timed out ordered release held by a
	// previous session) must not evict the newer invocation that replaced it: the notice would
	// be dropped by the worker's invocation-count check, leaving the run evicted in the
	// database while its worker keeps executing it.
	idInsertedAt := v1.IdInsertedAt{ID: task.ID, InsertedAtUnixMicros: task.InsertedAt.Time.UnixMicro()}

	currentCounts, err := d.repo.DurableEvents().GetDurableTaskInvocationCounts(ctx, tenantId, []v1.IdInsertedAt{idInsertedAt})
	if err != nil {
		return nil, fmt.Errorf("failed to get current invocation count: %w", err)
	}

	if current, ok := currentCounts[idInsertedAt]; ok && current != nil && invocationCount < *current {
		d.l.Warn().Msgf(
			"skipping eviction of durable task %s: requested for invocation %d but current invocation is %d",
			taskExternalId, invocationCount, *current,
		)
		return &v1.EvictTaskResult{}, nil
	}

	evictRes, err := d.repo.Tasks().EvictTask(ctx, tenantId, v1.TaskIdInsertedAtRetryCount{
		Id:         task.ID,
		InsertedAt: task.InsertedAt,
		RetryCount: task.RetryCount,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to evict task: %w", err)
	}

	if !evictRes.HasUnsatisfiedEntries {
		// see comment on the `EvictTaskResult` - if the evicted task has no unsatisfied entries, we have to immediately restore it,
		// otherwise it can hang forever since nothing will ever wake it up. note that this does cause some churn, but I think that's okay
		// in exchange for not hitting the indefinitely hang case
		restoreMsg, msgErr := tasktypes.DurableRestoreTaskMessage(tenantId, task.ExternalID, "all durable events satisfied at eviction time")
		if msgErr != nil {
			return nil, fmt.Errorf("failed to build restore message: %w", msgErr)
		}

		if sendErr := d.mq.SendMessage(ctx, msgqueue.TASK_PROCESSING_QUEUE, restoreMsg); sendErr != nil {
			return nil, fmt.Errorf("failed to publish restore message: %w", sendErr)
		}
	}

	if evictRes.WasEvicted {
		msg, err := tasktypes.MonitoringEventMessageFromInternal(
			tenantId,
			tasktypes.CreateMonitoringEventPayload{
				TaskId:                 task.ID,
				TaskInsertedAt:         task.InsertedAt,
				RetryCount:             task.RetryCount,
				DurableInvocationCount: invocationCount,
				EventTimestamp:         time.Now(),
				EventType:              enums.V1EventTypeOlapDURABLEEVICTED,
				EventMessage:           reason,
			},
		)
		if err != nil {
			d.l.Warn().Err(err).Msg("failed to build DURABLE_EVICTED monitoring message")
		} else if err := d.pubBuffer.Pub(ctx, msgqueue.OLAP_QUEUE, msg, false); err != nil {
			d.l.Warn().Err(err).Msg("failed to publish DURABLE_EVICTED to OLAP")
		}
	} else {
		d.l.Debug().Str("task_external_id", taskExternalId.String()).Msg("eviction skipped, task likely already timed out")
	}

	return evictRes, nil
}

func (d *DispatcherServiceImpl) handleWorkerStatus(
	ctx context.Context,
	invocation *durableTaskInvocation,
	req *contracts.DurableTaskWorkerStatusRequest,
) error {
	ctx, span := telemetry.NewSpan(ctx, "dispatcher.handle-worker-status")
	defer span.End()

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "tenant_id", Value: invocation.tenantId},
		telemetry.AttributeKV{Key: "waiting_entries_count", Value: len(req.WaitingEntries)},
	)

	for _, received := range req.ReceivedSatisfiedOrders {
		taskExternalId, err := uuid.Parse(received.DurableTaskExternalId)
		if err != nil {
			d.l.Warn().Err(err).Msgf("invalid durable_task_external_id in worker_status received_satisfied_orders: %s", received.DurableTaskExternalId)
			continue
		}

		key := orderedReleaseKey{taskExternalId: taskExternalId, invocationCount: received.InvocationCount}
		if err := invocation.resumeOrderedRelease(key, received.HighestReceivedSatisfiedOrder); err != nil {
			d.l.Error().Err(err).Msgf("failed to resume ordered release for task %s", taskExternalId)
		}
	}

	if len(req.WaitingEntries) == 0 {
		return nil
	}

	uniqueExternalIds := make(map[uuid.UUID]int32)
	waiting := make([]v1.TaskExternalIdNodeIdBranchId, 0, len(req.WaitingEntries))

	for _, cb := range req.WaitingEntries {
		taskExternalId, err := uuid.Parse(cb.DurableTaskExternalId)
		if err != nil {
			d.l.Warn().Err(err).Msgf("invalid durable_task_external_id in worker_status: %s", cb.DurableTaskExternalId)
			continue
		}

		uniqueExternalIds[taskExternalId] = cb.InvocationCount

		waiting = append(waiting, v1.TaskExternalIdNodeIdBranchId{
			TaskExternalId: taskExternalId,
			NodeId:         cb.NodeId,
			BranchId:       cb.BranchId,
		})
	}

	if len(waiting) == 0 {
		return nil
	}

	invocation.keepReleasesOfWaitingTasks(uniqueExternalIds)

	staleExternalIds := make(map[uuid.UUID]struct{})
	var taskInsertedAtRange v1.TaskInsertedAtRange

	if len(uniqueExternalIds) > 0 {
		externalIds := make([]uuid.UUID, 0, len(uniqueExternalIds))
		for extId := range uniqueExternalIds {
			externalIds = append(externalIds, extId)
		}

		tasks, err := d.repo.Tasks().ResolveTaskExternalIds(ctx, invocation.tenantId, externalIds)
		if err != nil {
			return fmt.Errorf("failed to look up tasks for invocation count check in worker_status: %w", err)
		}
		if len(tasks) > 0 {
			idInsertedAts := make([]v1.IdInsertedAt, 0, len(tasks))
			taskIdToExternalId := make(map[v1.IdInsertedAt]uuid.UUID, len(tasks))

			for externalId, key := range tasks {
				idInsertedAts = append(idInsertedAts, key)
				taskIdToExternalId[key] = externalId
				taskInsertedAtRange.Extend(sqlchelpers.TimestamptzFromUnixMicros(key.InsertedAtUnixMicros))
			}

			idInsertedAtToInvocationCount, err := d.repo.DurableEvents().GetDurableTaskInvocationCounts(ctx, invocation.tenantId, idInsertedAts)
			if err != nil {
				return fmt.Errorf("failed to get invocation counts in worker_status: %w", err)
			}
			for key, currentCount := range idInsertedAtToInvocationCount {
				extId, ok := taskIdToExternalId[key]
				if !ok || currentCount == nil {
					continue
				}
				workerInvocationCount, has := uniqueExternalIds[extId]
				if !has {
					continue
				}
				if workerInvocationCount < *currentCount {
					staleExternalIds[extId] = struct{}{}

					// the stream loop registered this task for the session when the status
					// arrived, before the invocation count was known; a stale session must not
					// keep routing satisfied entries
					d.durableInvocations.CompareAndDelete(durableInvocationsKey{
						tenantId: invocation.tenantId,
						taskId:   extId,
					}, invocation)

					err = invocation.send(&contracts.DurableTaskResponse{
						Message: &contracts.DurableTaskResponse_ServerEvict{
							ServerEvict: &contracts.DurableTaskServerEvictNotice{
								DurableTaskExternalId: extId.String(),
								InvocationCount:       workerInvocationCount,
								Reason:                fmt.Sprintf("stale invocation: server has %d, worker sent %d", *currentCount, workerInvocationCount),
							},
						},
					})
					if err != nil {
						d.l.Error().Err(err).Msgf("failed to send server eviction notification for task %s", extId.String())
					}
				}
			}
		}
	}

	callbacks, err := d.repo.DurableEvents().GetSatisfiedDurableEvents(ctx, invocation.tenantId, waiting, taskInsertedAtRange)
	if err != nil {
		return fmt.Errorf("failed to get satisfied callbacks: %w", err)
	}

	for _, cb := range callbacks {
		if err := d.deliverEntryCompleted(invocation, cb); err != nil {
			d.l.Error().Err(err).Msgf("failed to send event_log_entry for task %s node %d", cb.TaskExternalId, cb.NodeID)
		}
	}

	if invocation.isRunningOnOperator {
		d.evictIdleOperatorTasks(ctx, invocation, uniqueExternalIds, staleExternalIds, callbacks)
	}

	if invocation.releasePurgeDue() {
		d.evictTimedOutOrderedReleases(ctx, invocation)
		invocation.pruneIdleReleases(durableReleaseIdleTTL)
	}

	return nil
}

func (d *DispatcherServiceImpl) evictIdleOperatorTasks(
	ctx context.Context,
	invocation *durableTaskInvocation,
	waitingInvocationCounts map[uuid.UUID]int32,
	staleExternalIds map[uuid.UUID]struct{},
	satisfiedCallbacks []*v1.SatisfiedEventWithPayload,
) {
	tasksWithSatisfiedEntries := enumerables.ToSet(satisfiedCallbacks, func(cb *v1.SatisfiedEventWithPayload) uuid.UUID {
		return cb.TaskExternalId
	})

	for taskExternalId, invocationCount := range waitingInvocationCounts {
		if _, isStale := staleExternalIds[taskExternalId]; isStale {
			continue
		}
		if _, hasSatisfied := tasksWithSatisfiedEntries[taskExternalId]; hasSatisfied {
			continue
		}

		const reason = "operator run is blocked waiting on durable events"

		evictRes, err := d.evictDurableTask(ctx, invocation.tenantId, taskExternalId, invocationCount, reason)
		if err != nil {
			logger.ShutdownAware(ctx, d.l, err, zerolog.ErrorLevel).Err(err).Str("task_external_id", taskExternalId.String()).Msg("failed to auto-evict operator durable task")
			continue
		}

		if !evictRes.WasEvicted {
			continue
		}

		err = invocation.send(&contracts.DurableTaskResponse{
			Message: &contracts.DurableTaskResponse_ServerEvict{
				ServerEvict: &contracts.DurableTaskServerEvictNotice{
					DurableTaskExternalId: taskExternalId.String(),
					InvocationCount:       invocationCount,
					Reason:                reason,
				},
			},
		})
		if err != nil {
			d.l.Error().Err(err).Str("task_external_id", taskExternalId.String()).Msg("failed to send eviction notice to operator session")
		}
	}
}

// durableOrderedReleaseGapTimeout bounds how long a held EntryCompleted may wait for a
// missing lower satisfied_order before the invocation is evicted to restart cleanly.
const durableOrderedReleaseGapTimeout = 60 * time.Second

// durableReleaseIdleTTL bounds how long a release with nothing held is kept after its last
// delivery, or after the worker last reported its task as waiting. Task completion is reported on
// the worker's action stream, which this session never sees, so every finished invocation leaves a
// release behind until it ages out and a long TTL grows the map with every task ever completed on
// the session. A pruned release is rebuilt from the highest satisfied_order the worker reports for
// invocations with a pending callback.
const durableReleaseIdleTTL = 5 * time.Minute

// durableReleasePurgeInterval bounds how often the gap-timeout and idle purges walk the whole
// release map. Workers send worker_status on every callback registration, not just on a timer,
// so purging on each one would cost O(registration rate x live releases).
const durableReleasePurgeInterval = 5 * time.Second

func (s *durableTaskInvocation) releasePurgeDue() bool {
	s.releasesMu.Lock()
	defer s.releasesMu.Unlock()

	if time.Since(s.lastPurgeAt) < durableReleasePurgeInterval {
		return false
	}

	s.lastPurgeAt = time.Now()
	return true
}

func (d *DispatcherServiceImpl) evictTimedOutOrderedReleases(ctx context.Context, invocation *durableTaskInvocation) {
	for _, timedOut := range invocation.timedOutOrderedReleases(durableOrderedReleaseGapTimeout) {
		key := timedOut.key
		reason := fmt.Sprintf(
			"satisfied entries with satisfied_order %v were held for over %s waiting for satisfied_order %d, which had not arrived when the hold timed out",
			timedOut.heldSatisfiedOrders, durableOrderedReleaseGapTimeout, timedOut.missingSatisfiedOrder,
		)

		evictRes, err := d.evictDurableTask(ctx, invocation.tenantId, key.taskExternalId, key.invocationCount, reason)
		if err != nil {
			d.l.Error().Err(err).Msgf("failed to evict durable task %s for timed out ordered release", key.taskExternalId)
			continue
		}

		if !evictRes.WasEvicted {
			invocation.clearRelease(key)
			continue
		}

		d.l.Error().Msgf("durable task %s (invocation %d) evicted: %s", key.taskExternalId, key.invocationCount, reason)

		if err := invocation.send(&contracts.DurableTaskResponse{
			Message: &contracts.DurableTaskResponse_ServerEvict{
				ServerEvict: &contracts.DurableTaskServerEvictNotice{
					DurableTaskExternalId: key.taskExternalId.String(),
					InvocationCount:       key.invocationCount,
					Reason:                reason,
				},
			},
		}); err != nil {
			d.l.Error().Err(err).Msgf("failed to send server eviction for timed out ordered release on task %s", key.taskExternalId)
		}

		invocation.clearRelease(key)
	}
}

func (d *DispatcherServiceImpl) deliverEntryCompleted(invocation *durableTaskInvocation, cb *v1.SatisfiedEventWithPayload) error {
	ref := &contracts.DurableEventLogEntryRef{
		DurableTaskExternalId: cb.TaskExternalId.String(),
		InvocationCount:       cb.InvocationCount,
		BranchId:              cb.BranchID,
		NodeId:                cb.NodeID,
	}
	resp := &contracts.DurableTaskEventLogEntryCompletedResponse{
		Ref:            ref,
		Payload:        cb.Result,
		SatisfiedOrder: cb.SatisfiedOrder,
	}
	if cb.ChildTaskIsFailure {
		resp.Payload = nil
		resp.IsFailure = true
		resp.ErrorMessage = cb.ChildTaskErrorMessage
	}
	return invocation.deliverOrdered(cb.TaskExternalId, cb.InvocationCount, cb.SatisfiedOrder, &contracts.DurableTaskResponse{
		Message: &contracts.DurableTaskResponse_EntryCompleted{
			EntryCompleted: resp,
		},
	})
}

// ErrNoActiveDurableInvocation is returned by DeliverSatisfiedDurableEventLogEntry when this
// dispatcher has no in-memory durable session for the task -- typically because an engine restart
// wiped it and the worker has not reconnected yet, catching this error so that messages get sent do the DLQ
// lets DispatchCallbacks re-route it once the worker reconnects to a live dispatcher.
var ErrNoActiveDurableInvocation = errors.New("no active durable invocation found")

func (d *DispatcherServiceImpl) DeliverSatisfiedDurableEventLogEntry(tenantId uuid.UUID, taskExternalId uuid.UUID, invocationCount int32, branchId, nodeId int64, payload []byte, satisfiedOrder *int64, isFailure bool, errorMessage *string) error {
	inv, ok := d.durableInvocations.Load(durableInvocationsKey{
		tenantId: tenantId,
		taskId:   taskExternalId,
	})

	if !ok {
		return fmt.Errorf("%w for task %s", ErrNoActiveDurableInvocation, taskExternalId)
	}

	return deliverSatisfiedDurableEventLogEntryToSession(inv, taskExternalId, invocationCount, branchId, nodeId, payload, satisfiedOrder, isFailure, errorMessage)
}

func deliverSatisfiedDurableEventLogEntryToSession(inv *durableTaskInvocation, taskExternalId uuid.UUID, invocationCount int32, branchId, nodeId int64, payload []byte, satisfiedOrder *int64, isFailure bool, errorMessage *string) error {
	ref := &contracts.DurableEventLogEntryRef{
		DurableTaskExternalId: taskExternalId.String(),
		InvocationCount:       invocationCount,
		BranchId:              branchId,
		NodeId:                nodeId,
	}
	resp := &contracts.DurableTaskEventLogEntryCompletedResponse{
		Ref:            ref,
		Payload:        payload,
		SatisfiedOrder: satisfiedOrder,
	}
	if isFailure {
		resp.Payload = nil
		resp.IsFailure = true
		resp.ErrorMessage = errorMessage
	}
	return inv.deliverOrdered(taskExternalId, invocationCount, satisfiedOrder, &contracts.DurableTaskResponse{
		Message: &contracts.DurableTaskResponse_EntryCompleted{
			EntryCompleted: resp,
		},
	})
}

func (d *DispatcherServiceImpl) replayDAGStepChild(ctx context.Context, tenantId, childExternalId uuid.UUID) error {
	childTasks, err := d.repo.Tasks().FlattenExternalIds(ctx, tenantId, []uuid.UUID{childExternalId})
	if err != nil {
		return fmt.Errorf("failed to look up child task %s for replay: %w", childExternalId, err)
	}

	if len(childTasks) == 0 {
		return fmt.Errorf("child task %s not found for replay", childExternalId)
	}

	replayTasks := make([]tasktypes.TaskIdInsertedAtRetryCountWithExternalId, 0, len(childTasks))

	for _, ct := range childTasks {
		replayTasks = append(replayTasks, tasktypes.TaskIdInsertedAtRetryCountWithExternalId{
			TaskIdInsertedAtRetryCount: v1.TaskIdInsertedAtRetryCount{
				Id:         ct.ID,
				InsertedAt: ct.InsertedAt,
				RetryCount: ct.RetryCount,
			},
			WorkflowRunExternalId: ct.WorkflowRunID,
			TaskExternalId:        ct.ExternalID,
		})
	}

	msg, err := msgqueue.NewTenantMessage(
		tenantId,
		msgqueue.MsgIDReplayTasks,
		false,
		true,
		tasktypes.ReplayTasksPayload{Tasks: replayTasks},
	)

	if err != nil {
		return fmt.Errorf("failed to create replay message for child task %s: %w", childExternalId, err)
	}

	if err := d.mq.SendMessage(ctx, msgqueue.TASK_PROCESSING_QUEUE, msg); err != nil {
		return fmt.Errorf("failed to send replay message for child task %s: %w", childExternalId, err)
	}

	return nil
}

func (d *DispatcherServiceImpl) TriggerDAGSteps(ctx context.Context, tenantId uuid.UUID, reqs []*operator.DAGStepTriggerRequest) ([]*operator.DAGStepTriggerResult, error) {
	if len(reqs) == 0 {
		return nil, nil
	}

	first := reqs[0]

	for _, req := range reqs[1:] {
		if req.ParentTaskExternalId != first.ParentTaskExternalId || req.InvocationCount != first.InvocationCount {
			return nil, fmt.Errorf("every step in a batch must belong to the same orchestrator invocation")
		}
	}

	task, err := d.repo.Tasks().GetTaskByExternalId(ctx, tenantId, first.ParentTaskExternalId, false)
	if err != nil {
		return nil, fmt.Errorf("task not found: %w", err)
	}

	orchestratorWorkflowRunId := task.ExternalID
	triggerOpts := make([]*v1.WorkflowNameTriggerOpts, len(reqs))

	var orchestratorPriority *int32
	if task.Priority.Valid {
		orchestratorPriority = &task.Priority.Int32
	}

	var orchestratorTriggeringEventKey *string
	if task.TriggeringEventKey.Valid {
		orchestratorTriggeringEventKey = &task.TriggeringEventKey.String
	}

	for i, req := range reqs {
		childIndex := int64(req.ChildIndex)
		stepLabel := req.ActionId
		if parts := strings.SplitN(req.ActionId, ":", 2); len(parts) == 2 {
			stepLabel = parts[1]
		}

		workflowVersionId := req.WorkflowVersionId
		actionId := req.ActionId

		triggerOpts[i] = &v1.WorkflowNameTriggerOpts{
			ReplayOrphanedChildren: true,
			ParentReExecuted:       req.ParentReExecuted,
			IsDagStepTrigger:       true,
			TriggerTaskData: &v1.TriggerTaskData{
				WorkflowName: req.WorkflowName,
				// Pin to the DAG's original version so a mid-run deploy can't retarget the step.
				WorkflowVersionId:         &workflowVersionId,
				TargetActionId:            &actionId,
				UserMessage:               &stepLabel,
				Data:                      []byte(req.Input),
				AdditionalMetadata:        req.AdditionalMetadata,
				AuthContext:               task.AuthContext,
				ParentExternalId:          &task.ExternalID,
				ParentTaskId:              &task.ID,
				ParentTaskInsertedAt:      &task.InsertedAt.Time,
				ChildIndex:                &childIndex,
				DagParentTaskRunIds:       req.DagParentTaskRunIds,
				IsSkipped:                 req.IsSkipped,
				IsCancelled:               req.IsCancelled,
				DesiredWorkerLabels:       req.DesiredWorkerLabels,
				Priority:                  orchestratorPriority,
				DesiredWorkerId:           task.DesiredWorkerID,
				TriggeringEventExternalId: task.TriggeringEventExternalID,
				TriggeringEventKey:        orchestratorTriggeringEventKey,
				WorkflowRunId:             &orchestratorWorkflowRunId,
				OlapDagId:                 &task.ID,
				OlapDagInsertedAt:         &task.InsertedAt.Time,

				OrchestratorPayloadReferenceId: task.PayloadReferenceID,
			},
		}
	}

	ingestionResult, err := d.repo.DurableEvents().IngestDurableTaskEvent(ctx, v1.IngestDurableTaskEventOpts{
		BaseIngestEventOpts: &v1.BaseIngestEventOpts{
			TenantId:        tenantId,
			Task:            task,
			Kind:            enums.V1DurableEventLogKindRUN,
			InvocationCount: first.InvocationCount,
		},
		TriggerRuns: &v1.IngestTriggerRunsOpts{
			TriggerOpts: triggerOpts,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to ingest durable task event: %w", err)
	}

	var dags []*v1.DAGWithData
	var tasks []*v1.V1TaskWithPayload

	if pending := ingestionResult.TriggerRunsResult.PendingTriggers; len(pending) > 0 {
		createdTasks, createdDags, celFailures, triggerErr := d.repo.DurableEvents().TriggerPendingRunEntries(ctx, tenantId, []v1.TriggerPendingRunEntriesOpt{{
			Task:        task,
			PendingRuns: pending,
		}})

		if triggerErr != nil {
			return nil, fmt.Errorf("failed to trigger pending durable runs for dag steps: %w", triggerErr)
		}

		if len(celFailures) > 0 {
			return nil, &operator.DAGStepCELFailureError{ActionId: first.ActionId, Message: celFailures[0].ErrorMessage}
		}

		tasks = createdTasks
		dags = createdDags
	}

	if len(dags) > 0 || len(tasks) > 0 {
		if sigErr := d.triggerWriter.SignalCreated(ctx, tenantId, tasks, dags); sigErr != nil {
			d.l.Error().Err(sigErr).Msg("failed to signal created tasks/dags for dag step trigger")
		}
	}

	// the ingest resolves each request's child external id in place and returns entries ordered
	// by node id, so results are matched back to requests through that id
	entryByChildExternalId := make(map[uuid.UUID]*v1.IngestTriggerRunsEntry, len(ingestionResult.TriggerRunsResult.Entries))

	for _, entry := range ingestionResult.TriggerRunsResult.Entries {
		entryByChildExternalId[entry.WorkflowRunExternalId] = entry
	}

	invocationCount := ingestionResult.TriggerRunsResult.InvocationCount
	results := make([]*operator.DAGStepTriggerResult, len(reqs))
	satisfiedEntries := make([]*v1.IngestTriggerRunsEntry, 0, len(reqs))

	var replayErr error

	for i, req := range reqs {
		entry, ok := entryByChildExternalId[triggerOpts[i].ExternalId]

		if !ok {
			return nil, &operator.DAGStepLogEntryMismatchError{ActionId: req.ActionId}
		}

		if entry.IsSatisfied {
			satisfiedEntries = append(satisfiedEntries, entry)
		}

		if entry.ChildNeedsReplay {
			replayErr = errors.Join(replayErr, d.replayDAGStepChild(ctx, tenantId, entry.WorkflowRunExternalId))
		}

		results[i] = &operator.DAGStepTriggerResult{
			NodeId:                entry.NodeId,
			BranchId:              entry.BranchId,
			WorkflowRunExternalId: entry.WorkflowRunExternalId,
			IsSatisfied:           entry.IsSatisfied,
			ResultPayload:         entry.ResultPayload,
			IsFailure:             entry.ChildTaskIsFailure,
			ErrorMessage:          entry.ChildTaskErrorMessage,
			ReExecuted:            entry.ReExecuted,
		}
	}

	// the operator is blocked in this call and its session channel is unbuffered
	go func() {
		for _, entry := range satisfiedEntries {
			d.deliverSatisfiedDAGStep(tenantId, task.ExternalID, invocationCount, entry)
		}
	}()

	return results, replayErr
}

func (d *DispatcherServiceImpl) deliverSatisfiedDAGStep(tenantId, orchestratorExternalId uuid.UUID, invocationCount int32, entry *v1.IngestTriggerRunsEntry) {
	err := d.DeliverSatisfiedDurableEventLogEntry(
		tenantId,
		orchestratorExternalId,
		invocationCount,
		entry.BranchId,
		entry.NodeId,
		entry.ResultPayload,
		entry.SatisfiedOrder,
		entry.ChildTaskIsFailure,
		entry.ChildTaskErrorMessage,
	)

	operatorSessionAlreadyEnded := errors.Is(err, errDurableTaskSessionClosed) || errors.Is(err, context.Canceled) || errors.Is(err, ErrNoActiveDurableInvocation)

	switch {
	case err == nil:
	case operatorSessionAlreadyEnded:
		d.l.Debug().Err(err).Msgf("dag operator session ended before the satisfied dag step entry was delivered for task %s node %d", orchestratorExternalId, entry.NodeId)
	default:
		d.l.Error().Err(err).Msgf("failed to deliver the satisfied dag step entry for task %s node %d", orchestratorExternalId, entry.NodeId)
	}
}

// CancelDAGChildren cancels already-triggered DAG children on the operator's behalf, since it
// has no direct message-queue access; mirrors the admin CancelTasks path.
func (d *DispatcherServiceImpl) CancelDAGChildren(ctx context.Context, tenantId uuid.UUID, taskExternalIds []uuid.UUID) error {
	if len(taskExternalIds) == 0 {
		return nil
	}

	tasks, err := d.repo.Tasks().FlattenExternalIds(ctx, tenantId, taskExternalIds)
	if err != nil {
		return fmt.Errorf("failed to look up dag children to cancel: %w", err)
	}

	if len(tasks) == 0 {
		return nil
	}

	tasksToCancel := make([]v1.TaskIdInsertedAtRetryCount, 0, len(tasks))

	for _, task := range tasks {
		tasksToCancel = append(tasksToCancel, v1.TaskIdInsertedAtRetryCount{
			Id:         task.ID,
			InsertedAt: task.InsertedAt,
			RetryCount: task.RetryCount,
		})
	}

	msg, err := msgqueue.NewTenantMessage(
		tenantId,
		msgqueue.MsgIDCancelTasks,
		false,
		true,
		tasktypes.CancelTasksPayload{Tasks: tasksToCancel},
	)

	if err != nil {
		return fmt.Errorf("failed to create cancel message for dag children: %w", err)
	}

	return d.mq.SendMessage(ctx, msgqueue.TASK_PROCESSING_QUEUE, msg)
}
