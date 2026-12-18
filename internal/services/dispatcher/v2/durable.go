package v2

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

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
	// entry is the entry at node, when the log it was read from is not the one held for the task
	entry *repov2.DurableLogEntry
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

	// the keys and indices the log spawned under are known before a child is resolved by them
	if parent.replays {
		if err := d.loadLog(ctx, tenantID, taskID, parent); err != nil {
			return true, err
		}
	}

	// Each child resolves to an entry of the log. A replaying invocation's resolve to the entries
	// already there, in node order, until the replay reaches the log's end. A child key the task
	// already spawned under resolves to that spawn's entry and takes no node, as in v1. The rest
	// are spawned, on the nodes that follow the log's end.
	acks := make([]*contracts.DurableTaskRunAckEntry, len(req.TriggerOpts))
	var known []*repov2.DurableLogEntry
	var tasks []repov2.CreateTaskOpts
	inBatch := make(map[string]*contracts.DurableTaskRunAckEntry)
	inBatchIndex := make(map[int32]*indexedSpawn)
	nodeID := parent.nextNodeID

	spawn := repov2.DurableSpawn{TaskID: taskID, InvocationCount: req.InvocationCount}

	for i, opt := range req.TriggerOpts {
		key := repov2.RunEntryKey(opt.Name, []byte(opt.Input))
		if opt.ChildKey != nil {
			if ack, ok := inBatch[*opt.ChildKey]; ok {
				acks[i] = ack
				continue
			}

			if parent.spawned[*opt.ChildKey] {
				e, err := d.spawnedEntry(ctx, tenantID, taskID, *opt.ChildKey)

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
							msg:  fmt.Sprintf("non-determinism detected: node %d of durable task %s spawned a different task under child key %q, and this invocation asked it of %s", e.NodeID, taskID, *opt.ChildKey, opt.Name),
						}
					}
				}

				acks[i] = &contracts.DurableTaskRunAckEntry{NodeId: e.NodeID, BranchId: durableBranchID, WorkflowRunExternalId: e.ChildID.String()}
				known = append(known, e)

				continue
			}
		}

		// A spawn under a child index the task already spawned under (the SDK counts its spawns;
		// one counted again is the same spawn) resolves to that spawn, as in v1: the same run again
		// gets its result and takes no node, another run is a non-determinism. A repeat is resolved
		// before the replay's next entry, which it does not consume.
		if opt.ChildIndex != nil {
			if prior, ok := inBatchIndex[*opt.ChildIndex]; ok {
				if prior.key != key {
					return true, &nonDeterminism{
						node: prior.ack.NodeId,
						msg:  fmt.Sprintf("non-determinism detected: child index %d of durable task %s is spawned under twice in one request, for different runs", *opt.ChildIndex, taskID),
					}
				}

				acks[i] = prior.ack

				continue
			}

			if parent.indexed[*opt.ChildIndex] {
				e, err := d.indexedEntry(ctx, tenantID, taskID, *opt.ChildIndex, key)

				if err != nil {
					return true, d.withInputDifference(ctx, tenantID, parent, err, []byte(opt.Input))
				}

				if e != nil {
					acks[i] = &contracts.DurableTaskRunAckEntry{NodeId: e.NodeID, BranchId: durableBranchID, WorkflowRunExternalId: e.ChildID.String()}
					known = append(known, e)

					continue
				}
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
				parent.markEntry(e)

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

		if opt.ChildKey != nil {
			inBatch[*opt.ChildKey] = acks[i]
		}

		if opt.ChildIndex != nil {
			inBatchIndex[*opt.ChildIndex] = &indexedSpawn{ack: acks[i], key: key}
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

		for _, t := range tasks {
			if t.ChildIndex != nil {
				parent.markIndexed(*t.ChildIndex)
			}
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

	nodes := make([]int64, len(acks))

	for i, ack := range acks {
		nodes[i] = ack.NodeId
	}

	d.sendKnown(ctx, tenantID, taskID, parent, known)
	d.deliverAll(ctx, parent.hand(nodes...))

	return true, nil
}

// indexedSpawn is a spawn of one trigger_runs request by its child index: a later option of the
// request under the same index is the same spawn.
type indexedSpawn struct {
	ack *contracts.DurableTaskRunAckEntry
	key string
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

	if known != nil {
		d.sendKnown(ctx, tenantID, taskID, parent, []*repov2.DurableLogEntry{known})
	}

	d.deliverAll(ctx, parent.hand(nodeID))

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

	if err := session.send(&contracts.DurableTaskResponse{Message: &contracts.DurableTaskResponse_MemoAck{MemoAck: ack}}); err != nil {
		return true, err
	}

	d.deliverAll(ctx, parent.hand(ack.Ref.NodeId))

	return true, nil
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

// markSpawned records a child key the current invocation has spawned under. Called with t.mu held.
func (t *inflightTask) markSpawned(key string) {
	if t.spawned == nil {
		t.spawned = make(map[string]bool)
	}

	t.spawned[key] = true
}

// markIndexed records a child index spawned under. Called with t.mu held.
func (t *inflightTask) markIndexed(index int32) {
	if t.indexed == nil {
		t.indexed = make(map[int32]bool)
	}

	t.indexed[index] = true
}

// markEntry records what a spawn entry of the log was spawned under. Called with t.mu held.
func (t *inflightTask) markEntry(e *repov2.DurableLogEntry) {
	if e.Kind != repov2.DurableEntryKindRun {
		return
	}

	if e.SpawnKey != "" {
		t.markSpawned(e.SpawnKey)
	}

	if e.ChildIndex != nil {
		t.markIndexed(*e.ChildIndex)
	}
}

// pendingDelivery is a completion waiting for its turn on the task's durable stream: a replayed
// result's seq is its DURABLE_ENTRY_SATISFIED event id, a live completion's its arrival.
type pendingDelivery struct {
	seq   int64
	entry *repov2.SatisfiedEntry
}

// byTurn orders pending deliveries by seq, then by node.
func byTurn(a, b *pendingDelivery) int {
	return cmp.Or(cmp.Compare(a.seq, b.seq), cmp.Compare(a.entry.NodeID, b.entry.NodeID))
}

// knownEntry is the completion of an entry the log holds satisfied, as the worker gets it.
func knownEntry(tenantID, taskID uuid.UUID, invocation int32, e *repov2.DurableLogEntry) *repov2.SatisfiedEntry {
	return &repov2.SatisfiedEntry{
		Waiter:          repov2.Waiter{TaskID: taskID, NodeID: e.NodeID, DAG: e.DAG},
		TenantID:        tenantID,
		InvocationCount: invocation,
		Status:          e.Status,
		Payload:         e.Payload,
	}
}

// enqueue puts a completion in pending at its place. Called with t.mu held.
func (t *inflightTask) enqueue(seq int64, e *repov2.SatisfiedEntry) {
	p := &pendingDelivery{seq: seq, entry: e}
	i, _ := slices.BinarySearchFunc(t.pending, p, byTurn)
	t.pending = slices.Insert(t.pending, i, p)
}

// arrived takes a completion routed to this process live: due now when its node is handed, else
// kept in early until the node is (the latest one for the node). One for an entry whose replayed
// result is pending (a duplicate of what the log holds, routed again) is dropped: that result is
// delivered in its turn. Called with t.mu held.
func (t *inflightTask) arrived(e *repov2.SatisfiedEntry) []*repov2.SatisfiedEntry {
	if t.queued(e.NodeID) {
		return nil
	}

	if t.handed[e.NodeID] {
		return []*repov2.SatisfiedEntry{e}
	}

	if t.early == nil {
		t.early = make(map[int64]*pendingDelivery)
	}

	// a duplicate keeps the place of the first arrival
	if p, ok := t.early[e.NodeID]; ok {
		p.entry = e
		return nil
	}

	t.arrivals++
	t.early[e.NodeID] = &pendingDelivery{seq: t.arrivals, entry: e}

	return nil
}

// hand records the nodes the current invocation has just been handed (acked), and returns the
// completions due now: the replayed results released by it, then the live completions that
// arrived for the nodes before they were handed, in arrival order. Called with t.mu held.
func (t *inflightTask) hand(nodes ...int64) []*repov2.SatisfiedEntry {
	if t.handed == nil {
		t.handed = make(map[int64]bool)
	}

	var arrived []*pendingDelivery

	for _, node := range nodes {
		t.handed[node] = true

		if p, ok := t.early[node]; ok {
			delete(t.early, node)
			arrived = append(arrived, p)
		}
	}

	due := t.release()

	slices.SortFunc(arrived, func(a, b *pendingDelivery) int { return cmp.Compare(a.seq, b.seq) })

	for _, p := range arrived {
		due = append(due, p.entry)
	}

	return due
}

// release takes the replayed results due off pending: from its head, while the head's node is
// handed. A result whose entry the replay has not asked for yet waits, and holds the ones behind
// it, which were satisfied after it. Called with t.mu held.
func (t *inflightTask) release() []*repov2.SatisfiedEntry {
	var due []*repov2.SatisfiedEntry

	for len(t.pending) > 0 && t.handed[t.pending[0].entry.NodeID] {
		due = append(due, t.pending[0].entry)
		t.pending = t.pending[1:]
	}

	return due
}

// queued reports whether a completion for the node is pending. Called with t.mu held.
func (t *inflightTask) queued(node int64) bool {
	return slices.ContainsFunc(t.pending, func(p *pendingDelivery) bool { return p.entry.NodeID == node })
}

// deliverAll sends completions on the task's durable stream, in order.
func (d *Dispatcher) deliverAll(ctx context.Context, entries []*repov2.SatisfiedEntry) {
	for _, e := range entries {
		d.deliver(ctx, e)
	}
}

// indexedEntry resolves a spawn under a child index the current generation's log already holds a
// spawn under: that spawn's entry when it asked for the same run, a non-determinism when not, nil
// when the log has no such spawn after all. The log is read now, since the entry may have been
// satisfied since the log held for the replay was read (the worker gets the result again). Called
// with the task's mu held.
func (d *Dispatcher) indexedEntry(ctx context.Context, tenantID, taskID uuid.UUID, index int32, key string) (*repov2.DurableLogEntry, error) {
	log, err := d.repo.Views().ReadDurableLog(ctx, tenantID, taskID)

	if err != nil {
		return nil, fmt.Errorf("could not read the log of durable task %s: %w", taskID, err)
	}

	var found *repov2.DurableLogEntry

	for _, e := range log {
		if e.Kind == repov2.DurableEntryKindRun && !e.Superseded && e.ChildIndex != nil && *e.ChildIndex == index && (found == nil || e.NodeID > found.NodeID) {
			found = e
		}
	}

	if found == nil {
		return nil, nil
	}

	if found.Key != "" && found.Key != key {
		return nil, &nonDeterminism{
			node:  found.NodeID,
			entry: found,
			msg:   fmt.Sprintf("non-determinism detected: child index %d of durable task %s was spawned at node %d, and this spawn under it asks for a different run", index, taskID, found.NodeID),
		}
	}

	return found, nil
}

// replayNext resolves a replaying invocation's next request to the next entry of the task's log,
// read on its first request: the entries of the current generation (a replay from a node leaves
// the ones from that node on superseded, ReadDurableLog), in node order. It is nil once the
// replay has reached the log's end: from there on the invocation extends the log like a first one,
// at the nodes after the last one the topic has. Called with parent.mu held.
func (d *Dispatcher) replayNext(ctx context.Context, tenantID, taskID uuid.UUID, parent *inflightTask, kind, key string) (*repov2.DurableLogEntry, error) {
	if err := d.loadLog(ctx, tenantID, taskID, parent); err != nil {
		return nil, err
	}

	// an entry the invocation was handed by another resolution (a DAG run's step, resolved by its
	// key in TriggerDAGSteps) is not replayed again
	for parent.replayAt < len(parent.replayOrder) && parent.handed[parent.replayOrder[parent.replayAt]] {
		parent.replayAt++
	}

	if parent.replayAt >= len(parent.replayOrder) {
		parent.replays = false
		return nil, nil
	}

	node := parent.replayOrder[parent.replayAt]
	e := parent.log[node]

	if e.Kind != kind || (e.Key != "" && e.Key != key) {
		return nil, &nonDeterminism{
			node: node,
			msg:  fmt.Sprintf("non-determinism detected: node %d of durable task %s was a %s entry, and this replay asked for a different %s", node, taskID, e.Kind, kind),
		}
	}

	parent.replayAt++

	return e, nil
}

// loadLog reads the task's log once for the process: the entries by node, the current
// generation's entries in replay order, and the results it holds for them, queued for delivery in
// the order they were satisfied in. The entries the current invocation wrote itself (before this
// process lost its view of the task, or on the process the assignment went through) are behind the
// replay: handed to it already, their child keys and indices spawned under, and a completion that
// arrived for one of them before this read is delivered now. The rest, written by the invocations
// before it, are what it replays; their keys and indices are marked as the replay resolves them, so
// that a repeat resolves to the entry and a first use takes its turn. Called with parent.mu held.
func (d *Dispatcher) loadLog(ctx context.Context, tenantID, taskID uuid.UUID, parent *inflightTask) error {
	if parent.log != nil {
		return nil
	}

	log, err := d.repo.Views().ReadDurableLog(ctx, tenantID, taskID)

	if err != nil {
		return fmt.Errorf("could not read the log of durable task %s: %w", taskID, err)
	}

	parent.log = log
	parent.replayOrder, parent.replayAt = nil, 0

	var own []int64

	for _, e := range log {
		if e.Superseded {
			continue
		}

		if e.InvocationCount == parent.invocationCount {
			own = append(own, e.NodeID)
			parent.markEntry(e)

			continue
		}

		parent.replayOrder = append(parent.replayOrder, e.NodeID)

		// its result is delivered once the replay asks for the entry, in its turn (release)
		if e.Satisfied {
			parent.pending = append(parent.pending, &pendingDelivery{seq: e.SatisfiedSeq, entry: knownEntry(tenantID, taskID, parent.invocationCount, e)})
		}
	}

	slices.Sort(parent.replayOrder)
	slices.SortFunc(parent.pending, byTurn)
	d.deliverAll(ctx, parent.hand(own...))

	return nil
}

// withInputDifference adds to a spawn's non-determinism error where its input parts from the
// input the entry's child was spawned with, as v1 reports it.
func (d *Dispatcher) withInputDifference(ctx context.Context, tenantID uuid.UUID, parent *inflightTask, err error, received []byte) error {
	var nde *nonDeterminism

	if !errors.As(err, &nde) {
		return err
	}

	e := nde.entry

	if e == nil {
		e = parent.log[nde.node]
	}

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

// spawnedEntry is the entry of the task's log that spawned under the child key, as the log has it
// now: the latest one of the current generation, else the latest at all. The log is read now, not
// taken from the one held for the replay, which was read before this invocation's own spawns and
// before the children it resolved to finished. Called with the task's mu held.
func (d *Dispatcher) spawnedEntry(ctx context.Context, tenantID, taskID uuid.UUID, childKey string) (*repov2.DurableLogEntry, error) {
	log, err := d.repo.Views().ReadDurableLog(ctx, tenantID, taskID)

	if err != nil {
		return nil, fmt.Errorf("could not read the log of durable task %s: %w", taskID, err)
	}

	if found := spawnedUnder(log, childKey); found != nil {
		return found, nil
	}

	return nil, fmt.Errorf("the log of durable task %s holds no child spawned under key %q", taskID, childKey)
}

// spawnedUnder is the log's latest spawn under the child key, a current one before a superseded one.
func spawnedUnder(log map[int64]*repov2.DurableLogEntry, childKey string) *repov2.DurableLogEntry {
	var found *repov2.DurableLogEntry

	for _, e := range log {
		if e.Kind != repov2.DurableEntryKindRun || e.SpawnKey != childKey {
			continue
		}

		if found == nil || (found.Superseded && !e.Superseded) || (found.Superseded == e.Superseded && e.NodeID > found.NodeID) {
			found = e
		}
	}

	return found
}

// sendKnown sends the worker the results the log holds for entries a request resolved to, in the
// order they were satisfied in, unless the result is pending its turn already (a replayed entry,
// queued when the log was read, delivered by release). What it sends is the result of an entry
// resolved to again: a child key or index spawned under before, whose first result the worker has
// consumed. Called with the task's mu held.
func (d *Dispatcher) sendKnown(ctx context.Context, tenantID, taskID uuid.UUID, parent *inflightTask, entries []*repov2.DurableLogEntry) {
	entries = slices.SortedStableFunc(slices.Values(entries), func(a, b *repov2.DurableLogEntry) int { return cmp.Compare(a.SatisfiedSeq, b.SatisfiedSeq) })

	for _, e := range entries {
		if !e.Satisfied || parent.queued(e.NodeID) {
			continue
		}

		d.deliver(ctx, knownEntry(tenantID, taskID, parent.invocationCount, e))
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

		// the zero id is no group: a satisfied group's event names its group, and none is the
		// whole wait's
		if id == uuid.Nil {
			id = uuid.New()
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

// sendSatisfied tells the worker that a durable log entry is satisfied, once its node is handed
// (inflightTask.early). The entry's DURABLE_ENTRY_SATISFIED event is committed by the time this
// runs. Not to be called with the task's mu held.
func (d *Dispatcher) sendSatisfied(ctx context.Context, e *repov2.SatisfiedEntry) {
	t, ok := d.tasks.Load(e.TaskID)

	if !ok || t.tenantID != e.TenantID {
		// a task this process holds nothing for yet (reset, its assignment not here yet; its
		// stream moved here, its requests not come yet) is read, so that the completion waits
		// for its node like any other instead of reaching the worker ahead of the invocation
		var err error

		if t, err = d.taskInfo(ctx, e.TenantID, e.TaskID); err != nil {
			d.deliver(ctx, e)
			return
		}
	}

	t.mu.Lock()
	due := t.arrived(e)
	t.mu.Unlock()

	if len(due) == 0 {
		d.l.Debug().Str("task_id", e.TaskID.String()).Int64("node_id", e.NodeID).Int32("invocation", e.InvocationCount).Msg("v2 dispatcher: satisfied entry held for a node the invocation was not handed")
	}

	d.deliverAll(ctx, due)
}

// deliver sends a satisfied entry on the task's durable stream.
func (d *Dispatcher) deliver(ctx context.Context, e *repov2.SatisfiedEntry) {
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

	log, err := d.repo.Views().ReadDurableLog(ctx, tenantID, taskID)

	// the stream takes the task over only once the log was read: a failed read leaves the next
	// status to try again
	if err != nil {
		return err
	}

	d.durableByTask.Store(taskID, session)

	*registered = append(*registered, taskID)

	var known []*repov2.DurableLogEntry

	for _, node := range nodes {
		// a replayed result goes out in its recorded order (release), not here
		if e, ok := log[node]; ok && !parent.queued(node) {
			known = append(known, e)
		}
	}

	d.sendKnown(ctx, tenantID, taskID, parent, known)
	// the worker holds these nodes already: a completion that arrives for one of them, or came
	// early, is due
	d.deliverAll(ctx, parent.hand(nodes...))

	return nil
}
