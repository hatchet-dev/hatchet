package v2

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// ViewController projects what users and workers do onto the views. Every write is one transaction
// (write.go) that locks the rows it decides on, checks them, then appends the events through the
// EventLog and writes the view rows, each row's last_event_id and chunk_ranges with them; the
// events are published as the partition's wake-up once it has committed. The gRPC services depend
// on this interface only.
type ViewController interface {
	// CreateTasks appends USER_EVENT_RECEIVED for each event and TASK_CREATED for each task, in
	// one batch, and projects the views. A task names the event that triggered it, or none when a
	// trigger RPC created it (a standalone run, or a child of a task that is not durable). A task
	// whose version has an idempotency key expression claims its key first (one transaction with
	// the batch): a task whose key another run holds is not created and comes back as a collision
	// naming that run; the events and the other tasks are written. An expression that does not
	// evaluate over the task's input fails the call with ErrIdempotencyKeyExpression.
	CreateTasks(ctx context.Context, tenantID uuid.UUID, namespace string, events []*UserEvent, tasks []CreateTaskOpts) ([]IdempotencyCollision, error)

	// SpawnDurable appends DURABLE_ENTRY_CREATED on the parent for each child, registers the
	// parent's wait on it, and creates the children as CreateTasks does, in one batch. A child
	// whose idempotency key another run holds fails the spawn whole with an
	// *IdempotencyCollisionError: nothing is written (the parent's log has no entry for a child
	// that was not created).
	SpawnDurable(ctx context.Context, tenantID uuid.UUID, namespace string, parent DurableSpawn, tasks []CreateTaskOpts) error
	// SpawnDAGSteps creates steps the DAG operator triggers for the DAG run parent names, of its
	// version versionID, as the entries that follow its log's end, as SpawnDurable does, and returns
	// the tasks they run as: a step the run ran before it was replayed runs again under its own id.
	SpawnDAGSteps(ctx context.Context, tenantID uuid.UUID, namespace string, parent DurableSpawn, versionID uuid.UUID, steps []DAGStep) ([]uuid.UUID, error)

	// RegisterWait appends DURABLE_ENTRY_CREATED for a durable task's wait on sleeps and user events
	// at nodeID, the end of its log, and inserts the wait's conditions, in one batch. A request from
	// an invocation that is not the current one, or that does not extend the log at its end, returns
	// an error IsStaleInvocation accepts; nothing was written.
	RegisterWait(ctx context.Context, tenantID uuid.UUID, namespace string, parent DurableSpawn, nodeID int64, conditions []WaitCondition, at time.Time) error
	// RearmWait registers again, at nodeID, a wait a replaying invocation found unsatisfied in the
	// task's log, whose last node is latestNode; the log does not move.
	RearmWait(ctx context.Context, tenantID uuid.UUID, namespace string, parent DurableSpawn, nodeID, latestNode int64, conditions []WaitCondition, at time.Time) error
	// CreateMemo appends a memo entry at nodeID, the next node of the task's log; payload, when
	// the worker already has the value, satisfies it.
	CreateMemo(ctx context.Context, tenantID uuid.UUID, namespace string, parent DurableSpawn, nodeID int64, key, payload []byte) error
	// CompleteMemo records the value the worker computed for a memo entry of its current invocation.
	CompleteMemo(ctx context.Context, tenantID uuid.UUID, namespace string, taskID uuid.UUID, invocation int32, nodeID int64, payload []byte) error
	// ReadDurableLog reads a durable task's log, by node, for a replaying invocation.
	ReadDurableLog(ctx context.Context, tenantID, taskID uuid.UUID) (map[int64]*DurableLogEntry, error)
	// EvictTask records that a durable task's worker gave its invocation up while the task waits;
	// RestoreTask queues an evicted task again. Both report whether the task was in the state for it.
	EvictTask(ctx context.Context, tenantID, taskID uuid.UUID, invocation int32, reason string) (bool, error)
	RestoreTask(ctx context.Context, tenantID, taskID uuid.UUID) (bool, error)

	// StartTask appends TASK_STARTED, unless the task has one already. attempt, when the worker
	// named one, must be the task's current attempt. A report the task's state refuses (already
	// final, not assigned to a worker, another attempt) returns an error IsTaskNotActive accepts;
	// nothing was written.
	StartTask(ctx context.Context, tenantID uuid.UUID, namespace string, taskID uuid.UUID, attempt *int32) error

	// FinalizeTask appends the final lifecycle event, moves the task to the finalized view and
	// satisfies the durable log entry waiting on it (DURABLE_ENTRY_SATISFIED on the waiter's
	// topic, in the same batch). It returns the satisfied entry when the caller delivers it. A
	// report the task's state refuses returns an error IsTaskNotActive accepts; nothing was written.
	FinalizeTask(ctx context.Context, tenantID uuid.UUID, namespace string, opts FinalizeTaskOpts) (*SatisfiedEntry, error)
	// FailTask ends a worker's failed attempt (attempt): queued again on the next attempt while
	// the task has a retry left and the worker did not rule one out, else finalized as FAILED.
	FailTask(ctx context.Context, tenantID uuid.UUID, namespace string, opts FinalizeTaskOpts, attempt int32, retryable bool) (*SatisfiedEntry, bool, error)
	// RefreshTimeout moves the running attempt's execution deadline on by increment and returns
	// the new one; ErrNoTimeout when the attempt has none.
	RefreshTimeout(ctx context.Context, tenantID uuid.UUID, namespace string, taskID uuid.UUID, attempt int32, increment time.Duration) (time.Time, error)
	// PutStream publishes a chunk a live task put on its run's stream to the run's subscribers.
	PutStream(ctx context.Context, tenantID, taskID uuid.UUID, index *int64, createdAt time.Time, payload []byte) error

	// GetTaskInfo reads what routes a worker's event for a task this process did not deliver, and
	// what a child spawned through the trigger RPCs takes from its parent. A task of another tenant
	// is not found.
	GetTaskInfo(ctx context.Context, tenantID, taskID uuid.UUID) (*TaskInfo, error)

	// FindChild reads the child a parent spawned under spawnKey (SpawnKey), from the spawn key its
	// creation claimed, in namespace (the parent's; empty resolves it from the parent's own row):
	// the trigger RPCs return it instead of spawning again.
	FindChild(ctx context.Context, tenantID, parentID uuid.UUID, spawnKey, namespace string) (uuid.UUID, bool, error)

	// ReadInput reads a task's input from the log, for an assignment whose message did not carry
	// it: the TASK_CREATED event by primary key, (tenant_namespace_id, task id, created_event_id), in the
	// chunk the message names.
	ReadInput(ctx context.Context, msg *DispatchMessage) ([]byte, error)

	// ReadSatisfiedEntries reads, in one round trip, the output of each task that satisfied an
	// entry this process has to deliver. The entries' events are already in the log.
	ReadSatisfiedEntries(ctx context.Context, msgs []*DispatchMessage) ([]*SatisfiedEntry, error)

	// LookupRuns reads the runs of the tenant among ids, live or finalized, in one round trip: what a
	// run subscription needs to find a run's partition and to answer for a run that is already
	// final, and what GetRunDetails reports. An id that is no run of the tenant is absent.
	LookupRuns(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]*RunLookup, error)

	// ReadEvent reads one event by primary key, (tenant_namespace_id, topic_id, id), in the first of
	// chunkIDs that has it, and returns its header and its body.
	ReadEvent(ctx context.Context, tenantNamespaceID int64, chunkIDs []int64, topicID uuid.UUID, eventID int64) ([]byte, []byte, error)
	// ReadRunInput reads the input a run was created with.
	ReadRunInput(ctx context.Context, tenantID, runID uuid.UUID) ([]byte, error)
	// ListTaskEvents reads a task's history from its topic, oldest first.
	ListTaskEvents(ctx context.Context, tenantID, taskID uuid.UUID) ([]*TaskEvent, error)

	// GetRunDetails reads a run, live or finalized, and its tasks: a DAG run's steps, or the run
	// itself. A run that does not exist is (nil, nil).
	GetRunDetails(ctx context.Context, runID uuid.UUID) (*RunDetails, error)
	// ListRuns is the API's run list.
	ListRuns(ctx context.Context, tenantID uuid.UUID, opts ListRunsOpts) ([]*RunTask, error)
	// ListWorkflows is the API's workflow list: the latest version of each DAG and standalone task.
	ListWorkflows(ctx context.Context, tenantID uuid.UUID, name *string, limit, offset int64) ([]*sqlcv2.ListLatestTaskVersionsRow, error)

	// CancelRuns cancels the tenant's live runs among ids, and returns those it cancelled.
	CancelRuns(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error)
	// ReplayRuns runs the tenant's finalized runs among ids again under their own ids, and returns
	// those it replayed.
	ReplayRuns(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error)
	// ResetDurableTask runs a durable task again from a node of its log, and returns the branch the
	// new run is on.
	ResetDurableTask(ctx context.Context, tenantID, taskID uuid.UUID, reset DurableReset) (int64, error)

	// PublishStream appends a producer's next messages to a durable stream, once each.
	PublishStream(ctx context.Context, tenantID uuid.UUID, pub StreamPublish) error
	GetStream(ctx context.Context, tenantID uuid.UUID, addr StreamAddress) (*StreamState, error)
	ReadStream(ctx context.Context, tenantID uuid.UUID, st *StreamState, after StreamCursor, limit int) ([]StreamEntry, error)
	ResetStream(ctx context.Context, tenantID uuid.UUID, addr StreamAddress, at *StreamCursor) error

	// RegisterWorker appends WORKER_REGISTERED and creates the worker with its actions, slots
	// and labels.
	RegisterWorker(ctx context.Context, tenantID uuid.UUID, namespace string, opts CreateWorkerOpts) (uuid.UUID, error)
	// ImportWorker is the cutover's copy of a live v1 worker under its v1 id: the row, down and
	// without a process, with its actions, slots and labels, and WORKER_REGISTERED on a topic
	// minted here, which it returns. ErrWorkerExists when the id has a row.
	ImportWorker(ctx context.Context, tenantID uuid.UUID, namespace string, opts ImportWorkerOpts) (uuid.UUID, error)
	GetWorker(ctx context.Context, tenantID, workerID uuid.UUID) (*Worker, error)
	// ListWorkers is the API's worker list: every worker of the tenant, or those of ids.
	ListWorkers(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]*sqlcv2.ListTenantWorkersRow, error)
	// FindWorker reads a worker the caller knows by id alone: nil when no v2 worker has it.
	FindWorker(ctx context.Context, workerID uuid.UUID) (*sqlcv2.ListTenantWorkersRow, uuid.UUID, error)

	// ListenerConnected appends WORKER_UP: the process holds the worker's action stream.
	ListenerConnected(ctx context.Context, tenantID uuid.UUID, namespace string, workerID, processID uuid.UUID) error
	// DurableListenerConnected appends WORKER_UP: the process holds the worker's durable task stream.
	DurableListenerConnected(ctx context.Context, tenantID uuid.UUID, namespace string, workerID, processID uuid.UUID) error
	// ListenerDisconnected appends WORKER_DOWN, unless the worker's stream has since moved to
	// another process.
	ListenerDisconnected(ctx context.Context, tenantID uuid.UUID, namespace string, workerID, processID uuid.UUID, reason WorkerDownReason) error
	// Heartbeat appends WORKER_HEARTBEAT, on whichever process receives it; never coalesced.
	Heartbeat(ctx context.Context, tenantID uuid.UUID, namespace string, workerID uuid.UUID) error
	// UpsertWorkerLabels appends WORKER_LABELS_PUT and rewrites the worker's labels.
	UpsertWorkerLabels(ctx context.Context, tenantID uuid.UUID, namespace string, workerID uuid.UUID, labels []WorkerLabel) error
	// PutWorkerActions changes an operator worker's actions and appends WORKER_ACTIONS_PUT; it
	// reports how many it added and removed. A change past maxActions across the worker's operator
	// returns an *ActionBudgetError; negative is no bound.
	PutWorkerActions(ctx context.Context, tenantID uuid.UUID, namespace string, workerID uuid.UUID, add, remove []string, maxActions int64) (int, int, error)
	// PauseWorker stops the scheduler assigning to a worker, or lets it assign again.
	PauseWorker(ctx context.Context, tenantID uuid.UUID, namespace string, workerID uuid.UUID, paused bool) error
	// PauseTaskVersions pauses or resumes a definition: its tasks stay queued while it is paused.
	PauseTaskVersions(ctx context.Context, tenantID uuid.UUID, namespace, name string, opts PauseTaskVersionOpts) error

	// PutRateLimit appends RATE_LIMIT_PUT and sets the key's limit and window.
	PutRateLimit(ctx context.Context, tenantID uuid.UUID, namespace, key string, limit int32, window time.Duration) error
	// PauseRateLimit appends RATE_LIMIT_PAUSED and returns the time the key is paused until. A key
	// that does not exist returns ErrRateLimitNotFound.
	PauseRateLimit(ctx context.Context, tenantID uuid.UUID, namespace, key string, until time.Time) (time.Time, error)
}

// viewController is the Postgres implementation: the prototype's ingest (tasks, ingest.go) and
// worker (worker.go) repositories behind one interface.
type viewController struct {
	*sharedRepository
	log        EventLog
	partitions *PartitionCache
	// pubsub carries the pushes of what is not on the log: a cancel to its worker, stream chunks
	pubsub msgqueue.PubSub
	// wakes is nil when there is no pub/sub to publish on (tools)
	wakes *wakeQueue
	// reports batches the workers' start and final reports
	reports *reportBatcher
}

func newViewController(shared *sharedRepository, log EventLog, partitions *PartitionCache, pubsub msgqueue.PubSub) *viewController {
	r := &viewController{sharedRepository: shared, log: log, partitions: partitions, pubsub: pubsub}
	r.reports = newReportBatcher(r)

	if pubsub != nil {
		r.wakes = &wakeQueue{pubsub: pubsub, l: shared.l}
	}

	return r
}
