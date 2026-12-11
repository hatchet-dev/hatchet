package v2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/internal/services/dispatcher/contracts"
	v1contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/pkg/operator"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// The DAG operator runs a DAG run as a durable task: a worker hosted in this process takes the
// run's orchestrator action, triggers its steps as children with TriggerDAGSteps, and hears of
// their ends on the run's durable invocation.

// inProcessHeartbeat is how often an in-process worker heartbeats: the SDKs' interval.
const inProcessHeartbeat = 4 * time.Second

// OpenWorker registers a worker whose actions are delivered in this process, by call: handle runs
// on the delivery goroutine. The worker heartbeats until closed, or until the scheduler downs it,
// which ends done.
func (d *Dispatcher) OpenWorker(ctx context.Context, tenantID uuid.UUID, req *contracts.WorkerRegisterRequest, handle func(context.Context, *contracts.AssignedAction) error) (workerID uuid.UUID, done <-chan struct{}, closeFn func(), err error) {
	resp, err := d.Register(ctx, tenantID, req)

	if err != nil {
		return uuid.Nil, nil, nil, err
	}

	if workerID, err = uuid.Parse(resp.WorkerId); err != nil {
		return uuid.Nil, nil, nil, err
	}

	wctx, cancel := context.WithCancel(context.Background())
	namespace := repov2.DefaultNamespace

	sw := &subscribedWorker{tenantID: tenantID, namespace: namespace, since: time.Now(), cancel: cancel, sendFn: func(a *contracts.AssignedAction) error {
		return handle(wctx, a)
	}}

	mu := d.lockWorker(workerID)
	d.workers.Store(workerID, sw)
	err = d.repo.Views().ListenerConnected(ctx, tenantID, namespace, workerID, d.processID)
	mu.Unlock()

	if err == nil {
		err = d.repo.Views().DurableListenerConnected(ctx, tenantID, namespace, workerID, d.processID)
	}

	if err != nil {
		cancel()
		d.disconnect(tenantID, namespace, workerID, sw, repov2.WorkerDownStreamClosed)

		return uuid.Nil, nil, nil, fmt.Errorf("could not record worker listener: %w", err)
	}

	go func() {
		ticker := time.NewTicker(inProcessHeartbeat)
		defer ticker.Stop()

		for {
			select {
			case <-wctx.Done():
				return
			case <-ticker.C:
				if err := d.repo.Views().Heartbeat(wctx, tenantID, namespace, workerID); err != nil && wctx.Err() == nil {
					d.l.Warn().Err(err).Str("worker_id", workerID.String()).Msg("v2 dispatcher: in-process worker heartbeat failed")
				}
			}
		}
	}()

	closeFn = func() {
		cancel()
		d.disconnect(tenantID, namespace, workerID, sw, repov2.WorkerDownUnsubscribed)
	}

	return workerID, wctx.Done(), closeFn, nil
}

// PutWorkerActions replaces an in-process worker's actions.
func (d *Dispatcher) PutWorkerActions(ctx context.Context, tenantID, workerID uuid.UUID, actions []string) error {
	return d.repo.Views().PutWorkerActions(ctx, tenantID, repov2.DefaultNamespace, workerID, actions)
}

// RegisterDurableTask serves one durable invocation of the task over channels, as DurableTask serves
// a stream: the requests sent on the first, the responses on the second, closed when ctx ends. The
// task's satisfied entries go to it from the start, since the DAG operator's triggers do not travel
// on it. The DAG operator is its only user, and it takes a step's output as the worker returned it.
func (d *Dispatcher) RegisterDurableTask(ctx context.Context, tenantID, taskID uuid.UUID) (chan<- *v1contracts.DurableTaskRequest, <-chan *v1contracts.DurableTaskResponse, error) {
	reqCh := make(chan *v1contracts.DurableTaskRequest)
	respCh := make(chan *v1contracts.DurableTaskResponse)

	session := &durableSession{unwrapOutputs: true, sendFn: func(resp *v1contracts.DurableTaskResponse) error {
		select {
		case respCh <- resp:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}

	d.durableByTask.Store(taskID, session)

	receive := func() (*v1contracts.DurableTaskRequest, error) {
		select {
		case req := <-reqCh:
			return req, nil
		case <-ctx.Done():
			return nil, io.EOF
		}
	}

	go func() {
		defer close(respCh)
		defer d.durableByTask.CompareAndDelete(taskID, session)

		if err := d.serveDurable(ctx, tenantID, session, receive); err != nil {
			d.l.Error().Err(err).Str("task_id", taskID.String()).Msg("v2 dispatcher: in-process durable invocation ended")
		}
	}()

	return reqCh, respCh, nil
}

// dagStepKey is the child key a step is spawned under: an invocation that triggers the step again
// (a retry of the orchestrator, or its resumption elsewhere) finds the step's entry by it.
func dagStepKey(actionID string) string {
	return "dag-step:" + actionID
}

// TriggerDAGSteps triggers one DAG run's ready steps as children of its durable invocation, in one
// write. A step the run already triggered since it was last replayed resolves to that entry, and its
// result, when it has one, is delivered on the invocation as any satisfied entry is.
func (d *Dispatcher) TriggerDAGSteps(ctx context.Context, tenantID uuid.UUID, reqs []*operator.DAGStepTriggerRequest) ([]*operator.DAGStepTriggerResult, error) {
	if len(reqs) == 0 {
		return nil, nil
	}

	first := reqs[0]
	taskID := first.ParentTaskExternalId

	for _, req := range reqs[1:] {
		if req.ParentTaskExternalId != taskID || req.InvocationCount != first.InvocationCount {
			return nil, errors.New("every step in a batch must belong to the same orchestrator invocation")
		}
	}

	parent, err := d.taskInfo(ctx, tenantID, taskID)

	if err != nil {
		return nil, fmt.Errorf("could not find DAG run %s: %w", taskID, err)
	}

	parent.mu.Lock()
	defer parent.mu.Unlock()

	if err := parent.current(taskID, first.InvocationCount); err != nil {
		return nil, err
	}

	info, err := d.repo.Views().GetTaskInfo(ctx, tenantID, taskID)

	if err != nil {
		return nil, fmt.Errorf("could not read DAG run %s: %w", taskID, err)
	}

	cfg, err := d.repo.Configs().Get(ctx, first.WorkflowVersionId)

	if err != nil {
		return nil, fmt.Errorf("could not read the version of DAG run %s: %w", taskID, err)
	}

	// the log as it is now: a parent's output is its entry's, and a step triggered before is found
	log, err := d.repo.Views().ReadDurableLog(ctx, tenantID, taskID)

	if err != nil {
		return nil, fmt.Errorf("could not read the log of DAG run %s: %w", taskID, err)
	}

	bySpawnKey := make(map[string]*repov2.DurableLogEntry)
	byChild := make(map[uuid.UUID]*repov2.DurableLogEntry)

	for _, e := range log {
		if e.Kind != repov2.DurableEntryKindRun || e.Superseded {
			continue
		}

		byChild[e.ChildID] = e

		if e.SpawnKey != "" {
			bySpawnKey[e.SpawnKey] = e
		}
	}

	results := make([]*operator.DAGStepTriggerResult, len(reqs))
	var known []*repov2.DurableLogEntry
	var tasks []repov2.CreateTaskOpts
	nodeID := parent.nextNodeID

	for i, req := range reqs {
		key := dagStepKey(req.ActionId)

		if e, ok := bySpawnKey[key]; ok {
			results[i] = dagStepResult(e)
			known = append(known, e)

			continue
		}

		step := dagStep(cfg, req.ActionId)

		if step == nil {
			return nil, fmt.Errorf("DAG version %s has no step %s", cfg.ID, req.ActionId)
		}

		input, err := dagStepInput(req.Input, req.DagParentTaskRunIds, byChild)

		if err != nil {
			return nil, err
		}

		childID, err := uuid.NewV7()

		if err != nil {
			return nil, err
		}

		nodeID++
		childIndex := req.ChildIndex

		create := repov2.CreateTaskOpts{
			ID:                 childID,
			Config:             step,
			Input:              input,
			RootTaskID:         info.RootTaskID,
			ParentTaskID:       &taskID,
			ChildIndex:         &childIndex,
			ChildKey:           &key,
			AdditionalMetadata: req.AdditionalMetadata,
			NodeID:             nodeID,
			EntryKey:           key,
		}

		switch {
		case req.IsCancelled:
			msg := repository.TaskCancelledErrorMessage
			create.Final = &repov2.CreatedFinal{Status: repov2.TaskFinalStatusCancelled, Error: &msg}
		case req.IsSkipped:
			// completed with no output, as v1 shows a skipped step; the operator knows it skipped it
			create.Final = &repov2.CreatedFinal{Status: repov2.TaskFinalStatusCompleted, Payload: wrapOutput(step.StepReadableID, "{}")}
		}

		tasks = append(tasks, create)
		results[i] = &operator.DAGStepTriggerResult{NodeId: nodeID, BranchId: durableBranchID, WorkflowRunExternalId: childID}
	}

	if len(tasks) > 0 {
		spawn := repov2.DurableSpawn{TaskID: taskID, InvocationCount: first.InvocationCount, DAG: true}

		finishHeld := parent.carryStart(&spawn)
		defer func() { finishHeld(errors.New("the DAG step trigger that carried this start report did not complete")) }()

		err = d.repo.Views().SpawnDurable(ctx, tenantID, parent.namespace, spawn, tasks)

		if err := d.wrote(taskID, parent, spawn, finishHeld, err); err != nil {
			return nil, err
		}

		parent.nextNodeID = nodeID
	}

	// the operator is blocked in this call until it returns, and reads the invocation after
	go d.sendKnown(context.WithoutCancel(ctx), tenantID, taskID, first.InvocationCount, known)

	return results, nil
}

func dagStep(cfg *repov2.TaskConfig, actionID string) *repov2.TaskConfig {
	if cfg.OnFailure != nil && cfg.OnFailure.ActionID == actionID {
		return cfg.OnFailure
	}

	i := slices.IndexFunc(cfg.Steps, func(s *repov2.TaskConfig) bool { return s.ActionID == actionID })

	if i < 0 {
		return nil
	}

	return cfg.Steps[i]
}

func dagStepResult(e *repov2.DurableLogEntry) *operator.DAGStepTriggerResult {
	r := &operator.DAGStepTriggerResult{NodeId: e.NodeID, BranchId: durableBranchID, WorkflowRunExternalId: e.ChildID, IsSatisfied: e.Satisfied}

	if e.Satisfied {
		if e.Status == string(repov2.TaskFinalStatusCompleted) {
			r.ResultPayload = unwrapStepOutput(e.Payload)
		} else {
			msg := entryError(e.Status, e.Payload)
			r.IsFailure, r.ErrorMessage = true, &msg
		}
	}

	return r
}

// entryError is the error a child that did not complete ends its entry with: v1's message for a
// cancelled child, which is how a durable task (the DAG operator among them) tells a cancelled
// child from a failed one.
func entryError(status string, payload []byte) string {
	if status == string(repov2.TaskFinalStatusCancelled) {
		return repository.TaskCancelledErrorMessage
	}

	return string(payload)
}

// dagStepInput is a step's action payload: the run's input, and the outputs of the finished steps
// the operator names, by readable id; the errors of the ones that failed go in step_run_errors, as
// v1 sends them, for an on-failure step to read.
func dagStepInput(input string, finished []uuid.UUID, byChild map[uuid.UUID]*repov2.DurableLogEntry) ([]byte, error) {
	parents := make(map[string]json.RawMessage)
	var errs map[string]string

	for _, id := range finished {
		e, ok := byChild[id]

		if !ok || !e.Satisfied || e.Step == "" {
			continue
		}

		switch e.Status {
		case string(repov2.TaskFinalStatusCompleted):
			if out := unwrapStepOutput(e.Payload); len(out) > 0 {
				parents[e.Step] = out
			}
		case string(repov2.TaskFinalStatusFailed):
			if errs == nil {
				errs = make(map[string]string)
			}

			errs[e.Step] = string(e.Payload)
		}
	}

	parentsJSON, err := json.Marshal(parents)

	if err != nil {
		return nil, err
	}

	if input == "" {
		input = "{}"
	}

	return json.Marshal(struct {
		Input         json.RawMessage   `json:"input"`
		Parents       json.RawMessage   `json:"parents"`
		Triggers      json.RawMessage   `json:"triggers"`
		StepRunErrors map[string]string `json:"step_run_errors,omitempty"`
	}{json.RawMessage(input), parentsJSON, json.RawMessage("{}"), errs})
}

// unwrapStepOutput is a step's output as its worker returned it: the dispatcher stores a completed
// task's output under its name (wrapOutput), the only key.
func unwrapStepOutput(body []byte) []byte {
	var wrapped map[string]json.RawMessage

	if err := json.Unmarshal(body, &wrapped); err != nil || len(wrapped) != 1 {
		return body
	}

	for _, out := range wrapped {
		return out
	}

	return body
}

// CancelDAGChildren cancels steps of a DAG run the operator is cancelling.
func (d *Dispatcher) CancelDAGChildren(ctx context.Context, tenantID uuid.UUID, taskIDs []uuid.UUID) error {
	if len(taskIDs) == 0 {
		return nil
	}

	_, err := d.repo.Views().CancelRuns(ctx, tenantID, taskIDs)

	return err
}

// CancelTaskWithReason ends a task the operator runs as cancelled, with its message.
func (d *Dispatcher) CancelTaskWithReason(ctx context.Context, tenantID uuid.UUID, request *contracts.StepActionEvent) (*contracts.ActionEventResponse, error) {
	taskID, err := uuid.Parse(request.TaskRunExternalId)

	if err != nil {
		return nil, fmt.Errorf("invalid task id: %w", err)
	}

	info, err := d.taskInfo(ctx, tenantID, taskID)

	if err != nil {
		return nil, err
	}

	msg := request.EventPayload

	if err := d.finalize(ctx, tenantID, taskID, info, request.RetryCount, repov2.TaskFinalStatusCancelled, []byte(msg), &msg); err != nil {
		return nil, err
	}

	return &contracts.ActionEventResponse{TenantId: tenantID.String(), WorkerId: request.WorkerId}, nil
}
