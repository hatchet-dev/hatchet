package v2

import (
	"bytes"
	"cmp"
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

	"github.com/hatchet-dev/hatchet/internal/enumerables"
	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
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
	var registered []uuid.UUID

	return d.durableLoop(ctx, tenantID, &durableSession{sendFn: send}, &registered, receive)
}

// durableLoop serves a durable task stream's requests in order until it ends, then takes the
// stream off the tasks registered on it.
func (d *Dispatcher) durableLoop(ctx context.Context, tenantID uuid.UUID, session *durableSession, registered *[]uuid.UUID, receive func() (*contracts.DurableTaskRequest, error)) error {
	defer func() {
		for _, taskID := range *registered {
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
			worker, err := d.worker(ctx, tenantID, msg.RegisterWorker.WorkerId)

			if err != nil {
				return err
			}

			if err := d.repo.Views().DurableListenerConnected(ctx, tenantID, worker.Namespace, worker.ID, d.processID); err != nil {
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
			if err := d.serve(ctx, tenantID, session, registered, msg.TriggerRuns.DurableTaskExternalId, msg.TriggerRuns.InvocationCount, func(taskID uuid.UUID) (bool, error) {
				// requests of one stream are handled in order; the SDK multiplexes its tasks over
				// one stream and waits for each ack, so a slow spawn delays only that stream
				return d.handleTriggerRuns(ctx, tenantID, taskID, session, msg.TriggerRuns)
			}); err != nil {
				return err
			}
		case *contracts.DurableTaskRequest_WaitFor:
			if err := d.serve(ctx, tenantID, session, registered, msg.WaitFor.DurableTaskExternalId, msg.WaitFor.InvocationCount, func(taskID uuid.UUID) (bool, error) {
				return d.handleWaitFor(ctx, tenantID, taskID, session, msg.WaitFor)
			}); err != nil {
				return err
			}
		case *contracts.DurableTaskRequest_Memo:
			if err := d.serve(ctx, tenantID, session, registered, msg.Memo.DurableTaskExternalId, msg.Memo.InvocationCount, func(taskID uuid.UUID) (bool, error) {
				return d.handleMemo(ctx, tenantID, taskID, session, msg.Memo)
			}); err != nil {
				return err
			}
		case *contracts.DurableTaskRequest_CompleteMemo:
			ref := msg.CompleteMemo.GetRef()

			if err := d.serve(ctx, tenantID, session, registered, ref.GetDurableTaskExternalId(), ref.GetInvocationCount(), func(taskID uuid.UUID) (bool, error) {
				return false, d.handleCompleteMemo(ctx, tenantID, taskID, msg.CompleteMemo)
			}); err != nil {
				return err
			}
		case *contracts.DurableTaskRequest_WorkerStatus:
			d.handleWorkerStatus(ctx, tenantID, session, registered, msg.WorkerStatus)
		case *contracts.DurableTaskRequest_EvictInvocation:
			if err := d.handleEvictInvocation(ctx, tenantID, session, msg.EvictInvocation); err != nil {
				return err
			}
		default:
			d.l.Warn().Msgf("v2 dispatcher: unsupported durable task request %T", msg)
		}
	}
}

// serve runs one durable request of a task and reports its failure to the worker, as the
// durable stream's error response, on the request's task and invocation.
func (d *Dispatcher) serve(ctx context.Context, tenantID uuid.UUID, session *durableSession, registered *[]uuid.UUID, externalID string, invocation int32, handle func(uuid.UUID) (bool, error)) error {
	taskID, err := uuid.Parse(externalID)

	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid durable task id: %w", err))
	}

	installed, err := handle(taskID)

	if installed {
		*registered = append(*registered, taskID)
	}

	if err == nil {
		return nil
	}

	resp := &contracts.DurableTaskErrorResponse{
		Ref:          &contracts.DurableEventLogEntryRef{DurableTaskExternalId: externalID, InvocationCount: invocation},
		ErrorMessage: err.Error(),
	}

	var nde *nonDeterminism

	if errors.As(err, &nde) {
		resp.ErrorType = contracts.DurableTaskErrorType_DURABLE_TASK_ERROR_TYPE_NONDETERMINISM
		resp.Ref.BranchId, resp.Ref.NodeId = durableBranchID, nde.node
	} else {
		d.l.Error().Err(err).Str("task_id", taskID.String()).Msg("v2 dispatcher: could not serve durable request")
	}

	return session.send(&contracts.DurableTaskResponse{Message: &contracts.DurableTaskResponse_Error{Error: resp}})
}

// nonDeterminism is a replaying invocation's request that the entry at its node in the log was
// not made for: the task no longer does what the run it replays did.
type nonDeterminism struct {
	node int64
	msg  string
}

func (e *nonDeterminism) Error() string { return e.msg }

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

	if err := parent.current(taskID, req.InvocationCount); err != nil {
		return false, err
	}

	// nothing to spawn writes nothing, so it cannot carry the start report either
	if len(req.TriggerOpts) == 0 {
		return false, errors.New("trigger_runs request names no runs")
	}

	// validated: completions of this task's entries go to this stream from here on
	d.durableByTask.Store(taskID, session)

	// Each child resolves to an entry of the log. A replaying invocation's resolve to the entries
	// already there, in node order, until the replay reaches the log's end. A child key the task
	// already spawned under resolves to that spawn's entry and takes no node, as in v1. The rest
	// are spawned, on the nodes that follow the log's end.
	acks := make([]*contracts.DurableTaskRunAckEntry, len(req.TriggerOpts))
	var known []*repov2.DurableLogEntry
	var tasks []repov2.CreateTaskOpts
	inBatch := make(map[string]*contracts.DurableTaskRunAckEntry)
	nodeID := parent.nextNodeID

	spawn := repov2.DurableSpawn{TaskID: taskID, InvocationCount: req.InvocationCount}

	for i, opt := range req.TriggerOpts {
		key := repov2.RunEntryKey(opt.Name, []byte(opt.Input))
		spawnKey := durableSpawnKey(opt)

		if spawnKey != "" {
			if ack, ok := inBatch[spawnKey]; ok {
				acks[i] = ack
				continue
			}

			if parent.spawned[spawnKey] {
				e, err := d.spawnedEntry(ctx, tenantID, taskID, parent, spawnKey)

				if err != nil {
					return true, err
				}

				// a spawn key names one child whatever the input, as in v1; asking it of another task
				// is non-determinism. The entry's key is over the task and the input it was spawned
				// with, so it is compared over that input.
				if e.Key != "" && e.Key != key {
					spawnedInput, err := d.repo.Views().ReadRunInput(ctx, tenantID, e.ChildID)

					if err != nil {
						return true, err
					}

					if e.Key != repov2.RunEntryKey(opt.Name, spawnedInput) {
						return true, &nonDeterminism{
							node: e.NodeID,
							msg:  fmt.Sprintf("non-determinism detected: node %d of durable task %s spawned a different task under spawn key %q, and this invocation asked it of %s", e.NodeID, taskID, spawnKey, opt.Name),
						}
					}
				}

				acks[i] = &contracts.DurableTaskRunAckEntry{NodeId: e.NodeID, BranchId: durableBranchID, WorkflowRunExternalId: e.ChildID.String()}
				known = append(known, e)

				continue
			}
		}

		if parent.replays {
			e, err := d.replayNext(ctx, tenantID, taskID, parent, repov2.DurableEntryKindRun, key)

			if err != nil {
				return true, d.withInputDifference(ctx, tenantID, parent, err, []byte(opt.Input))
			}

			if e != nil {
				acks[i] = &contracts.DurableTaskRunAckEntry{NodeId: e.NodeID, BranchId: durableBranchID, WorkflowRunExternalId: e.ChildID.String()}
				known = append(known, e)

				if e.SpawnKey != "" {
					parent.markSpawned(e.SpawnKey)
				}

				continue
			}
		}

		cfg, err := d.repo.Configs().GetLatest(ctx, tenantID, parent.namespace, opt.Name)

		if err != nil {
			return true, err
		}

		childID, err := uuid.NewV7()

		if err != nil {
			return true, err
		}

		nodeID++

		create := repov2.CreateTaskOpts{
			ID:           childID,
			Config:       cfg,
			Input:        []byte(opt.Input),
			RootTaskID:   childID,
			ParentTaskID: &taskID,
			ChildIndex:   opt.ChildIndex,
			ChildKey:     opt.ChildKey,
			NodeID:       nodeID,
			EntryKey:     key,
		}

		if opt.AdditionalMetadata != nil {
			create.AdditionalMetadata = []byte(*opt.AdditionalMetadata)
		}

		if opt.DesiredWorkerId != nil {
			desired, err := uuid.Parse(*opt.DesiredWorkerId)

			if err != nil {
				return true, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid desired worker id: %w", err))
			}

			create.DesiredWorkerID = &desired
		}

		if len(opt.DesiredWorkerLabels) > 0 {
			rows := make([]*sqlcv1.GetDesiredLabelsRow, 0, len(opt.DesiredWorkerLabels))

			for key, label := range opt.DesiredWorkerLabels {
				rows = append(rows, v1.ProtoToDesiredWorkerLabel(key, label.StrValue, label.IntValue, label.Required, label.Weight, label.Comparator))
			}

			if create.DesiredWorkerLabels, err = json.Marshal(rows); err != nil {
				return true, fmt.Errorf("could not encode desired worker labels: %w", err)
			}
		}

		tasks = append(tasks, create)
		acks[i] = &contracts.DurableTaskRunAckEntry{NodeId: nodeID, BranchId: durableBranchID, WorkflowRunExternalId: childID.String()}

		if spawnKey != "" {
			inBatch[spawnKey] = acks[i]
		}
	}

	if len(tasks) > 0 {
		finishHeld := parent.carryStart(&spawn)
		defer func() { finishHeld(errors.New("the durable request that carried this start report did not complete")) }()

		err = d.repo.Views().SpawnDurable(ctx, tenantID, parent.namespace, spawn, tasks)

		if err := d.wrote(taskID, parent, spawn, finishHeld, err); err != nil {
			return true, err
		}

		parent.nextNodeID = nodeID

		for key := range inBatch {
			parent.markSpawned(key)
		}
	}

	err = session.send(&contracts.DurableTaskResponse{
		Message: &contracts.DurableTaskResponse_TriggerRunsAck{
			TriggerRunsAck: &contracts.DurableTaskEventTriggerRunsAckResponse{
				DurableTaskExternalId: req.DurableTaskExternalId,
				InvocationCount:       req.InvocationCount,
				RunEntries:            acks,
			},
		},
	})

	if err != nil {
		return true, err
	}

	d.sendKnown(ctx, tenantID, taskID, req.InvocationCount, enumerables.Filter(known, func(e *repov2.DurableLogEntry) bool { return !parent.unreleasedNode[e.NodeID] }))

	return true, nil
}

// carryStart has the request's batch write the task's start report when the request overtook it.
// The returned func settles a start report held back for it with the batch's result.
func (t *inflightTask) carryStart(spawn *repov2.DurableSpawn) func(error) {
	// A durable task's first request usually overtakes its start report, which is still being
	// held back. This batch then writes TASK_STARTED too: one commit, and the assignment is
	// acknowledged by the first thing the worker did, whatever happens to the start report.
	var held *heldStart

	if held = t.claimStart(nil); held != nil {
		spawn.StartedAt, spawn.Attempt = &held.at, held.attempt
	} else if !t.acked.Load() {
		// the request overtook the start report altogether (the SDK sends that one on the side):
		// the task has evidently started, so say so now and let the report be a no-op
		now := time.Now()
		spawn.StartedAt = &now
	}

	return func(err error) {
		if held != nil {
			held.err = err
			close(held.done)
			held = nil
		}
	}
}

// wrote settles a durable request's batch: err is its result.
func (d *Dispatcher) wrote(taskID uuid.UUID, parent *inflightTask, spawn repov2.DurableSpawn, finishHeld func(error), err error) error {
	if spawn.StartedAt != nil && err == nil {
		parent.acked.Store(true)
	}

	// a start report that could not be written with the request goes back to its own call, which
	// writes it (Dispatcher.start)
	finishHeld(err)

	if err != nil && repov2.IsStaleInvocation(err) {
		// another invocation or another process extended the log: this process's view of the
		// task is out of date and is read again on the next request
		d.tasks.CompareAndDelete(taskID, parent)
	}

	return err
}

// handleWaitFor registers a durable task's wait on sleeps and user events as the next entry of its
// log. The scheduler satisfies it. Like handleTriggerRuns, it reports whether it made the stream
// the task's durable stream.
func (d *Dispatcher) handleWaitFor(ctx context.Context, tenantID, taskID uuid.UUID, session *durableSession, req *contracts.DurableTaskWaitForRequest) (bool, error) {
	parent, err := d.taskInfo(ctx, tenantID, taskID)

	if err != nil {
		return false, fmt.Errorf("could not find durable task %s: %w", taskID, err)
	}

	ctx, span := telemetry.NewSpanWithCarrier(ctx, "v2-durable-wait-for", parent.trace)
	defer span.End()

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "tenant.id", Value: tenantID},
		telemetry.AttributeKV{Key: "task.id", Value: taskID},
	)

	parent.mu.Lock()
	defer parent.mu.Unlock()

	if err := parent.current(taskID, req.InvocationCount); err != nil {
		return false, err
	}

	// the deadlines run from the request, and are fixed in the log from here on
	now := time.Now()
	conditions, err := waitConditions(req.WaitForConditions, now)

	if err != nil {
		return false, connect.NewError(connect.CodeInvalidArgument, err)
	}

	d.durableByTask.Store(taskID, session)

	var known *repov2.DurableLogEntry

	if parent.replays {
		if known, err = d.replayNext(ctx, tenantID, taskID, parent, repov2.DurableEntryKindWait, repov2.WaitEntryKey(conditions)); err != nil {
			return true, err
		}
	}

	nodeID := parent.nextNodeID + 1

	if known != nil {
		nodeID = known.NodeID
	}

	if known == nil || !known.Satisfied {
		spawn := repov2.DurableSpawn{TaskID: taskID, InvocationCount: req.InvocationCount}

		finishHeld := parent.carryStart(&spawn)
		defer func() { finishHeld(errors.New("the durable request that carried this start report did not complete")) }()

		if known == nil {
			err = d.repo.Views().RegisterWait(ctx, tenantID, parent.namespace, spawn, nodeID, conditions, now)
		} else {
			// never satisfied (its task was cancelled while it waited): registered again with its
			// original deadlines, the log staying where it is
			err = d.repo.Views().RearmWait(ctx, tenantID, parent.namespace, spawn, nodeID, parent.nextNodeID, known.Conditions, now)
		}

		if err := d.wrote(taskID, parent, spawn, finishHeld, err); err != nil {
			return true, err
		}

		if known == nil {
			parent.nextNodeID = nodeID
		}
	}

	err = session.send(&contracts.DurableTaskResponse{
		Message: &contracts.DurableTaskResponse_WaitForAck{
			WaitForAck: &contracts.DurableTaskEventWaitForAckResponse{
				Ref: &contracts.DurableEventLogEntryRef{
					DurableTaskExternalId: req.DurableTaskExternalId,
					InvocationCount:       req.InvocationCount,
					BranchId:              durableBranchID,
					NodeId:                nodeID,
				},
			},
		},
	})

	if err != nil {
		return true, err
	}

	if known != nil && !parent.unreleasedNode[known.NodeID] {
		d.sendKnown(ctx, tenantID, taskID, req.InvocationCount, []*repov2.DurableLogEntry{known})
	}

	return true, nil
}

// handleMemo resolves a memo to an entry of the log: the one already there for a replaying
// invocation, whose value the worker then reuses, else a new one for the worker to complete.
func (d *Dispatcher) handleMemo(ctx context.Context, tenantID, taskID uuid.UUID, session *durableSession, req *contracts.DurableTaskMemoRequest) (bool, error) {
	parent, err := d.taskInfo(ctx, tenantID, taskID)

	if err != nil {
		return false, fmt.Errorf("could not find durable task %s: %w", taskID, err)
	}

	ctx, span := telemetry.NewSpanWithCarrier(ctx, "v2-durable-memo", parent.trace)
	defer span.End()

	parent.mu.Lock()
	defer parent.mu.Unlock()

	if err := parent.current(taskID, req.InvocationCount); err != nil {
		return false, err
	}

	d.durableByTask.Store(taskID, session)

	ack := &contracts.DurableTaskEventMemoAckResponse{
		Ref: &contracts.DurableEventLogEntryRef{DurableTaskExternalId: req.DurableTaskExternalId, InvocationCount: req.InvocationCount, BranchId: durableBranchID},
	}

	var known *repov2.DurableLogEntry

	if parent.replays {
		if known, err = d.replayNext(ctx, tenantID, taskID, parent, repov2.DurableEntryKindMemo, repov2.MemoEntryKey(req.Key)); err != nil {
			return true, err
		}
	}

	if known != nil {
		ack.Ref.NodeId = known.NodeID

		// an entry whose value never came (its worker died computing it) is computed again
		if known.Satisfied {
			ack.MemoAlreadyExisted, ack.MemoResultPayload = true, known.Payload
		}
	} else {
		nodeID := parent.nextNodeID + 1
		spawn := repov2.DurableSpawn{TaskID: taskID, InvocationCount: req.InvocationCount}

		finishHeld := parent.carryStart(&spawn)
		defer func() { finishHeld(errors.New("the durable request that carried this start report did not complete")) }()

		err := d.repo.Views().CreateMemo(ctx, tenantID, parent.namespace, spawn, nodeID, req.Key, req.Payload)

		if err := d.wrote(taskID, parent, spawn, finishHeld, err); err != nil {
			return true, err
		}

		parent.nextNodeID = nodeID
		ack.Ref.NodeId = nodeID
	}

	return true, session.send(&contracts.DurableTaskResponse{Message: &contracts.DurableTaskResponse_MemoAck{MemoAck: ack}})
}

// handleCompleteMemo records the value the worker computed for a memo entry.
func (d *Dispatcher) handleCompleteMemo(ctx context.Context, tenantID, taskID uuid.UUID, req *contracts.DurableTaskCompleteMemoRequest) error {
	parent, err := d.taskInfo(ctx, tenantID, taskID)

	if err != nil {
		return fmt.Errorf("could not find durable task %s: %w", taskID, err)
	}

	return d.repo.Views().CompleteMemo(ctx, tenantID, parent.namespace, taskID, req.Ref.InvocationCount, req.Ref.NodeId, req.Payload)
}

// current refuses a request that is not from the task's current invocation of a durable task.
// Called with t.mu held.
func (t *inflightTask) current(taskID uuid.UUID, invocation int32) error {
	if !t.isDurable {
		return fmt.Errorf("task %s is not a durable task", taskID)
	}

	if invocation != t.invocationCount {
		return fmt.Errorf("stale invocation %d of durable task %s (current is %d)", invocation, taskID, t.invocationCount)
	}

	return nil
}

// durableSpawnKey is a durable spawn's identity under its parent, v1's: its child key, else its
// child index; empty for a spawn that names neither.
func durableSpawnKey(opt *contracts.TriggerWorkflowRequest) string {
	if opt.ChildKey == nil && opt.ChildIndex == nil {
		return ""
	}

	return repov2.SpawnKey(opt.GetChildIndex(), opt.ChildKey)
}

// markSpawned records a child key the current invocation has spawned under. Called with t.mu held.
func (t *inflightTask) markSpawned(key string) {
	if t.spawned == nil {
		t.spawned = make(map[string]bool)
	}

	t.spawned[key] = true
}

// replayNext resolves a replaying invocation's next request to the entry at the next node of the
// task's log, read on its first request. It is nil once the replay has reached the log's end:
// from there on the invocation extends the log like a first one. Called with parent.mu held.
func (d *Dispatcher) replayNext(ctx context.Context, tenantID, taskID uuid.UUID, parent *inflightTask, kind, key string) (*repov2.DurableLogEntry, error) {
	if err := d.loadLog(ctx, tenantID, taskID, parent); err != nil {
		return nil, err
	}

	if parent.unreleasedNode == nil {
		orderLog(parent)
	}

	node := parent.replayed + 1

	if node > parent.nextNodeID {
		parent.replays, parent.log = false, nil
		d.releaseInOrder(ctx, tenantID, taskID, parent, node)

		return nil, nil
	}

	e, ok := parent.log[node]

	if !ok {
		return nil, fmt.Errorf("the log of durable task %s has no node %d", taskID, node)
	}

	if e.Kind != kind || (e.Key != "" && e.Key != key) {
		return nil, &nonDeterminism{
			node: node,
			msg:  fmt.Sprintf("non-determinism detected: node %d of durable task %s was a %s entry, and this replay asked for a different %s", node, taskID, e.Kind, kind),
		}
	}

	parent.replayed = node
	d.releaseInOrder(ctx, tenantID, taskID, parent, node)

	return e, nil
}

func (d *Dispatcher) loadLog(ctx context.Context, tenantID, taskID uuid.UUID, parent *inflightTask) error {
	if parent.log != nil {
		return nil
	}

	log, err := d.repo.Views().ReadDurableLog(ctx, tenantID, taskID)

	if err != nil {
		return fmt.Errorf("could not read the log of durable task %s: %w", taskID, err)
	}

	parent.log = log

	return nil
}

// withInputDifference adds to a spawn's non-determinism error where its input parts from the
// input the entry's child was spawned with, as v1 reports it.
func (d *Dispatcher) withInputDifference(ctx context.Context, tenantID uuid.UUID, parent *inflightTask, err error, received []byte) error {
	var nde *nonDeterminism

	if !errors.As(err, &nde) {
		return err
	}

	e := parent.log[nde.node]

	if e == nil || e.Kind != repov2.DurableEntryKindRun {
		return err
	}

	expected, readErr := d.repo.Views().ReadRunInput(ctx, tenantID, e.ChildID)

	if readErr != nil || bytes.Equal(expected, received) {
		return err
	}

	at := 0

	for at < len(expected) && at < len(received) && expected[at] == received[at] {
		at++
	}

	excerpt := func(input []byte) string {
		return strings.ToValidUTF8(string(input[max(0, at-20):min(len(input), at+40)]), "")
	}

	nde.msg += fmt.Sprintf("\n  input differs at byte %d:\n    expected: %s\n    received: %s", at, excerpt(expected), excerpt(received))

	return nde
}

// spawnedEntry is the entry of the task's log that spawned under the child key, as the log has
// it now. Called with parent.mu held.
func (d *Dispatcher) spawnedEntry(ctx context.Context, tenantID, taskID uuid.UUID, parent *inflightTask, childKey string) (*repov2.DurableLogEntry, error) {
	log := parent.log

	if log == nil {
		var err error

		if log, err = d.repo.Views().ReadDurableLog(ctx, tenantID, taskID); err != nil {
			return nil, fmt.Errorf("could not read the log of durable task %s: %w", taskID, err)
		}
	}

	var found *repov2.DurableLogEntry

	for _, e := range log {
		if e.Kind == repov2.DurableEntryKindRun && e.SpawnKey == childKey && (found == nil || e.NodeID > found.NodeID) {
			found = e
		}
	}

	if found == nil {
		return nil, fmt.Errorf("the log of durable task %s holds no child spawned under key %q", taskID, childKey)
	}

	return found, nil
}

// sendKnown sends the worker the results the log already holds for entries it resolved to.
func (d *Dispatcher) sendKnown(ctx context.Context, tenantID, taskID uuid.UUID, invocation int32, entries []*repov2.DurableLogEntry) {
	for _, e := range entries {
		if !e.Satisfied {
			continue
		}

		d.sendSatisfied(ctx, &repov2.SatisfiedEntry{
			Waiter:          repov2.Waiter{TaskID: taskID, NodeID: e.NodeID, DAG: e.DAG},
			TenantID:        tenantID,
			InvocationCount: invocation,
			Status:          e.Status,
			Payload:         e.Payload,
		})
	}
}

// waitConditions reads a wait's conditions, its sleeps ending relative to now. A condition with no
// or-group is an alternative of its own.
func waitConditions(req *contracts.DurableEventListenerConditions, now time.Time) ([]repov2.WaitCondition, error) {
	var out []repov2.WaitCondition

	base := func(b *contracts.BaseMatchCondition) (repov2.WaitCondition, error) {
		c := repov2.WaitCondition{ReadableDataKey: b.GetReadableDataKey(), Action: b.GetAction().String(), Expression: b.GetExpression()}

		if b.GetOrGroupId() == "" {
			c.OrGroupID = uuid.New()
			return c, nil
		}

		id, err := uuid.Parse(b.GetOrGroupId())

		if err != nil {
			return c, fmt.Errorf("invalid or-group id: %w", err)
		}

		c.OrGroupID = id

		return c, nil
	}

	for _, sc := range req.GetSleepConditions() {
		c, err := base(sc.GetBase())

		if err != nil {
			return nil, err
		}

		d, err := time.ParseDuration(sc.GetSleepFor())

		if err != nil {
			return nil, fmt.Errorf("invalid sleep duration %q: %w", sc.GetSleepFor(), err)
		}

		until := now.Add(d)
		c.Kind, c.SleepFor, c.SleepUntil = sqlcv2.V2WaitKindSLEEP, sc.GetSleepFor(), &until
		out = append(out, c)
	}

	for _, ec := range req.GetUserEventConditions() {
		c, err := base(ec.GetBase())

		if err != nil {
			return nil, err
		}

		c.Kind, c.EventKey, c.EventScope = sqlcv2.V2WaitKindUSEREVENT, ec.GetUserEventKey(), ec.GetEventScope()

		if ec.ConsiderEventsSince != nil {
			since := ec.GetConsiderEventsSince().AsTime()
			c.Since = &since
		}
		out = append(out, c)
	}

	if len(out) == 0 {
		return nil, errors.New("wait_for request has no conditions")
	}

	return out, nil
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
		// the stream that spawned the entry is gone: the worker's status on the stream it
		// reconnects on has it sent then (handleWorkerStatus)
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

	// a DAG step's result is its output as the step returned it, which its conditions read
	if e.DAG && e.Status == "COMPLETED" {
		resp.Payload = repov2.UnwrapStepOutput(e.Payload)
	}

	if e.SatisfiedOrder > 0 {
		order := e.SatisfiedOrder
		resp.SatisfiedOrder = &order
	}

	if e.Status != "COMPLETED" {
		msg := string(e.Payload)

		// the DAG operator tells a cancelled step from a failed one by this message alone
		if e.DAG && e.Status == string(repov2.TaskFinalStatusCancelled) {
			msg = v1.TaskCancelledErrorMessage
		}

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

// handleEvictInvocation gives up the waiting invocation its worker evicted. The worker holds the
// invocation until it is acked, also when there was nothing left to evict: a stale invocation's
// eviction changes nothing.
func (d *Dispatcher) handleEvictInvocation(ctx context.Context, tenantID uuid.UUID, session *durableSession, req *contracts.DurableTaskEvictInvocationRequest) error {
	fail := func(msg string) error {
		return session.send(&contracts.DurableTaskResponse{Message: &contracts.DurableTaskResponse_Error{Error: &contracts.DurableTaskErrorResponse{
			Ref:          &contracts.DurableEventLogEntryRef{DurableTaskExternalId: req.DurableTaskExternalId, InvocationCount: req.InvocationCount},
			ErrorMessage: msg,
		}}})
	}

	taskID, err := uuid.Parse(req.DurableTaskExternalId)

	if err != nil {
		return fail(fmt.Sprintf("invalid durable_task_external_id: %v", err))
	}

	reason := req.GetReason()

	if reason == "" {
		reason = "Task paused and evicted from worker"
	}

	evicted, err := d.repo.Views().EvictTask(ctx, tenantID, taskID, req.InvocationCount, reason)

	if err != nil {
		d.l.Error().Err(err).Str("task_id", taskID.String()).Msg("v2 dispatcher: could not evict durable task")
		return fail("failed to evict task")
	}

	if evicted {
		if t, ok := d.tasks.Load(taskID); ok && t.invocationCount == req.InvocationCount {
			d.tasks.CompareAndDelete(taskID, t)
		}
	}

	return session.send(&contracts.DurableTaskResponse{Message: &contracts.DurableTaskResponse_EvictionAck{EvictionAck: &contracts.DurableTaskEvictionAckResponse{
		InvocationCount:       req.InvocationCount,
		DurableTaskExternalId: req.DurableTaskExternalId,
	}}})
}

// orderLog queues a replaying invocation's satisfied entries in the order they were first
// satisfied. The worker hands each result to its waiter in the order it got them, so releasing them
// in that order, each once the replay has created the nodes that existed when it was satisfied,
// resumes coroutines that ran concurrently as they did, and they spawn and wait in the same node
// order. Called with parent.mu held.
func orderLog(parent *inflightTask) {
	parent.unreleasedNode = make(map[int64]bool)

	parent.unreleased = enumerables.Filter(slices.Collect(maps.Values(parent.log)), func(e *repov2.DurableLogEntry) bool {
		// a memo's value comes with its ack; a node past the log's end is no part of this branch
		return e.Satisfied && e.Kind != repov2.DurableEntryKindMemo && e.NodeID <= parent.nextNodeID
	})

	slices.SortFunc(parent.unreleased, func(a, b *repov2.DurableLogEntry) int {
		return cmp.Compare(a.SatisfiedEventID, b.SatisfiedEventID)
	})

	for _, e := range parent.unreleased {
		parent.unreleasedNode[e.NodeID] = true
	}
}

// releaseInOrder sends the queued results the replay has reached, having created node. Called with
// parent.mu held.
func (d *Dispatcher) releaseInOrder(ctx context.Context, tenantID, taskID uuid.UUID, parent *inflightTask, node int64) {
	for len(parent.unreleased) > 0 && parent.unreleased[0].SatisfiedAfterNode <= node {
		e := parent.unreleased[0]
		parent.unreleased = parent.unreleased[1:]
		delete(parent.unreleasedNode, e.NodeID)

		d.sendSatisfied(ctx, &repov2.SatisfiedEntry{
			Waiter:          repov2.Waiter{TaskID: taskID, NodeID: e.NodeID, DAG: e.DAG},
			TenantID:        tenantID,
			InvocationCount: parent.invocationCount,
			Status:          e.Status,
			Payload:         e.Payload,
		})
	}

	if len(parent.unreleased) == 0 {
		d.flushHeld(ctx, parent)
	}
}

// handleWorkerStatus takes over the durable tasks a worker waits on, as it reports them on a
// stream it reconnected: their completions go to this stream from here on, and an entry satisfied
// while the worker was away, whose delivery found no stream, is sent now.
func (d *Dispatcher) handleWorkerStatus(ctx context.Context, tenantID uuid.UUID, session *durableSession, registered *[]uuid.UUID, req *contracts.DurableTaskWorkerStatusRequest) {
	type invocation struct {
		taskID uuid.UUID
		count  int32
	}

	waiting := make(map[invocation][]int64)

	for _, e := range req.GetWaitingEntries() {
		taskID, err := uuid.Parse(e.GetDurableTaskExternalId())

		if err != nil {
			continue
		}

		key := invocation{taskID, e.GetInvocationCount()}
		waiting[key] = append(waiting[key], e.GetNodeId())
	}

	for inv, nodes := range waiting {
		if err := d.resendWaiting(ctx, tenantID, session, registered, inv.taskID, inv.count, nodes); err != nil {
			d.l.Error().Err(err).Str("task_id", inv.taskID.String()).Msg("v2 dispatcher: could not take over a reconnected durable task")
		}
	}
}

func (d *Dispatcher) resendWaiting(ctx context.Context, tenantID uuid.UUID, session *durableSession, registered *[]uuid.UUID, taskID uuid.UUID, count int32, nodes []int64) error {
	parent, err := d.taskInfo(ctx, tenantID, taskID)

	if err != nil {
		return err
	}

	parent.mu.Lock()
	defer parent.mu.Unlock()

	// a status of an invocation that is no longer current takes over nothing
	if parent.current(taskID, count) != nil {
		return nil
	}

	// the SDK repeats its status for every wait and for each one still pending after a while; only
	// the first on a new stream can find a delivery that went missing, so only it reads the log
	if prev, ok := d.durableByTask.Load(taskID); ok && prev == session {
		return nil
	}

	d.durableByTask.Store(taskID, session)

	*registered = append(*registered, taskID)

	log, err := d.repo.Views().ReadDurableLog(ctx, tenantID, taskID)

	if err != nil {
		return err
	}

	var known []*repov2.DurableLogEntry

	for _, node := range nodes {
		// a replay's results go out in their recorded order, which releaseInOrder keeps
		if e, ok := log[node]; ok && !parent.unreleasedNode[node] {
			known = append(known, e)
		}
	}

	d.sendKnown(ctx, tenantID, taskID, count, known)

	return nil
}

// orderGapWait is how long a completion that came ahead of its satisfied order waits for the ones
// before it. They come from other processes through pubsub, a few milliseconds behind; one that
// never comes (its delivery found no stream) holds the rest back no longer than this.
const orderGapWait = 250 * time.Millisecond

// deliverInOrder sends a live completion to its worker in the order the task's entries were
// satisfied. The worker resumes waiters in the order it gets their results, which decides the order
// concurrent branches append to the log in; a replay releases the results in satisfied order
// (releaseInOrder), so it resumes them as the first run did only if the first run got them so.
func (d *Dispatcher) deliverInOrder(ctx context.Context, e *repov2.SatisfiedEntry) {
	t, ok := d.tasks.Load(e.TaskID)

	if !ok || e.SatisfiedOrder == 0 {
		d.sendSatisfied(ctx, e)
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.ordersKnown || e.InvocationCount != t.invocationCount || e.SatisfiedOrder <= t.sentOrder {
		d.sendSatisfied(ctx, e)
		return
	}

	if t.held == nil {
		t.held = make(map[int64]*repov2.SatisfiedEntry)
	}

	t.held[e.SatisfiedOrder] = e
	d.flushHeld(ctx, t)
}

// replayPending: the invocation replays a log whose earlier results it has yet to release, which
// were satisfied before any completion that comes live, including before its first request has
// read the log. A DAG run's operator replays its log by other means (operator.go). Called with
// t.mu held.
func (t *inflightTask) replayPending() bool {
	return !t.dagRun && t.replays && (t.unreleasedNode == nil || len(t.unreleased) > 0)
}

// flushHeld sends the held completions that are next in order, once the replay has released the
// results before them; releaseInOrder calls it again when it has. One that came ahead of a gap
// waits for the gap no longer than orderGapWait. Called with t.mu held.
func (d *Dispatcher) flushHeld(ctx context.Context, t *inflightTask) {
	if t.replayPending() {
		return
	}

	for e, ok := t.held[t.sentOrder+1]; ok; e, ok = t.held[t.sentOrder+1] {
		d.sendSatisfied(ctx, e)
		delete(t.held, e.SatisfiedOrder)
		t.sentOrder = e.SatisfiedOrder
	}

	if len(t.held) == 0 || t.gapWait {
		return
	}

	t.gapWait = true

	// detached: the wait outlives the request that delivered the completion
	time.AfterFunc(orderGapWait, func() {
		t.mu.Lock()
		defer t.mu.Unlock()

		t.gapWait = false

		if t.replayPending() {
			return
		}

		for _, order := range slices.Sorted(maps.Keys(t.held)) {
			d.sendSatisfied(context.WithoutCancel(ctx), t.held[order])
			delete(t.held, order)
			t.sentOrder = max(t.sentOrder, order)
		}
	})
}
