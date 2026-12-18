// Package v2 is the gRPC layer of the v2 engine: worker registration and streams, worker events,
// durable task sessions, and the subscriber of this process's dispatch subject. An engine
// configured for v2 (SERVER_V2_ENGINE) registers DispatcherV2 and DispatcherServiceV2
// (internal/services/dispatcher/dispatcher_v2.go), whose methods call into this package.
//
// It is the ingestion layer in the v2 split of responsibilities: everything a user or a worker
// causes is written to the event log from here, directly, through pkg/repository/v2's
// ViewController. The scheduler's assignments arrive as pushes on the process's dispatch subject,
// already written (TASK_ASSIGNED is the scheduler's event) and carrying what the worker needs;
// this package delivers them to the worker's stream and keeps nothing: if the process dies first,
// the scheduler's acknowledgement timeout requeues the task.
package v2

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/internal/services/dispatcher/contracts"
	"github.com/hatchet-dev/hatchet/internal/syncx"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

const (
	processHeartbeatInterval = 2 * time.Second
	processTTL               = 3 * processHeartbeatInterval
	partitionRefreshInterval = time.Second
)

// inflightTask is what this process remembers about a task it sent to a worker, so that the
// worker's events and durable requests for it need no read.
type inflightTask struct {
	// the tenant the task belongs to: an entry is only ever handed to that tenant's requests
	tenantID  uuid.UUID
	namespace string
	// taskName is the task's name as the SDKs know it (repov2.TaskName): the key its output is
	// stored under
	taskName  string
	isDurable bool
	// attempt is the assignment this entry is for; a report from another attempt is not applied
	// to it
	attempt int32
	// trace context of the task, so the worker's events for it join its trace
	trace map[string]string
	// the durable log entry waiting on the task, satisfied when the task is finalized
	waiter *repov2.Waiter
	// acked is set once something the worker said about this assignment has been written, which
	// is what the scheduler's acknowledgement timeout looks for
	acked atomic.Bool

	// durable log position, advanced by the worker's requests on the durable task stream
	mu              sync.Mutex
	invocationCount int32
	nextNodeID      int64
	// replays: an earlier invocation wrote to the task's log, so this one has to replay it. Its
	// requests resolve against log, read on the first of them, in node order over replayOrder
	// (the current generation's log: the entries that are not superseded): replayAt is the next
	// one to resolve, and nextNodeID the log's last node until the replay reaches its end.
	replays     bool
	log         map[int64]*repov2.DurableLogEntry
	replayOrder []int64
	replayAt    int
	// spawned are the child keys this invocation has spawned under: a spawn that names one of
	// them again resolves to that spawn's entry. indexed are the child indices spawned under, by
	// this invocation or in the log: a spawn naming one again resolves to that spawn's entry, or
	// is a non-determinism when it asks for something else (v1's child index)
	spawned map[string]bool
	indexed map[int32]bool
	// inherited: the log held entries when the task came to this process, which an earlier
	// invocation or a replay wrote
	inherited bool
	// handed are the nodes the current invocation has been handed: every ack this process sent
	// it, and the entries it wrote before the task came to this process (loadLog). pending are
	// the results the log held for the entries it replays, in the order they were satisfied in
	// (their DURABLE_ENTRY_SATISFIED event): one is delivered once its node is handed and every
	// result before it is delivered (release), as v1's deliverOrdered released by satisfied
	// order, since the SDK resumes its coroutines in the order completions arrive and a replay
	// has to resume them in the order the first run did. early are the completions routed here
	// live for nodes not handed yet, by node: delivered when the node is, in arrival order; one
	// for a node the invocation never asks for (a node a reset superseded, whose child finished
	// late) is never delivered and blocks nothing, as v1 delivers only what the invocation
	// registered
	handed   map[int64]bool
	pending  []*pendingDelivery
	early    map[int64]*pendingDelivery
	arrivals int64

	// start is the worker's start report while it is held back (see startLinger)
	startMu sync.Mutex
	start   *heldStart
}

// heldStart is a start report that has not been written yet. Exactly one of its own handler (when
// the linger runs out) and the worker's next request for the task (its final report or a durable
// request, when that arrives first) claims it and writes TASK_STARTED. A handler whose report was
// claimed waits for done, and writes the report itself when err says the claiming request failed.
type heldStart struct {
	at      time.Time
	attempt *int32
	claimed chan struct{}
	done    chan struct{}
	err     error
}

// claimStart hands the held start report to the caller, if there is one nobody has claimed.
func (t *inflightTask) claimStart(h *heldStart) *heldStart {
	t.startMu.Lock()
	defer t.startMu.Unlock()

	if t.start == nil || (h != nil && t.start != h) {
		return nil
	}

	h = t.start
	t.start = nil

	close(h.claimed)

	return h
}

// DefaultStartLinger is how long a start report waits for the task's final report.
const DefaultStartLinger = 2 * time.Millisecond

type Dispatcher struct {
	repo      repov2.Repository
	pubsub    msgqueue.PubSub
	l         *zerolog.Logger
	processID uuid.UUID

	// registered is set once the process row exists; only then is there anything to clean up
	registered atomic.Bool

	// startLinger is how long a worker's start report is held back before it is written. A
	// short task's final report arrives within microseconds of its start report, and the two
	// write to the same row: written separately, the final report waits for the start report's
	// row lock and commit. Held back for this long, the start report is written by the final
	// report's batch instead (one lock, one commit, both events). The start report's RPC stays
	// open while it is held, so nothing is acknowledged before it is durable. Zero disables it.
	startLinger time.Duration

	// version is the engine version GetVersion reports, the same as the v1 dispatcher's
	version string

	workers syncx.Map[uuid.UUID, *subscribedWorker]
	// workerMu serializes a worker's stream coming up and the previous stream's close, so that
	// the close of a replaced stream never records the replacement as down
	workerMu syncx.Map[uuid.UUID, *sync.Mutex]
	tasks    syncx.Map[uuid.UUID, *inflightTask]

	// durable task streams, by the tasks seen on them
	durableByTask syncx.Map[uuid.UUID, *durableSession]

	// runs serves the run subscriptions off the partition wake-ups
	runs *runWatcher
}

// New builds the dispatcher. pubsub carries the scheduler's pushes to this process; nil means
// no assignment can reach it.
func New(repo repov2.Repository, pubsub msgqueue.PubSub, l *zerolog.Logger) *Dispatcher {
	d := &Dispatcher{repo: repo, pubsub: pubsub, l: l, processID: uuid.New(), startLinger: DefaultStartLinger}
	d.runs = newRunWatcher(d)

	return d
}

// SetStartLinger overrides how long start reports are held back; zero writes them at once.
func (d *Dispatcher) SetStartLinger(linger time.Duration) {
	d.startLinger = linger
}

// SetVersion sets the engine version GetVersion reports.
func (d *Dispatcher) SetVersion(version string) {
	d.version = version
}

// Start heartbeats the process row, follows partition placement and subscribes to the process's
// dispatch subject until ctx ends. While no tenant is on v2 the ticks do nothing and nothing is
// subscribed: a v1-only deployment writes no v2 row and reads no v2 table.
func (d *Dispatcher) Start(ctx context.Context) (func() error, error) {
	ctx, cancel := context.WithCancel(ctx)

	var wg sync.WaitGroup

	wg.Add(3)

	go func() {
		defer wg.Done()
		d.repo.Partitions().Run(ctx, partitionRefreshInterval)
	}()

	go func() {
		defer wg.Done()

		ticker := time.NewTicker(processHeartbeatInterval)
		defer ticker.Stop()

		for {
			if d.repo.Tenants().Any(ctx) {
				d.heartbeat(ctx)
			}

			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	go func() {
		defer wg.Done()

		if d.pubsub == nil {
			d.l.Warn().Msg("v2 dispatcher: no pub/sub, assignments cannot reach this process")
			return
		}

		for !d.repo.Tenants().Any(ctx) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(processHeartbeatInterval):
			}
		}

		unsubscribe, err := d.pubsub.Sub(msgqueue.V2DispatchTopic(d.processID), func(msg *msgqueue.Message) error {
			return d.handleDispatch(ctx, msg)
		})

		if err != nil {
			d.l.Error().Err(err).Msg("v2 dispatcher: could not subscribe to the dispatch subject")
			return
		}

		<-ctx.Done()

		if err := unsubscribe(); err != nil {
			d.l.Error().Err(err).Msg("v2 dispatcher: could not unsubscribe from the dispatch subject")
		}
	}()

	return func() error {
		cancel()
		wg.Wait()

		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()

		// a process that never registered (no v2 tenant) has no row to delete
		if !d.registered.Load() {
			return nil
		}

		return d.repo.Scheduler().DeleteProcess(cleanupCtx, d.processID)
	}, nil
}

func (d *Dispatcher) heartbeat(ctx context.Context) {
	if err := d.repo.Scheduler().HeartbeatProcess(ctx, d.processID, repov2.ProcessKindDispatcher, processTTL); err != nil {
		if ctx.Err() == nil {
			d.l.Error().Err(err).Msg("v2 dispatcher: heartbeat failed")
		}

		return
	}

	d.registered.Store(true)
}

// handleDispatch is one push on the dispatch subject. Nothing is written: an assignment is already
// in the log and its message carries the task, so it goes straight to the worker; a satisfied entry
// routed here is already in the log too, and the pass reads what to send; a worker the scheduler
// downed has its stream closed.
func (d *Dispatcher) handleDispatch(ctx context.Context, msg *msgqueue.Message) error {
	ctx, span := telemetry.NewSpan(ctx, "v2-dispatch")
	defer span.End()

	var satisfied []*repov2.DispatchMessage

	assignments := 0

	for _, payload := range unpackDispatch(msg.Payloads) {
		dm := &repov2.DispatchMessage{}

		if err := json.Unmarshal(payload, dm); err != nil {
			d.l.Error().Err(err).Msg("v2 dispatcher: dropping undecodable dispatch message")
			continue
		}

		switch dm.Kind {
		case repov2.DispatchMessageAssign:
			assignments++
			d.sendAssigned(ctx, dm)
		case repov2.DispatchMessageEntrySatisfied:
			satisfied = append(satisfied, dm)
		case repov2.DispatchMessageWorkerDown:
			// the scheduler downed the worker (no heartbeat): its stream ends, and the SDK
			// reconnects when it can. A stream that came up after the verdict is not the one it
			// is about.
			if w, ok := d.workers.Load(dm.WorkerID); ok && w.tenantID == dm.TenantID && (dm.At == nil || w.since.Before(*dm.At)) {
				w.cancel()
			}
		case repov2.DispatchMessageCancel:
			d.sendCancel(dm)
		}
	}

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "v2.assignments", Value: assignments},
		telemetry.AttributeKV{Key: "v2.satisfied_entries", Value: len(satisfied)},
	)

	if len(satisfied) == 0 {
		return nil
	}

	entries, err := d.repo.Views().ReadSatisfiedEntries(ctx, satisfied)

	if err != nil {
		return err
	}

	for _, e := range entries {
		d.sendSatisfied(ctx, e)
	}

	return nil
}

// unpackDispatch is the messages of a push's payloads in order: a payload is one message, or a
// JSON array of several (the scheduler packs a pass's messages into few payloads).
func unpackDispatch(payloads [][]byte) [][]byte {
	out := make([][]byte, 0, len(payloads))

	for _, payload := range payloads {
		if len(payload) == 0 || payload[0] != '[' {
			out = append(out, payload)
			continue
		}

		var many []json.RawMessage

		if err := json.Unmarshal(payload, &many); err != nil {
			// not an array after all: left to the message decoder to report
			out = append(out, payload)
			continue
		}

		for _, m := range many {
			out = append(out, m)
		}
	}

	return out
}

// sendCancel tells the worker running a task the scheduler cancelled to stop it. Its final event
// is written already: whatever the worker reports on the task afterwards is refused.
func (d *Dispatcher) sendCancel(msg *repov2.DispatchMessage) {
	d.tasks.Delete(msg.TaskID)

	w, ok := d.workers.Load(msg.WorkerID)

	if !ok || w.tenantID != msg.TenantID {
		return
	}

	taskID := msg.TaskID.String()

	action := &contracts.AssignedAction{
		TenantId:          msg.TenantID.String(),
		JobRunId:          taskID,
		TaskRunExternalId: taskID,
		ActionType:        contracts.ActionType_CANCEL_STEP_RUN,
		RetryCount:        msg.Attempt,
	}

	if err := w.send(action); err != nil {
		d.l.Error().Err(err).Str("task_id", taskID).Msg("v2 dispatcher: could not send cancel to worker")
	}
}

// sendAssigned sends an assigned task to its worker.
func (d *Dispatcher) sendAssigned(ctx context.Context, msg *repov2.DispatchMessage) {
	ctx, span := telemetry.NewSpanWithCarrier(ctx, "v2-send-to-worker", msg.Trace)
	defer span.End()

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "tenant.id", Value: msg.TenantID},
		telemetry.AttributeKV{Key: "task.id", Value: msg.TaskID},
		telemetry.AttributeKV{Key: "worker.id", Value: msg.WorkerID},
		telemetry.AttributeKV{Key: "v2.attempt", Value: msg.Attempt},
	)

	if msg.Task == nil {
		// the task's row was gone when the scheduler wrote the message: finalized already
		return
	}

	w, ok := d.workers.Load(msg.WorkerID)

	if !ok || w.tenantID != msg.TenantID {
		// The worker's stream left this process after the scheduler decided. Nothing reports on
		// the assignment, so the scheduler's acknowledgement timeout requeues it.
		d.l.Warn().Str("task_id", msg.TaskID.String()).Str("worker_id", msg.WorkerID.String()).Msg("v2 dispatcher: worker has no stream on this process")
		return
	}

	var input []byte

	if msg.Input != nil {
		decoded, err := base64.StdEncoding.DecodeString(*msg.Input)

		if err != nil {
			d.l.Error().Err(err).Str("task_id", msg.TaskID.String()).Msg("v2 dispatcher: undecodable input in assignment")
			return
		}

		input = decoded
	} else {
		// too large to ride in the message: one read from the log
		read, err := d.repo.Views().ReadInput(ctx, msg)

		if err != nil {
			d.l.Error().Err(err).Str("task_id", msg.TaskID.String()).Msg("v2 dispatcher: could not read task input")
			return
		}

		input = read
	}

	t := &inflightTask{
		tenantID:  msg.TenantID,
		namespace: msg.Namespace,
		taskName:  repov2.TaskName(msg.Task.DisplayName, msg.Task.ActionID),
		isDurable: msg.IsDurable,
		attempt:   msg.Attempt,
		trace:     msg.Trace,
		waiter:    msg.Waiter,
	}

	if msg.InvocationCount != nil {
		t.invocationCount = *msg.InvocationCount
	}

	if msg.LatestNodeID != nil {
		t.nextNodeID = *msg.LatestNodeID
		t.replays = *msg.LatestNodeID > 0
		t.inherited = t.replays
	}

	d.tasks.Store(msg.TaskID, t)

	if err := w.send(buildAssignedAction(msg, input)); err != nil {
		d.l.Error().Err(err).Str("task_id", msg.TaskID.String()).Msg("v2 dispatcher: could not send task to worker")
		d.tasks.CompareAndDelete(msg.TaskID, t)
	}
}

// buildAssignedAction needs nothing but the assignment message.
func buildAssignedAction(msg *repov2.DispatchMessage, input []byte) *contracts.AssignedAction {
	row := msg.Task
	taskID := row.ID.String()
	versionID := row.TaskVersionID.String()

	if len(input) == 0 {
		input = []byte("{}")
	}

	dagStep := msg.Waiter != nil && msg.Waiter.DAG

	// the envelope SDKs expect around a task's input; a DAG step's input is written as one, with
	// its parents' outputs
	payload := input

	if !dagStep {
		payload = make([]byte, 0, len(input)+48)
		payload = append(payload, `{"input":`...)
		payload = append(payload, input...)
		payload = append(payload, `,"parents":{},"triggers":{}}`...)
	}

	action := &contracts.AssignedAction{
		TenantId:          msg.TenantID.String(),
		WorkflowRunId:     row.RootTaskID.String(),
		JobId:             versionID,
		JobName:           row.DisplayName,
		JobRunId:          taskID,
		TaskId:            versionID,
		TaskRunExternalId: taskID,
		ActionId:          row.ActionID,
		ActionType:        contracts.ActionType_START_STEP_RUN,
		ActionPayload:     string(payload),
		TaskName:          row.DisplayName,
		// the attempt: the worker's reports carry it back, and one from an attempt that has since
		// been requeued is refused
		RetryCount:        msg.Attempt,
		Priority:          row.Priority,
		WorkflowId:        &versionID,
		WorkflowVersionId: &versionID,
	}

	if msg.IsDurable && msg.InvocationCount != nil {
		count := *msg.InvocationCount
		action.DurableTaskInvocationCount = &count
	}

	// a task's id is a UUIDv7, minted when it was created
	if row.ID.Version() == 7 {
		sec, nsec := row.ID.Time().UnixTime()
		action.TaskInsertedAt = timestamppb.New(time.Unix(sec, nsec))
	}

	// a row without metadata rides in the message as JSON null; the SDKs take an unset field as
	// none and a literal null as a bad value
	if len(row.AdditionalMetadata) > 0 && string(row.AdditionalMetadata) != "null" {
		meta := string(row.AdditionalMetadata)
		action.AdditionalMetadata = &meta
	}

	if row.ParentTaskID != nil && !dagStep {
		parent := row.ParentTaskID.String()
		action.ParentWorkflowRunId = &parent
	}

	if row.ChildIndex != nil {
		action.ChildWorkflowIndex = row.ChildIndex
	}

	if row.ChildKey != nil {
		action.ChildWorkflowKey = row.ChildKey
	}

	if row.TriggeringEventID != nil {
		eventID := row.TriggeringEventID.String()
		action.TriggeringEventExternalId = &eventID
	}

	return action
}
