package v2

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/internal/services/dispatcher/contracts"
	v1contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/pkg/operator"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// errOperatorPaused is a delivery to a paused operator session: the assignment is left
// unacknowledged, and the scheduler's acknowledgement timeout requeues it.
var errOperatorPaused = errors.New("v2 dispatcher: operator session is paused")

// ProcessID is the process the dispatcher's workers are pinned to.
func (d *Dispatcher) ProcessID() uuid.UUID {
	return d.processID
}

// OperatorSession is the delivery of a worker of an operator hosted in this process: its
// assigned actions reach the operator by direct call instead of over a stream.
type OperatorSession struct {
	d        *Dispatcher
	workerID uuid.UUID
	sw       *subscribedWorker
	paused   atomic.Bool
}

// AddOperatorSession makes this process the worker's delivery, to handler.
func (d *Dispatcher) AddOperatorSession(tenantID uuid.UUID, namespace string, workerID uuid.UUID, handler operator.ActionHandler) *OperatorSession {
	s := &OperatorSession{d: d, workerID: workerID}

	s.sw = &subscribedWorker{
		tenantID:  tenantID,
		namespace: namespace,
		since:     time.Now(),
		// the scheduler downed the worker (a heartbeat went missing): its host is still here, so
		// it comes up again, as an SDK worker would reconnect
		cancel: func() { go s.reconnect() },
		sendFn: func(action *contracts.AssignedAction) error {
			if s.paused.Load() {
				return errOperatorPaused
			}

			return handler.HandleAction(context.Background(), action)
		},
	}

	mu := d.lockWorker(workerID)
	d.workers.Store(workerID, s.sw)
	mu.Unlock()

	return s
}

func (s *OperatorSession) reconnect() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	mu := s.d.lockWorker(s.workerID)
	defer mu.Unlock()

	if current, ok := s.d.workers.Load(s.workerID); !ok || current != s.sw {
		return
	}

	s.sw.since = time.Now()

	if err := s.d.repo.Views().ListenerConnected(ctx, s.sw.tenantID, s.sw.namespace, s.workerID, s.d.processID); err != nil {
		s.d.l.Error().Err(err).Str("worker_id", s.workerID.String()).Msg("v2 dispatcher: could not bring the operator worker up again")
	}
}

// SetPaused stops delivering, or delivers again.
func (s *OperatorSession) SetPaused(paused bool) {
	s.paused.Store(paused)
}

// Release takes the worker's delivery out of this process.
func (s *OperatorSession) Release() {
	mu := s.d.lockWorker(s.workerID)
	defer mu.Unlock()

	s.d.workers.CompareAndDelete(s.workerID, s.sw)
}

// RegisterDurableTask serves the durable task stream of one invocation of an operator's task
// over channels. The operator's worker is up on this process already, so the register_worker
// handshake is answered without a write, and the task's satisfied entries are routed here from
// the start, before any request names the task. The response channel is closed once ctx is done.
func (d *Dispatcher) RegisterDurableTask(ctx context.Context, tenantID, taskID uuid.UUID) (chan<- *v1contracts.DurableTaskRequest, <-chan *v1contracts.DurableTaskResponse) {
	reqs := make(chan *v1contracts.DurableTaskRequest)
	resps := make(chan *v1contracts.DurableTaskResponse)

	send := func(resp *v1contracts.DurableTaskResponse) error {
		select {
		case resps <- resp:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	session := &durableSession{sendFn: send}
	registered := []uuid.UUID{taskID}

	d.durableByTask.Store(taskID, session)

	receive := func() (*v1contracts.DurableTaskRequest, error) {
		for {
			select {
			case req := <-reqs:
				reg := req.GetRegisterWorker()

				if reg == nil {
					return req, nil
				}

				ack := &v1contracts.DurableTaskResponse{
					Message: &v1contracts.DurableTaskResponse_RegisterWorker{
						RegisterWorker: &v1contracts.DurableTaskResponseRegisterWorker{WorkerId: reg.WorkerId},
					},
				}

				if err := session.send(ack); err != nil {
					return nil, err
				}
			case <-ctx.Done():
				return nil, io.EOF
			}
		}
	}

	go func() {
		defer close(resps)

		if err := d.durableLoop(ctx, tenantID, session, &registered, receive); err != nil && ctx.Err() == nil {
			d.l.Error().Err(err).Str("task_id", taskID.String()).Msg("v2 dispatcher: operator durable stream ended")
		}
	}()

	return reqs, resps
}

// TriggerDAGSteps creates the steps the DAG operator triggers for one invocation of a DAG run, as
// the entries that follow its log's end, in one batch. A step the log already holds, spawned by an
// earlier invocation or kept by a replay, resolves to its entry, whose result is sent on the run's
// durable stream once it is known.
func (d *Dispatcher) TriggerDAGSteps(ctx context.Context, tenantID uuid.UUID, reqs []*operator.DAGStepTriggerRequest) ([]*operator.DAGStepTriggerResult, error) {
	if len(reqs) == 0 {
		return nil, nil
	}

	runID, invocation, versionID := reqs[0].ParentTaskExternalId, reqs[0].InvocationCount, reqs[0].WorkflowVersionId

	parent, err := d.taskInfo(ctx, tenantID, runID)

	if err != nil {
		return nil, fmt.Errorf("could not find DAG run %s: %w", runID, err)
	}

	parent.mu.Lock()
	defer parent.mu.Unlock()

	if invocation != parent.invocationCount {
		return nil, &repository.StaleInvocationError{TaskExternalId: runID, ExpectedInvocationCount: parent.invocationCount, ActualInvocationCount: invocation}
	}

	// a step resolves by its key to the entry the log has for it, in whatever order the operator
	// triggers its ready steps; only an earlier invocation or a replay can have spawned it
	byKey := make(map[string]*repov2.DurableLogEntry)

	if parent.inherited {
		if err := d.loadLog(ctx, tenantID, runID, parent); err != nil {
			return nil, err
		}

		for _, e := range parent.log {
			if e.Kind == repov2.DurableEntryKindRun && !e.Superseded {
				byKey[e.Key] = e
			}
		}
	}

	results := make([]*operator.DAGStepTriggerResult, len(reqs))
	nodeID := parent.nextNodeID

	var (
		steps []repov2.DAGStep
		known []*repov2.DurableLogEntry
		// created are the results of steps, in order
		created []*operator.DAGStepTriggerResult
	)

	for i, req := range reqs {
		if e, ok := byKey[repov2.DAGStepKey(req.ActionId)]; ok {
			results[i] = &operator.DAGStepTriggerResult{NodeId: e.NodeID, BranchId: durableBranchID, WorkflowRunExternalId: e.ChildID}
			known = append(known, e)

			continue
		}

		childID, err := uuid.NewV7()

		if err != nil {
			return nil, err
		}

		nodeID++

		steps = append(steps, repov2.DAGStep{
			ID:         childID,
			ActionID:   req.ActionId,
			ChildIndex: req.ChildIndex,
			NodeID:     nodeID,
			Skipped:    req.IsSkipped,
			Cancelled:  req.IsCancelled,
		})

		results[i] = &operator.DAGStepTriggerResult{NodeId: nodeID, BranchId: durableBranchID, WorkflowRunExternalId: childID, ReExecuted: true}
		created = append(created, results[i])
	}

	if len(steps) > 0 {
		spawn := repov2.DurableSpawn{TaskID: runID, InvocationCount: invocation}

		finishHeld := parent.carryStart(&spawn)
		defer func() { finishHeld(errors.New("the DAG steps that carried this start report were not created")) }()

		ids, err := d.repo.Views().SpawnDAGSteps(ctx, tenantID, parent.namespace, spawn, versionID, steps)

		if err := d.wrote(runID, parent, spawn, finishHeld, err); err != nil {
			if repov2.IsStaleInvocation(err) {
				return nil, &repository.StaleInvocationError{TaskExternalId: runID, ExpectedInvocationCount: parent.invocationCount, ActualInvocationCount: invocation}
			}

			return nil, err
		}

		// a step the run ran before it was replayed runs again under its own id
		for j, id := range ids {
			created[j].WorkflowRunExternalId = id
		}

		parent.nextNodeID = nodeID
	}

	nodes := make([]int64, len(results))

	for i, res := range results {
		nodes[i] = res.NodeId
	}

	d.sendKnown(ctx, tenantID, runID, parent, known)
	d.deliverAll(ctx, parent.hand(nodes...))

	return results, nil
}

// CancelDAGChildren cancels the steps a cancelled DAG run triggered.
func (d *Dispatcher) CancelDAGChildren(ctx context.Context, tenantID uuid.UUID, taskIDs []uuid.UUID) error {
	_, err := d.repo.Views().CancelRuns(ctx, tenantID, taskIDs)

	return err
}

// CancelTaskWithReason finalizes the operator's task CANCELLED with the event's message.
func (d *Dispatcher) CancelTaskWithReason(ctx context.Context, tenantID uuid.UUID, request *contracts.StepActionEvent) (*contracts.ActionEventResponse, error) {
	resp := &contracts.ActionEventResponse{TenantId: tenantID.String(), WorkerId: request.WorkerId}

	taskID, err := uuid.Parse(request.TaskRunExternalId)

	if err != nil {
		return nil, fmt.Errorf("invalid task external run id %s", request.TaskRunExternalId)
	}

	info, err := d.taskInfo(ctx, tenantID, taskID)

	if err != nil {
		// final already
		return resp, nil
	}

	msg := request.EventPayload

	if err := d.finalize(ctx, tenantID, taskID, info, request.RetryCount, repov2.TaskFinalStatusCancelled, []byte(msg), &msg); err != nil && !repov2.IsTaskNotActive(err) {
		return nil, err
	}

	return resp, nil
}
