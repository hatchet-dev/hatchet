package v2

import (
	"context"
	"encoding/json"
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
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/hatchet-dev/hatchet/internal/services/dispatcher/contracts"
	v1contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

// labelsOf is the request's labels in key order, so the event header is the same for the same set.
func labelsOf(request map[string]*contracts.WorkerLabels) []repov2.WorkerLabel {
	labels := make([]repov2.WorkerLabel, 0, len(request))

	for _, key := range slices.Sorted(maps.Keys(request)) {
		labels = append(labels, repov2.WorkerLabel{Key: key, StrValue: request[key].StrValue, IntValue: request[key].IntValue})
	}

	return labels
}

func (d *Dispatcher) Register(ctx context.Context, tenantID uuid.UUID, request *contracts.WorkerRegisterRequest) (*contracts.WorkerRegisterResponse, error) {
	slots := request.SlotConfig

	if len(slots) == 0 {
		slots = map[string]int32{repov2.SlotTypeDefault: 100}

		if request.Slots != nil {
			slots[repov2.SlotTypeDefault] = *request.Slots
		}
	}

	opts := repov2.CreateWorkerOpts{
		Name:      request.WorkerName,
		ProcessID: d.processID,
		Actions:   request.Actions,
		Slots:     slots,
		Labels:    labelsOf(request.Labels),
	}

	if info := request.RuntimeInfo; info != nil {
		opts.SDK = &repov2.WorkerSDK{
			Language:        strings.ToLower(info.GetLanguage().String()),
			LanguageVersion: info.GetLanguageVersion(),
			Version:         info.GetSdkVersion(),
			OS:              info.GetOs(),
		}
	}

	workerID, err := d.repo.Views().RegisterWorker(ctx, tenantID, repov2.DefaultNamespace, opts)

	if err != nil {
		return nil, fmt.Errorf("could not create worker: %w", err)
	}

	return &contracts.WorkerRegisterResponse{
		TenantId:   tenantID.String(),
		WorkerId:   workerID.String(),
		WorkerName: request.WorkerName,
	}, nil
}

// worker resolves one of the tenant's workers, as NotFound when it is not the tenant's.
func (d *Dispatcher) worker(ctx context.Context, tenantID uuid.UUID, id string) (*repov2.Worker, error) {
	workerID, err := uuid.Parse(id)

	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid worker ID format: %s", id))
	}

	worker, err := d.repo.Views().GetWorker(ctx, tenantID, workerID)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("worker not found: %s", id))
		}

		return nil, err
	}

	return worker, nil
}

// Listen holds a worker's action stream. send must be safe to call until Listen returns.
func (d *Dispatcher) Listen(ctx context.Context, tenantID uuid.UUID, request *contracts.WorkerListenRequest, send func(*contracts.AssignedAction) error) error {
	worker, err := d.worker(ctx, tenantID, request.WorkerId)

	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	sw := &subscribedWorker{tenantID: tenantID, namespace: worker.Namespace, since: time.Now(), cancel: cancel, sendFn: send}

	// a session that was replaced by a newer listener of the same worker, or removed by
	// Unsubscribe, has nothing to record
	defer d.disconnect(tenantID, worker.Namespace, worker.ID, sw, repov2.WorkerDownStreamClosed)

	unlock := d.lockWorker(worker.ID)

	// the stream is in place before the scheduler hears of the worker
	d.workers.Store(worker.ID, sw)

	err = d.repo.Views().ListenerConnected(ctx, tenantID, worker.Namespace, worker.ID, d.processID)

	unlock()

	if err != nil {
		return fmt.Errorf("could not record worker listener: %w", err)
	}

	<-ctx.Done()

	return nil
}

// lockWorker takes the worker's stream lock (see workerMu) and returns its release, which forgets the
// lock when it leaves the worker without a stream here.
func (d *Dispatcher) lockWorker(workerID uuid.UUID) (unlock func()) {
	for {
		mu, _ := d.workerMu.LoadOrStore(workerID, &sync.Mutex{})
		mu.Lock()

		// forgotten while this call waited for it: whoever comes next takes a new one, so this
		// call must too
		if current, ok := d.workerMu.Load(workerID); !ok || current != mu {
			mu.Unlock()
			continue
		}

		return func() {
			if _, connected := d.workers.Load(workerID); !connected {
				d.workerMu.CompareAndDelete(workerID, mu)
			}

			mu.Unlock()
		}
	}
}

// Heartbeat appends WORKER_HEARTBEAT on whichever process receives it; the stream may be
// elsewhere, so the worker is read when this process does not hold it.
func (d *Dispatcher) Heartbeat(ctx context.Context, tenantID uuid.UUID, req *contracts.HeartbeatRequest) (*contracts.HeartbeatResponse, error) {
	workerID, err := uuid.Parse(req.WorkerId)

	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid worker ID format: %s", req.WorkerId))
	}

	var namespace string

	if sw, ok := d.workers.Load(workerID); ok && sw.tenantID == tenantID {
		namespace = sw.namespace
	} else {
		worker, err := d.worker(ctx, tenantID, req.WorkerId)

		if err != nil {
			return nil, err
		}

		namespace = worker.Namespace
	}

	if err := d.repo.Views().Heartbeat(ctx, tenantID, namespace, workerID); err != nil {
		return nil, err
	}

	return &contracts.HeartbeatResponse{}, nil
}

// disconnect takes the worker's stream out of the process and records that, if sw is still the
// stream in place.
func (d *Dispatcher) disconnect(tenantID uuid.UUID, namespace string, workerID uuid.UUID, sw *subscribedWorker, reason repov2.WorkerDownReason) {
	defer d.lockWorker(workerID)()

	if !d.workers.CompareAndDelete(workerID, sw) {
		return
	}

	cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := d.repo.Views().ListenerDisconnected(cleanupCtx, tenantID, namespace, workerID, d.processID, reason); err != nil {
		d.l.Error().Err(err).Str("worker_id", workerID.String()).Msg("v2 dispatcher: could not record worker disconnect")
	}
}

// Unsubscribe takes the worker's stream out of the process ahead of its close.
func (d *Dispatcher) Unsubscribe(ctx context.Context, tenantID uuid.UUID, request *contracts.WorkerUnsubscribeRequest) (*contracts.WorkerUnsubscribeResponse, error) {
	worker, err := d.worker(ctx, tenantID, request.WorkerId)

	if err != nil {
		return nil, err
	}

	if sw, ok := d.workers.Load(worker.ID); ok && sw.tenantID == tenantID {
		d.disconnect(tenantID, worker.Namespace, worker.ID, sw, repov2.WorkerDownUnsubscribed)
	}

	return &contracts.WorkerUnsubscribeResponse{
		TenantId: tenantID.String(),
		WorkerId: request.WorkerId,
	}, nil
}

func (d *Dispatcher) UpsertWorkerLabels(ctx context.Context, tenantID uuid.UUID, request *contracts.UpsertWorkerLabelsRequest) (*contracts.UpsertWorkerLabelsResponse, error) {
	worker, err := d.worker(ctx, tenantID, request.WorkerId)

	if err != nil {
		return nil, err
	}

	if err := d.repo.Views().UpsertWorkerLabels(ctx, tenantID, worker.Namespace, worker.ID, labelsOf(request.Labels)); err != nil {
		return nil, fmt.Errorf("could not upsert worker labels: %w", err)
	}

	return &contracts.UpsertWorkerLabelsResponse{
		TenantId: tenantID.String(),
		WorkerId: request.WorkerId,
	}, nil
}

// taskInfo returns what this process knows about one of the tenant's active tasks, reading it
// when the task was sent to its worker by another process. A task of another tenant does not
// exist as far as the caller is concerned.
func (d *Dispatcher) taskInfo(ctx context.Context, tenantID, taskID uuid.UUID) (*inflightTask, error) {
	if t, ok := d.tasks.Load(taskID); ok {
		if t.tenantID != tenantID {
			return nil, pgx.ErrNoRows
		}

		t.used.Store(time.Now().UnixNano())

		return t, nil
	}

	info, err := d.repo.Views().GetTaskInfo(ctx, tenantID, taskID)

	if err != nil {
		return nil, err
	}

	t := &inflightTask{
		tenantID:        tenantID,
		namespace:       info.Namespace,
		taskName:        repov2.TaskName(info.VersionName, info.ActionID),
		isDurable:       info.IsDurable,
		dagRun:          repository.IsDAGOrchestratorActionId(info.ActionID),
		rootTaskID:      info.RootTaskID,
		metadata:        info.AdditionalMetadata,
		attempt:         info.Attempt,
		waiter:          info.Waiter,
		invocationCount: info.InvocationCount,
		nextNodeID:      info.LatestNodeID,
		inherited:       info.LatestNodeID > 0,
	}

	t.used.Store(time.Now().UnixNano())

	// This process did not deliver the task, so it cannot tell a log written by the current
	// invocation from one an earlier invocation left. The database decides: the spawn's guard
	// checks the invocation and the node it extends.

	t, _ = d.tasks.LoadOrStore(taskID, t)

	if t.tenantID != tenantID {
		return nil, pgx.ErrNoRows
	}

	return t, nil
}

// invalidErrorMessage stands in for a worker's error that holds an escaped null character (v1's text).
const invalidErrorMessage = "error message contains invalid null character \\u0000. you likely need to either escape the character or strip it out of the error. this generally is the result of an LLM producing this unicode sequence in its output."

func (d *Dispatcher) SendStepActionEvent(ctx context.Context, tenantID uuid.UUID, request *contracts.StepActionEvent) (*contracts.ActionEventResponse, error) {
	taskID, err := uuid.Parse(request.TaskRunExternalId)

	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid task external run id %s", request.TaskRunExternalId))
	}

	resp := &contracts.ActionEventResponse{TenantId: tenantID.String(), WorkerId: request.WorkerId}

	started := request.EventType == contracts.StepActionEventType_STEP_EVENT_TYPE_STARTED
	completed := request.EventType == contracts.StepActionEventType_STEP_EVENT_TYPE_COMPLETED
	failed := request.EventType == contracts.StepActionEventType_STEP_EVENT_TYPE_FAILED

	if !started && !completed && !failed {
		// acknowledged, not recorded: the prototype logs lifecycle events only
		return resp, nil
	}

	info, err := d.taskInfo(ctx, tenantID, taskID)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// already finalized: a retried event
			return resp, nil
		}

		return nil, err
	}

	// the worker's event joins the task's trace
	ctx, span := telemetry.NewSpanWithCarrier(ctx, "v2-step-action-event", info.trace)
	defer span.End()

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "tenant.id", Value: tenantID},
		telemetry.AttributeKV{Key: "task.id", Value: taskID},
		telemetry.AttributeKV{Key: "v2.event_type", Value: request.EventType.String()},
	)

	// the attempt the worker was given, when its SDK sends it back. A report from an attempt that
	// has since been requeued is refused by the write's guard; refusing it here too keeps it from
	// touching what this process holds for the current attempt. A report from a newer attempt
	// than the one held means the task was reassigned elsewhere: read it again.
	attempt := request.RetryCount

	if attempt != nil && *attempt != info.attempt {
		if *attempt < info.attempt {
			return resp, nil
		}

		d.tasks.CompareAndDelete(taskID, info)

		if info, err = d.taskInfo(ctx, tenantID, taskID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return resp, nil
			}

			return nil, err
		}

		if *attempt != info.attempt {
			return resp, nil
		}
	}

	payload := request.EventPayload

	// an output Postgres would refuse fails the task with the reason, as v1: refusing the report
	// would leave the worker retrying it
	if completed {
		if invalid := repository.ValidateJSONB([]byte(payload), "taskOutput"); invalid != nil {
			completed, payload = false, invalid.Error()
		}
	}

	switch {
	case started:
		err = d.start(ctx, tenantID, taskID, info, attempt)
	case completed:
		// the log stores the output under the task's name, which is the shape a waiting parent reads
		output := []byte(payload)

		// a DAG run's output is keyed by step already
		if info.taskName != "" {
			output = wrapOutput(info.taskName, payload)
		}

		err = d.finalize(ctx, tenantID, taskID, info, attempt, repov2.TaskFinalStatusCompleted, output, nil)
	default:
		if !repository.IsUnicodeValid([]byte(payload)) {
			payload = invalidErrorMessage
		}

		var retryAfter *time.Duration

		if request.RetryAfterMs != nil {
			delay := time.Duration(*request.RetryAfterMs) * time.Millisecond
			retryAfter = &delay
		}

		err = d.fail(ctx, tenantID, taskID, info, attempt, []byte(payload), &payload, !request.GetShouldNotRetry(), retryAfter)
	}

	if err != nil {
		return nil, err
	}

	return resp, nil
}

// start records the worker's start report, holding it back briefly so that the next thing the
// worker says about the task (its end, or a durable task's first request) can write it in the same
// batch (see startLinger). The start report is also the acknowledgement the scheduler's timeout
// looks for, so it is never dropped here: held or not, this call returns only once TASK_STARTED is
// written or the task is known to be past it.
func (d *Dispatcher) start(ctx context.Context, tenantID, taskID uuid.UUID, info *inflightTask, attempt *int32) error {
	write := func() error {
		err := d.repo.Views().StartTask(ctx, tenantID, info.namespace, taskID, attempt)

		if err == nil {
			info.acked.Store(true)
		} else if repov2.IsTaskNotActive(err) {
			// the task finished before its start was recorded, or this is not its attempt:
			// nothing to add, and nothing to remember
			return nil
		}

		return err
	}

	// already written, by a request of the task that overtook this report
	if info.acked.Load() {
		return nil
	}

	if d.startLinger <= 0 {
		return write()
	}

	held := &heldStart{at: time.Now(), attempt: attempt, claimed: make(chan struct{}), done: make(chan struct{})}

	info.startMu.Lock()
	if info.start != nil {
		// a second start report for the task while one is held (an SDK retry): write this one
		info.startMu.Unlock()
		return write()
	}
	info.start = held
	info.startMu.Unlock()

	timer := time.NewTimer(d.startLinger)
	defer timer.Stop()

	select {
	case <-timer.C:
	case <-held.claimed:
	case <-ctx.Done():
	}

	if info.claimStart(held) == nil {
		// another request of the worker took it and writes it with its own batch
		<-held.done

		if held.err == nil {
			return nil
		}

		// that batch failed, for a reason that may have nothing to do with the start (a name
		// nobody registered, a transient error): the start is still this call's to write
	}

	if info.acked.Load() {
		return nil
	}

	return write()
}

func (d *Dispatcher) finalize(ctx context.Context, tenantID, taskID uuid.UUID, info *inflightTask, attempt *int32, status repov2.TaskFinalStatus, payload []byte, errorMessage *string) (err error) {
	return d.end(ctx, tenantID, taskID, info, attempt, status, payload, errorMessage, false, nil)
}

// fail ends a failed attempt: retried when the task has a retry left and the worker allows one,
// else finalized as FAILED.
func (d *Dispatcher) fail(ctx context.Context, tenantID, taskID uuid.UUID, info *inflightTask, attempt *int32, payload []byte, errorMessage *string, retryable bool, retryAfter *time.Duration) error {
	return d.end(ctx, tenantID, taskID, info, attempt, repov2.TaskFinalStatusFailed, payload, errorMessage, retryable, retryAfter)
}

func (d *Dispatcher) end(ctx context.Context, tenantID, taskID uuid.UUID, info *inflightTask, attempt *int32, status repov2.TaskFinalStatus, payload []byte, errorMessage *string, retryable bool, retryAfter *time.Duration) (err error) {
	opts := repov2.FinalizeTaskOpts{
		RetryAfter:   retryAfter,
		TaskID:       taskID,
		Status:       status,
		Payload:      payload,
		ErrorMessage: errorMessage,
		IsDurable:    info.isDurable,
		Attempt:      attempt,
		Waiter:       info.waiter,
		FromWorker:   true,
	}

	// a start report that is being held back is written by this batch
	if held := info.claimStart(nil); held != nil {
		opts.StartedAt = &held.at

		defer func() {
			held.err = err
			close(held.done)
		}()
	}

	// the entry this task satisfies is delivered here when its waiter's stream is on this process
	if info.waiter != nil {
		if _, ok := d.durableByTask.Load(info.waiter.TaskID); ok {
			opts.DeliveredBy = &d.processID
		}
	}

	var satisfied *repov2.SatisfiedEntry

	if status == repov2.TaskFinalStatusFailed {
		// a failed DAG run reports each failed step to its subscribers, as v1 does; its operator's
		// report names only the step the run fails with
		if info.isDurable {
			if opts.StepErrors, err = d.dagStepErrors(ctx, tenantID, taskID); err != nil {
				return err
			}
		}

		failed := info.attempt

		if attempt != nil {
			failed = *attempt
		}

		satisfied, _, err = d.repo.Views().FailTask(ctx, tenantID, info.namespace, opts, failed, retryable)
	} else {
		satisfied, err = d.repo.Views().FinalizeTask(ctx, tenantID, info.namespace, opts)
	}

	if err != nil {
		if repov2.IsTaskNotActive(err) {
			// a duplicate or late report, refused by the task's state: nothing was written, and
			// what this process holds may be the current attempt's
			return nil
		}

		return err
	}

	// what this process held for the attempt that just ended, final or retried
	d.tasks.CompareAndDelete(taskID, info)

	if session, ok := d.durableByTask.Load(taskID); ok {
		d.durableByTask.CompareAndDelete(taskID, session)
	}

	// the entry this task satisfied is committed; its waiter's stream is on this process
	if satisfied != nil {
		d.deliverInOrder(ctx, satisfied)
	}

	return nil
}

// dagStepErrors are the errors of a DAG run's failed steps, by readable id; nil for a run that
// is not a DAG.
func (d *Dispatcher) dagStepErrors(ctx context.Context, tenantID, runID uuid.UUID) (map[string]string, error) {
	log, err := d.repo.Views().ReadDurableLog(ctx, tenantID, runID)

	if err != nil {
		return nil, err
	}

	var errs map[string]string

	for _, e := range log {
		if !e.DAG || e.Superseded || !e.Satisfied || e.Status != string(repov2.TaskFinalStatusFailed) {
			continue
		}

		if errs == nil {
			errs = make(map[string]string)
		}

		errs[e.Step] = string(e.Payload)
	}

	return errs, nil
}

func wrapOutput(name, output string) []byte {
	if output == "" {
		output = "null"
	}

	key, _ := json.Marshal(name)

	return []byte("{" + string(key) + ":" + output + "}")
}

var errUnimplemented = connect.NewError(connect.CodeUnimplemented, errors.New("the v2 engine does not serve this RPC yet"))

// SubscribeToWorkflowEvents streams a run's lifecycle events as v1's WorkflowEvents: TASK_STARTED is
// a STEP_RUN STARTED, a final event a STEP_RUN COMPLETED / FAILED / CANCELLED carrying the output or
// the error, followed by the WORKFLOW_RUN event of the same type with hangup set, which ends the
// stream. A run that is already final at subscribe time gets the hangup event alone, as v1. The
// chunks the run's tasks put (put_stream) are STREAM events, from when the subscription is made: a
// chunk is not kept for a later subscriber. The additional-metadata subscription is not served yet.
func (d *Dispatcher) SubscribeToWorkflowEvents(ctx context.Context, tenantID uuid.UUID, request *contracts.SubscribeToWorkflowEventsRequest, send func(*contracts.WorkflowEvent) error) error {
	if request.WorkflowRunId == nil {
		if request.AdditionalMetaKey != nil && request.AdditionalMetaValue != nil {
			return errUnimplemented
		}

		return connect.NewError(connect.CodeInvalidArgument, errors.New("either workflow run id or additional meta key-value must be provided"))
	}

	runID, err := uuid.Parse(*request.WorkflowRunId)

	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid workflow run id %s: %v", *request.WorkflowRunId, err))
	}

	if !mayReadRuns(ctx) {
		return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("run token may not subscribe to run %s", runID))
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	s := d.runs.newSession(tenantID)
	s.streams = true
	defer s.end()

	// as v1: the run may not be visible yet right after its trigger, so it is looked for a few times
	var final *runEvent

	found := false

	for retries := 0; retries < 10 && !found; retries++ {
		final, found, err = s.add(ctx, runID)

		if err != nil {
			return err
		}

		if found {
			break
		}

		s.forget(runID)

		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Second):
		}
	}

	if !found {
		return connect.NewError(connect.CodeNotFound, fmt.Errorf("workflow run %s not found", runID))
	}

	hangup := func(ev *runEvent) error {
		return send(&contracts.WorkflowEvent{
			WorkflowRunId:  ev.runID.String(),
			ResourceType:   contracts.ResourceType_RESOURCE_TYPE_WORKFLOW_RUN,
			ResourceId:     ev.runID.String(),
			EventType:      resourceEventTypes[ev.kind],
			EventTimestamp: timestamppb.Now(),
			Hangup:         true,
		})
	}

	if final != nil {
		return hangup(final)
	}

	return s.serve(ctx, nil, func(ev *runEvent) error {
		if c := ev.chunk; c != nil {
			return send(&contracts.WorkflowEvent{
				WorkflowRunId:  c.RunID.String(),
				ResourceType:   contracts.ResourceType_RESOURCE_TYPE_STEP_RUN,
				ResourceId:     c.TaskID.String(),
				EventType:      contracts.ResourceEventType_RESOURCE_EVENT_TYPE_STREAM,
				EventTimestamp: timestamppb.New(c.CreatedAt),
				EventPayload:   string(c.Payload),
				EventIndex:     c.Index,
			})
		}

		event := &contracts.WorkflowEvent{
			WorkflowRunId:  ev.runID.String(),
			ResourceType:   contracts.ResourceType_RESOURCE_TYPE_STEP_RUN,
			ResourceId:     ev.runID.String(),
			EventType:      resourceEventTypes[ev.kind],
			EventTimestamp: timestamppb.Now(),
			RetryCount:     ev.attempt,
		}

		if ev.kind == repov2.EventKindTaskCompleted {
			event.EventPayload = string(ev.output)
		} else if ev.final() {
			event.EventPayload = *ev.errorMessage
		}

		if err := send(event); err != nil {
			return err
		}

		if !ev.final() {
			return nil
		}

		if err := hangup(ev); err != nil {
			return err
		}

		// the stream ends with the hangup
		cancel()

		return nil
	})
}

// resourceEventTypes maps the lifecycle events the run subscriptions hand out to v1's event types;
// an event of any other kind is not one.
var resourceEventTypes = map[repov2.EventKind]contracts.ResourceEventType{
	repov2.EventKindTaskStarted:   contracts.ResourceEventType_RESOURCE_EVENT_TYPE_STARTED,
	repov2.EventKindTaskCompleted: contracts.ResourceEventType_RESOURCE_EVENT_TYPE_COMPLETED,
	repov2.EventKindTaskFailed:    contracts.ResourceEventType_RESOURCE_EVENT_TYPE_FAILED,
	repov2.EventKindTaskCancelled: contracts.ResourceEventType_RESOURCE_EVENT_TYPE_CANCELLED,
}

// SubscribeToWorkflowRuns answers each run id the client sends with one WorkflowRunEvent once the
// run is final, as v1 does: the client's half of the stream is read on its own goroutine until it
// hangs up, which ends the session. In phase 1 a v2 run is one task, so results has one entry:
// task_name is the task's name as the SDKs know it (repov2.TaskName, v1's step readable id) and
// task_run_external_id the run id (v1 sends one entry per step of a DAG run). A completed run carries its output, a failed run its error, a cancelled run an
// error that is set but empty (v1's shape, which the SDKs read as cancelled). An id that is no run
// is kept and looked up every tick, as v1 polls for it; v1's 3 MB results cap is not applied.
func (d *Dispatcher) SubscribeToWorkflowRuns(ctx context.Context, tenantID uuid.UUID, receive func() (*contracts.SubscribeToWorkflowRunsRequest, error), send func(*contracts.WorkflowRunEvent) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	requests := make(chan uuid.UUID, 64)

	go func() {
		defer cancel()

		for {
			req, err := receive()

			if err != nil {
				if !errors.Is(err, io.EOF) && connect.CodeOf(err) != connect.CodeCanceled && ctx.Err() == nil {
					d.l.Error().Err(err).Msg("v2 dispatcher: could not receive from the run subscription")
				}

				return
			}

			runID, err := uuid.Parse(req.WorkflowRunId)

			if err != nil {
				d.l.Warn().Err(err).Msg("v2 dispatcher: invalid workflow run id")
				continue
			}

			if !mayReadRuns(ctx) {
				d.l.Warn().Str("run_id", runID.String()).Msg("v2 dispatcher: run token may not subscribe to run")
				continue
			}

			select {
			case requests <- runID:
			case <-ctx.Done():
				return
			}
		}
	}()

	s := d.runs.newSession(tenantID)

	return s.serve(ctx, requests, func(ev *runEvent) error {
		if !ev.final() {
			return nil
		}

		id := ev.runID.String()
		result := &contracts.StepRunResult{TaskRunExternalId: id, TaskName: ev.taskName, JobRunId: id}
		results := []*contracts.StepRunResult{result}

		switch {
		case ev.kind == repov2.EventKindTaskFailed && len(ev.stepErrors) > 0:
			// a failed DAG run: one failed result per step, as v1 sends
			results = results[:0]

			for _, name := range slices.Sorted(maps.Keys(ev.stepErrors)) {
				stepErr := ev.stepErrors[name]
				results = append(results, &contracts.StepRunResult{TaskRunExternalId: id, TaskName: name, JobRunId: id, Error: &stepErr})
			}
		case ev.kind == repov2.EventKindTaskCancelled:
			// set and empty: what the SDKs read as a cancelled run
			empty := ""
			result.Error = &empty
		case ev.kind != repov2.EventKindTaskCompleted:
			result.Error = ev.errorMessage
		case ev.taskName == "":
			// a DAG run's output is {step: output}: one result per step, as v1 sends
			var steps map[string]json.RawMessage

			if err := json.Unmarshal(ev.output, &steps); err != nil {
				return err
			}

			results = results[:0]

			for _, name := range slices.Sorted(maps.Keys(steps)) {
				output := string(steps[name])
				results = append(results, &contracts.StepRunResult{TaskRunExternalId: id, TaskName: name, JobRunId: id, Output: &output})
			}
		default:
			output := string(ev.output)
			result.Output = &output
		}

		return send(&contracts.WorkflowRunEvent{
			WorkflowRunId:  id,
			EventType:      contracts.WorkflowRunEventType_WORKFLOW_RUN_EVENT_TYPE_FINISHED,
			EventTimestamp: timestamppb.Now(),
			Results:        results,
		})
	})
}

func (d *Dispatcher) SendBatchActionEvent(ctx context.Context, tenantID uuid.UUID, request *contracts.BatchActionEvent) (*contracts.ActionEventResponse, error) {
	return nil, errUnimplemented
}

func (d *Dispatcher) SendGroupKeyActionEvent(ctx context.Context, tenantID uuid.UUID, request *contracts.GroupKeyActionEvent) (*contracts.ActionEventResponse, error) {
	return nil, errUnimplemented
}

func (d *Dispatcher) PutOverridesData(ctx context.Context, tenantID uuid.UUID, request *contracts.OverridesData) (*contracts.OverridesDataResponse, error) {
	return nil, errUnimplemented
}

func (d *Dispatcher) RefreshTimeout(ctx context.Context, tenantID uuid.UUID, request *contracts.RefreshTimeoutRequest) (*contracts.RefreshTimeoutResponse, error) {
	taskID, err := uuid.Parse(request.TaskRunExternalId)

	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid task external run id %s", request.TaskRunExternalId))
	}

	increment, err := time.ParseDuration(request.IncrementTimeoutBy)

	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid increment timeout by %s: %w", request.IncrementTimeoutBy, err))
	}

	info, err := d.taskInfo(ctx, tenantID, taskID)

	if errors.Is(err, pgx.ErrNoRows) {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("task %s is not running", taskID))
	} else if err != nil {
		return nil, err
	}

	timeoutAt, err := d.repo.Views().RefreshTimeout(ctx, tenantID, info.namespace, taskID, info.attempt, increment)

	switch {
	case repov2.IsTaskNotActive(err):
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("task %s is not running", taskID))
	case errors.Is(err, repov2.ErrNoTimeout):
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	case err != nil:
		return nil, err
	}

	return &contracts.RefreshTimeoutResponse{TimeoutAt: timestamppb.New(timeoutAt)}, nil
}

func (d *Dispatcher) ReleaseSlot(ctx context.Context, tenantID uuid.UUID, req *contracts.ReleaseSlotRequest) (*contracts.ReleaseSlotResponse, error) {
	return nil, errUnimplemented
}

func (d *Dispatcher) RestoreEvictedTask(ctx context.Context, tenantID uuid.UUID, req *contracts.RestoreEvictedTaskRequest) (*contracts.RestoreEvictedTaskResponse, error) {
	taskID, err := uuid.Parse(req.TaskRunExternalId)

	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid task_run_external_id: %w", err))
	}

	requeued, err := d.repo.Views().RestoreTask(ctx, tenantID, taskID)

	if err != nil {
		return nil, err
	}

	return &contracts.RestoreEvictedTaskResponse{Requeued: requeued}, nil
}

func (d *Dispatcher) GetVersion(ctx context.Context, tenantID uuid.UUID, req *contracts.GetVersionRequest) (*contracts.GetVersionResponse, error) {
	return &contracts.GetVersionResponse{Version: d.version}, nil
}

func (d *Dispatcher) RegisterDurableEvent(ctx context.Context, tenantID uuid.UUID, req *v1contracts.RegisterDurableEventRequest) (*v1contracts.RegisterDurableEventResponse, error) {
	return nil, errUnimplemented
}

func (d *Dispatcher) ListenForDurableEvent(
	ctx context.Context,
	tenantID uuid.UUID,
	receive func() (*v1contracts.ListenForDurableEventRequest, error),
	send func(*v1contracts.DurableEvent) error,
) error {
	return errUnimplemented
}
