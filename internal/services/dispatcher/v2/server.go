package v2

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/hatchet-dev/hatchet/internal/services/dispatcher/contracts"
	v1contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

func (d *Dispatcher) Register(ctx context.Context, tenantID uuid.UUID, request *contracts.WorkerRegisterRequest) (*contracts.WorkerRegisterResponse, error) {
	slots := request.SlotConfig

	if len(slots) == 0 {
		slots = map[string]int32{repov2.SlotTypeDefault: 100}

		if request.Slots != nil {
			slots[repov2.SlotTypeDefault] = *request.Slots
		}
	}

	workerID, err := d.repo.Views().RegisterWorker(ctx, tenantID, repov2.DefaultNamespace, repov2.CreateWorkerOpts{
		Name:      request.WorkerName,
		ProcessID: d.processID,
		Actions:   request.Actions,
		Slots:     slots,
	})

	if err != nil {
		return nil, fmt.Errorf("could not create worker: %w", err)
	}

	return &contracts.WorkerRegisterResponse{
		TenantId:   tenantID.String(),
		WorkerId:   workerID.String(),
		WorkerName: request.WorkerName,
	}, nil
}

// Listen holds a worker's action stream. send must be safe to call until Listen returns.
func (d *Dispatcher) Listen(ctx context.Context, tenantID uuid.UUID, request *contracts.WorkerListenRequest, send func(*contracts.AssignedAction) error) error {
	workerID, err := uuid.Parse(request.WorkerId)

	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid worker ID format: %s", request.WorkerId))
	}

	worker, err := d.repo.Views().GetWorker(ctx, tenantID, workerID)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return connect.NewError(connect.CodeNotFound, fmt.Errorf("worker not found: %s", request.WorkerId))
		}

		return err
	}

	sw := &subscribedWorker{tenantID: tenantID, sendFn: send}

	// the stream is in place before the scheduler hears of the worker
	d.workers.Store(workerID, sw)

	// a session that was replaced by a newer listener of the same worker, or removed by
	// Unsubscribe, has nothing to record
	defer d.disconnect(tenantID, worker.Namespace, workerID, sw)

	if err := d.repo.Views().ListenerConnected(ctx, tenantID, worker.Namespace, workerID, d.processID); err != nil {
		return fmt.Errorf("could not record worker listener: %w", err)
	}

	<-ctx.Done()

	return nil
}

func (d *Dispatcher) Heartbeat(ctx context.Context, tenantID uuid.UUID, req *contracts.HeartbeatRequest) (*contracts.HeartbeatResponse, error) {
	workerID, err := uuid.Parse(req.WorkerId)

	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid worker ID format: %s", req.WorkerId))
	}

	if w, ok := d.workers.Load(workerID); !ok || w.tenantID != tenantID {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("heartbeat rejected: worker stream is not active"))
	}

	if err := d.repo.Views().Heartbeat(ctx, workerID); err != nil {
		return nil, err
	}

	return &contracts.HeartbeatResponse{}, nil
}

// disconnect takes the worker's stream out of the process and records that, if sw is still the
// stream in place.
func (d *Dispatcher) disconnect(tenantID uuid.UUID, namespace string, workerID uuid.UUID, sw *subscribedWorker) {
	if !d.workers.CompareAndDelete(workerID, sw) {
		return
	}

	cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := d.repo.Views().ListenerDisconnected(cleanupCtx, tenantID, namespace, workerID, d.processID); err != nil {
		d.l.Error().Err(err).Str("worker_id", workerID.String()).Msg("v2 dispatcher: could not record worker disconnect")
	}
}

// Unsubscribe takes the worker's stream out of the process ahead of its close.
func (d *Dispatcher) Unsubscribe(ctx context.Context, tenantID uuid.UUID, request *contracts.WorkerUnsubscribeRequest) (*contracts.WorkerUnsubscribeResponse, error) {
	workerID, err := uuid.Parse(request.WorkerId)

	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid worker ID format: %s", request.WorkerId))
	}

	worker, err := d.repo.Views().GetWorker(ctx, tenantID, workerID)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("worker not found: %s", request.WorkerId))
		}

		return nil, err
	}

	if sw, ok := d.workers.Load(workerID); ok && sw.tenantID == tenantID {
		d.disconnect(tenantID, worker.Namespace, workerID, sw)
	}

	return &contracts.WorkerUnsubscribeResponse{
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

		return t, nil
	}

	info, err := d.repo.Views().GetTaskInfo(ctx, tenantID, taskID)

	if err != nil {
		return nil, err
	}

	t := &inflightTask{
		tenantID:        tenantID,
		namespace:       info.Namespace,
		configName:      info.ConfigName,
		isDurable:       info.IsDurable,
		waiter:          info.Waiter,
		invocationCount: info.InvocationCount,
		nextNodeID:      info.LatestNodeID,
	}

	// This process did not deliver the task, so it cannot tell a log written by the current
	// invocation from one an earlier invocation left. The database decides: the spawn's guard
	// checks the invocation and the node it extends.

	t, _ = d.tasks.LoadOrStore(taskID, t)

	if t.tenantID != tenantID {
		return nil, pgx.ErrNoRows
	}

	return t, nil
}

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

	// the attempt the worker was given, when its SDK sends it back
	attempt := request.RetryCount

	switch {
	case started:
		err = d.start(ctx, tenantID, taskID, info, attempt)
	case completed:
		// the log stores the output under the task's name, which is the shape a waiting parent reads
		err = d.finalize(ctx, tenantID, taskID, info, attempt, repov2.TaskFinalStatusCompleted, wrapOutput(info.configName, request.EventPayload), nil)
	default:
		msg := request.EventPayload
		err = d.finalize(ctx, tenantID, taskID, info, attempt, repov2.TaskFinalStatusFailed, []byte(request.EventPayload), &msg)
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
		delivered := info.takeDelivered()

		err := d.repo.Views().StartTask(ctx, tenantID, info.namespace, taskID, attempt, delivered)

		if err == nil {
			info.acked.Store(true)
		} else {
			info.returnDelivered(delivered)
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
		// another report of the worker took it: this call returns what that batch returned
		<-held.done
		return held.err
	}

	if info.acked.Load() {
		return nil
	}

	return write()
}

func (d *Dispatcher) finalize(ctx context.Context, tenantID, taskID uuid.UUID, info *inflightTask, attempt *int32, status repov2.TaskFinalStatus, payload []byte, errorMessage *string) (err error) {
	opts := repov2.FinalizeTaskOpts{}

	// a start report that is being held back is written by this batch
	if held := info.claimStart(nil); held != nil {
		opts.StartedAt = &held.at

		defer func() {
			held.err = err
			close(held.done)
		}()
	}

	delivered := info.takeDelivered()

	satisfied, err := d.repo.Views().FinalizeTask(ctx, tenantID, info.namespace, repov2.FinalizeTaskOpts{
		Delivered:    delivered,
		TaskID:       taskID,
		Status:       status,
		Payload:      payload,
		ErrorMessage: errorMessage,
		IsDurable:    info.isDurable,
		Attempt:      attempt,
		StartedAt:    opts.StartedAt,
		Waiter:       info.waiter,
		DeliversLocally: func(waiterTaskID uuid.UUID) bool {
			_, ok := d.durableByTask.Load(waiterTaskID)
			return ok
		},
	})

	if err != nil {
		info.returnDelivered(delivered)
		return err
	}

	// also after a duplicate or late report: the task is final either way
	d.tasks.Delete(taskID)
	d.durableByTask.Delete(taskID)

	// the entry this task satisfied is committed; its waiter's stream is on this process
	if satisfied != nil {
		d.sendSatisfied(ctx, satisfied)
	}

	return nil
}

func wrapOutput(name, output string) []byte {
	if output == "" {
		output = "null"
	}

	out := make([]byte, 0, len(name)+len(output)+8)
	out = append(out, '{')
	out = appendJSONString(out, name)
	out = append(out, ':')
	out = append(out, output...)
	out = append(out, '}')

	return out
}

var errUnimplemented = connect.NewError(connect.CodeUnimplemented, errors.New("the v2 engine does not serve this RPC yet"))

func (d *Dispatcher) UpsertWorkerLabels(ctx context.Context, tenantID uuid.UUID, request *contracts.UpsertWorkerLabelsRequest) (*contracts.UpsertWorkerLabelsResponse, error) {
	return nil, errUnimplemented
}

func (d *Dispatcher) SubscribeToWorkflowEvents(ctx context.Context, tenantID uuid.UUID, request *contracts.SubscribeToWorkflowEventsRequest, send func(*contracts.WorkflowEvent) error) error {
	return errUnimplemented
}

func (d *Dispatcher) SubscribeToWorkflowRuns(ctx context.Context, tenantID uuid.UUID, receive func() (*contracts.SubscribeToWorkflowRunsRequest, error), send func(*contracts.WorkflowRunEvent) error) error {
	return errUnimplemented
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
	return nil, errUnimplemented
}

func (d *Dispatcher) ReleaseSlot(ctx context.Context, tenantID uuid.UUID, req *contracts.ReleaseSlotRequest) (*contracts.ReleaseSlotResponse, error) {
	return nil, errUnimplemented
}

func (d *Dispatcher) RestoreEvictedTask(ctx context.Context, tenantID uuid.UUID, req *contracts.RestoreEvictedTaskRequest) (*contracts.RestoreEvictedTaskResponse, error) {
	return nil, errUnimplemented
}

func (d *Dispatcher) GetVersion(ctx context.Context, tenantID uuid.UUID, req *contracts.GetVersionRequest) (*contracts.GetVersionResponse, error) {
	return nil, errUnimplemented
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
