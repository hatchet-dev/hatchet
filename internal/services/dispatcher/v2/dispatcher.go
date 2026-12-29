// Package v2 is the gRPC layer of the v2 engine: worker registration and streams, worker events,
// durable task sessions, and the subscriber of this process's dispatch subject. It serves the
// workers of tenants with a v2_tenant row; the v1 dispatcher branches to it (see the split
// statements in internal/services/dispatcher/server.go) and v1 tenants never reach this package.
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
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/internal/services/dispatcher/contracts"
	"github.com/hatchet-dev/hatchet/internal/syncx"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

const (
	processHeartbeatInterval = 2 * time.Second
	processTTL               = 3 * processHeartbeatInterval
	partitionRefreshInterval = time.Second
	sweepInterval            = time.Minute
	// inflightTTL is how long a task nothing has named stays in the process's memory. It only
	// decides who pays a read: a task that is still running is read again when its worker speaks.
	inflightTTL = 15 * time.Minute
)

// inflightTask is what this process remembers about a task it sent to a worker, so that the
// worker's events and durable requests for it need no read.
type inflightTask struct {
	// the tenant the task belongs to: an entry is only ever handed to that tenant's requests
	tenantID  uuid.UUID
	namespace string
	// workerID is the worker this process sent the task to; unset when another process did
	workerID uuid.UUID
	// taskName is the task's name as the SDKs know it (repov2.TaskName): the key its output is
	// stored under
	taskName  string
	isDurable bool
	// what the task's children inherit from it (repov2.InheritParentMetadata)
	rootTaskID uuid.UUID
	metadata   []byte
	// dagRun: the task is a DAG run, whose operator replays its log by other means (operator.go)
	dagRun bool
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
	// used is when a message or a request last named the task, in unix nanoseconds (see sweep)
	used atomic.Int64

	// durable log position, advanced by the worker's requests on the durable task stream
	mu              sync.Mutex
	invocationCount int32
	nextNodeID      int64
	// replays: an earlier invocation wrote to the task's log, so this one has to replay it. Its
	// requests resolve against log, read on the first of them, in node order: replayed is the
	// last node resolved, and nextNodeID the log's last node until the replay reaches it.
	replays  bool
	log      map[int64]*repov2.DurableLogEntry
	replayed int64
	// unreleased are the satisfied entries whose results the replay has yet to release, in the
	// order they were satisfied (releaseInOrder); held their nodes, which nothing else sends
	unreleased     []*repov2.DurableLogEntry
	unreleasedNode map[int64]bool
	// live completions go out in their satisfied order (deliverInOrder) once ordersKnown, which
	// the assignment tells: sentOrder is the last one sent, held the ones that came early, and
	// gapWait whether a wait for the ones missing before them is on
	ordersKnown bool
	sentOrder   int64
	held        map[int64]*repov2.SatisfiedEntry
	gapWait     bool
	// spawned are the spawn keys (durableSpawnKey) this invocation has spawned under: a spawn that
	// names one of them again resolves to that spawn's entry
	spawned map[string]bool
	// inherited: the log held entries when the task came to this process, which an earlier
	// invocation or a replay wrote
	inherited bool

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
	process   *repov2.ProcessRegistration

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
	// tasks is a cache of the active tasks this process heard of. The end of a task often does not
	// pass through here (its worker reports to another process, or the scheduler assigns it again
	// elsewhere), so entries also expire (sweep).
	tasks syncx.Map[uuid.UUID, *inflightTask]

	// durable task streams, by the tasks seen on them
	durableByTask syncx.Map[uuid.UUID, *durableSession]

	// runs serves the run subscriptions off the partition wake-ups
	runs *runWatcher
}

// New builds the dispatcher. pubsub carries the scheduler's pushes to this process; nil means
// no assignment can reach it.
func New(repo repov2.Repository, pubsub msgqueue.PubSub, l *zerolog.Logger) *Dispatcher {
	d := &Dispatcher{repo: repo, pubsub: pubsub, l: l, processID: uuid.New(), startLinger: DefaultStartLinger}
	d.process = repov2.NewProcessRegistration(repo.Processes(), d.processID, repov2.ProcessKindDispatcher)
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
// dispatch subject until the returned function is called, not until the engine is interrupted: the
// process still serves its workers while it shuts down. While no tenant is on v2 the loops do
// nothing and nothing is subscribed: a v1-only deployment writes no v2 row and reads no v2 table.
func (d *Dispatcher) Start() (func() error, error) {
	ctx, cancel := context.WithCancel(context.Background())

	var wg sync.WaitGroup

	wg.Go(func() {
		d.repo.Partitions().Run(ctx, partitionRefreshInterval)
	})

	wg.Go(func() {
		repov2.TickIfAnyTenant(ctx, d.repo.Tenants(), processHeartbeatInterval, d.heartbeat)
	})

	wg.Go(func() {
		if d.pubsub == nil {
			d.l.Warn().Msg("v2 dispatcher: no pub/sub, assignments cannot reach this process")
			return
		}

		for !d.repo.Tenants().Any() {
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
	})

	wg.Go(func() {
		ticker := time.NewTicker(sweepInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				d.sweep(now)
			}
		}
	})

	return func() error {
		cancel()
		wg.Wait()

		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()

		return errors.Join(d.runs.close(), d.process.Delete(cleanupCtx))
	}, nil
}

func (d *Dispatcher) heartbeat(ctx context.Context) {
	if err := d.process.Heartbeat(ctx, processTTL); err != nil && ctx.Err() == nil {
		d.l.Error().Err(err).Msg("v2 dispatcher: heartbeat failed")
	}
}

// sweep forgets the tasks nothing has named for inflightTTL. A durable task that has to replay its
// log is kept while its worker's stream is here: that it replays is known from its assignment only.
func (d *Dispatcher) sweep(now time.Time) {
	d.tasks.Range(func(taskID uuid.UUID, t *inflightTask) bool {
		if now.UnixNano()-t.used.Load() < int64(inflightTTL) {
			return true
		}

		// a request on the task holds the lock while it is served
		if !t.mu.TryLock() {
			return true
		}

		replays := t.replays
		t.mu.Unlock()

		if _, connected := d.workers.Load(t.workerID); replays && connected {
			return true
		}

		d.tasks.CompareAndDelete(taskID, t)

		return true
	})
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

	var dms []*repov2.DispatchMessage

	for _, payload := range msg.Payloads {
		got, err := repov2.DecodeDispatchPayload(payload)

		if err != nil {
			d.l.Error().Err(err).Msg("v2 dispatcher: dropping undecodable dispatch message")
			continue
		}

		dms = append(dms, got...)
	}

	for _, dm := range dms {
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
		d.deliverInOrder(ctx, e)
	}

	return nil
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
		tenantID:   msg.TenantID,
		workerID:   msg.WorkerID,
		namespace:  msg.Namespace,
		taskName:   repov2.TaskName(msg.Task.DisplayName, msg.Task.ActionID),
		isDurable:  msg.IsDurable,
		dagRun:     repository.IsDAGOrchestratorActionId(msg.Task.ActionID),
		rootTaskID: msg.Task.RootTaskID,
		metadata:   msg.Task.AdditionalMetadata,
		attempt:    msg.Attempt,
		trace:      msg.Trace,
		waiter:     msg.Waiter,
	}

	t.used.Store(time.Now().UnixNano())

	if msg.InvocationCount != nil {
		t.invocationCount = *msg.InvocationCount
	}

	if msg.LatestNodeID != nil {
		t.nextNodeID = *msg.LatestNodeID
		t.replays = *msg.LatestNodeID > 0
		t.inherited = t.replays
	}

	if msg.LatestSatisfiedOrder != nil {
		t.ordersKnown, t.sentOrder = true, *msg.LatestSatisfiedOrder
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
