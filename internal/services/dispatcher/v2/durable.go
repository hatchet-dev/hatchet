package v2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

// the prototype has no branching: every durable log entry is on the first branch
const durableBranchID = 1

// durableSession is one DurableTask stream of a worker on this process.
type durableSession struct {
	mu     sync.Mutex
	sendFn func(*contracts.DurableTaskResponse) error
}

func (s *durableSession) send(resp *contracts.DurableTaskResponse) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.sendFn(resp)
}

func appendJSONString(dst []byte, s string) []byte {
	b, _ := json.Marshal(s)
	return append(dst, b...)
}

// DurableTask runs a durable task stream until it ends.
func (d *Dispatcher) DurableTask(
	ctx context.Context,
	tenantID uuid.UUID,
	receive func() (*contracts.DurableTaskRequest, error),
	send func(*contracts.DurableTaskResponse) error,
) error {
	session := &durableSession{sendFn: send}

	var registered []uuid.UUID

	defer func() {
		for _, taskID := range registered {
			d.durableByTask.CompareAndDelete(taskID, session)
		}
	}()

	for {
		req, err := receive()

		if err != nil {
			if errors.Is(err, io.EOF) || connect.CodeOf(err) == connect.CodeCanceled || ctx.Err() != nil {
				return nil
			}

			return err
		}

		switch msg := req.GetMessage().(type) {
		case *contracts.DurableTaskRequest_RegisterWorker:
			id, err := uuid.Parse(msg.RegisterWorker.WorkerId)

			if err != nil {
				return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid worker id: %w", err))
			}

			worker, err := d.repo.Views().GetWorker(ctx, tenantID, id)

			if err != nil {
				return fmt.Errorf("could not get worker %s: %w", id, err)
			}

			if err := d.repo.Views().DurableListenerConnected(ctx, tenantID, worker.Namespace, id, d.processID); err != nil {
				return fmt.Errorf("could not record durable listener: %w", err)
			}

			err = session.send(&contracts.DurableTaskResponse{
				Message: &contracts.DurableTaskResponse_RegisterWorker{
					RegisterWorker: &contracts.DurableTaskResponseRegisterWorker{WorkerId: msg.RegisterWorker.WorkerId},
				},
			})

			if err != nil {
				return err
			}
		case *contracts.DurableTaskRequest_TriggerRuns:
			taskID, err := uuid.Parse(msg.TriggerRuns.DurableTaskExternalId)

			if err != nil {
				return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid durable task id: %w", err))
			}

			// requests of one stream are handled in order; the SDK multiplexes its tasks over one
			// stream and waits for each ack, so a slow spawn delays only that stream
			installed, err := d.handleTriggerRuns(ctx, tenantID, taskID, session, msg.TriggerRuns)

			if installed {
				registered = append(registered, taskID)
			}

			if err != nil {
				d.l.Error().Err(err).Str("task_id", taskID.String()).Msg("v2 dispatcher: could not spawn durable children")

				sendErr := session.send(&contracts.DurableTaskResponse{
					Message: &contracts.DurableTaskResponse_Error{
						Error: &contracts.DurableTaskErrorResponse{
							Ref: &contracts.DurableEventLogEntryRef{
								DurableTaskExternalId: msg.TriggerRuns.DurableTaskExternalId,
								InvocationCount:       msg.TriggerRuns.InvocationCount,
							},
							ErrorMessage: err.Error(),
						},
					},
				})

				if sendErr != nil {
					return sendErr
				}
			}
		case *contracts.DurableTaskRequest_WorkerStatus:
			// liveness only in the prototype: ordered redelivery after a reconnect is not built
		default:
			// memo, wait_for and eviction are not part of the prototype
			d.l.Warn().Msgf("v2 dispatcher: unsupported durable task request %T", msg)
		}
	}
}

// handleTriggerRuns spawns the children a durable task asked for. It reports whether it made the
// stream the task's durable stream, which happens only once the request has been validated: the
// task is the tenant's, and the request comes from its current invocation.
func (d *Dispatcher) handleTriggerRuns(ctx context.Context, tenantID, taskID uuid.UUID, session *durableSession, req *contracts.DurableTaskTriggerRunsRequest) (bool, error) {
	parent, err := d.taskInfo(ctx, tenantID, taskID)

	if err != nil {
		return false, fmt.Errorf("could not find durable task %s: %w", taskID, err)
	}

	// the spawn continues the parent's trace, and the children inherit it
	ctx, span := telemetry.NewSpanWithCarrier(ctx, "v2-durable-trigger-runs", parent.trace)
	defer span.End()

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "tenant.id", Value: tenantID},
		telemetry.AttributeKV{Key: "task.id", Value: taskID},
		telemetry.AttributeKV{Key: "v2.children", Value: len(req.TriggerOpts)},
	)

	parent.mu.Lock()
	defer parent.mu.Unlock()

	if !parent.isDurable {
		return false, fmt.Errorf("task %s is not a durable task", taskID)
	}

	if req.InvocationCount != parent.invocationCount {
		return false, fmt.Errorf("stale invocation %d of durable task %s (current is %d)", req.InvocationCount, taskID, parent.invocationCount)
	}

	if parent.replays {
		// An invocation that follows one which wrote to the log replays it: its spawns must
		// resolve to the existing entries. (A later invocation of a task that never got that far,
		// such as one requeued before its worker received it, starts from an empty log and is
		// served like a first one.)
		return false, errors.New("durable replay is not built in the v2 prototype")
	}

	// nothing to spawn writes nothing, so it cannot carry the start report either
	if len(req.TriggerOpts) == 0 {
		return false, errors.New("trigger_runs request names no runs")
	}

	// validated: completions of this task's entries go to this stream from here on
	d.durableByTask.Store(taskID, session)

	tasks := make([]repov2.CreateTaskOpts, 0, len(req.TriggerOpts))
	entries := make([]*contracts.DurableTaskRunAckEntry, 0, len(req.TriggerOpts))
	nodeID := parent.nextNodeID

	// A durable task's first request usually overtakes its start report, which is still being
	// held back. This batch then writes TASK_STARTED too: one commit, and the assignment is
	// acknowledged by the first thing the worker did, whatever happens to the start report.
	var (
		held            *heldStart
		parentStarted   *time.Time
		parentAttempt   *int32
		parentDelivered *repov2.DeliveredMessage
	)

	if held = parent.claimStart(nil); held != nil {
		parentStarted, parentAttempt = &held.at, held.attempt
	} else if !parent.acked.Load() {
		// the request overtook the start report altogether (the SDK sends that one on the side):
		// the task has evidently started, so say so now and let the report be a no-op
		now := time.Now()
		parentStarted = &now
	}

	finishHeld := func(err error) {
		if held != nil {
			held.err = err
			close(held.done)
			held = nil
		}
	}

	defer func() { finishHeld(errors.New("the durable request that carried this start report did not complete")) }()

	for _, opt := range req.TriggerOpts {
		cfg, err := d.repo.Configs().GetLatest(ctx, tenantID, parent.namespace, opt.Name)

		if err != nil {
			return true, err
		}

		childID, err := uuid.NewV7()

		if err != nil {
			return true, err
		}

		nodeID++

		// TASK_CREATED carries the input, which the log requires to be JSON
		input := []byte(opt.Input)

		if len(input) == 0 {
			input = []byte("{}")
		}

		create := repov2.CreateTaskOpts{
			ID:           childID,
			Config:       cfg,
			Input:        input,
			RootTaskID:   childID,
			ParentTaskID: &taskID,
			ChildIndex:   opt.ChildIndex,
			ChildKey:     opt.ChildKey,
			Spawn: &repov2.DurableSpawn{
				ParentTaskID:    taskID,
				InvocationCount: req.InvocationCount,
				NodeID:          nodeID,
			},
		}

		// once per batch, with the first child
		if len(tasks) == 0 && parentStarted != nil {
			create.Spawn.ParentStartedAt, create.Spawn.ParentAttempt = parentStarted, parentAttempt
		}

		if opt.AdditionalMetadata != nil {
			create.AdditionalMetadata = []byte(*opt.AdditionalMetadata)
		}

		tasks = append(tasks, create)
		entries = append(entries, &contracts.DurableTaskRunAckEntry{
			NodeId:                nodeID,
			BranchId:              durableBranchID,
			WorkflowRunExternalId: childID.String(),
		})
	}

	// the assignment message goes with the first child's start report, now that the batch is sure
	// to run; a failure above would otherwise lose the handle that deletes it
	if parentStarted != nil {
		parentDelivered = parent.takeDelivered()
		tasks[0].Spawn.ParentDelivered = parentDelivered
	}

	err = d.repo.Views().CreateTasks(ctx, tenantID, parent.namespace, nil, tasks)

	if parentStarted != nil && err == nil {
		parent.acked.Store(true)
	} else if err != nil {
		parent.returnDelivered(parentDelivered)
	}

	// a start report that could not be written with the spawn is not the worker's problem to
	// retry differently: it gets the same answer
	finishHeld(err)

	if err != nil {
		if repov2.IsStaleInvocation(err) {
			// another invocation or another process extended the log: this process's view of
			// the task is out of date and is read again on the next request
			d.tasks.CompareAndDelete(taskID, parent)
		}

		return true, err
	}

	parent.nextNodeID = nodeID

	return true, session.send(&contracts.DurableTaskResponse{
		Message: &contracts.DurableTaskResponse_TriggerRunsAck{
			TriggerRunsAck: &contracts.DurableTaskEventTriggerRunsAckResponse{
				DurableTaskExternalId: req.DurableTaskExternalId,
				InvocationCount:       req.InvocationCount,
				RunEntries:            entries,
			},
		},
	})
}

// sendSatisfied tells the worker that a durable log entry is satisfied. The entry's
// DURABLE_ENTRY_SATISFIED event is committed by the time this runs.
func (d *Dispatcher) sendSatisfied(ctx context.Context, e *repov2.SatisfiedEntry) {
	_, span := telemetry.NewSpanWithCarrier(ctx, "v2-send-entry-completed", e.Trace)
	defer span.End()

	taskID := e.TaskID

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "tenant.id", Value: e.TenantID},
		telemetry.AttributeKV{Key: "task.id", Value: taskID},
		telemetry.AttributeKV{Key: "v2.node_id", Value: e.NodeID},
	)

	session, ok := d.durableByTask.Load(taskID)

	if !ok {
		// The stream that spawned the entry is gone. Redelivery on reconnect (the worker's
		// worker_status request) is not built in the prototype.
		d.l.Warn().Str("task_id", taskID.String()).Msg("v2 dispatcher: no durable stream for satisfied entry")
		return
	}

	resp := &contracts.DurableTaskEventLogEntryCompletedResponse{
		Ref: &contracts.DurableEventLogEntryRef{
			DurableTaskExternalId: taskID.String(),
			InvocationCount:       e.InvocationCount,
			BranchId:              durableBranchID,
			NodeId:                e.NodeID,
		},
		Payload: e.Payload,
	}

	if e.SatisfiedOrder > 0 {
		order := e.SatisfiedOrder
		resp.SatisfiedOrder = &order
	}

	if e.Status != "COMPLETED" {
		msg := string(e.Payload)
		resp.Payload = nil
		resp.IsFailure = true
		resp.ErrorMessage = &msg
	}

	err := session.send(&contracts.DurableTaskResponse{
		Message: &contracts.DurableTaskResponse_EntryCompleted{EntryCompleted: resp},
	})

	if err != nil {
		d.l.Error().Err(err).Str("task_id", taskID.String()).Msg("v2 dispatcher: could not send satisfied entry")
	}
}
