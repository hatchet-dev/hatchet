package v2

import (
	"context"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
)

// ViewController projects what users and workers do onto the views. Every write is a pipelined
// batch that appends the events through the EventLog and writes the view rows, each row's
// last_event_id and chunk_ranges with them, then publishes the batch's events as the partition's
// wake-up once it has committed. Creating tasks is one batch in one implicit transaction. A
// command on existing tasks (start, finalize, spawn) is decided by a pure function (decide.go) on
// rows it locks and reads first, in an explicit transaction (commandTx); worker writes also run
// inside one explicit transaction that first locks the worker's row. The gRPC services depend on
// this interface only.
type ViewController interface {
	// CreateTasks appends USER_EVENT_RECEIVED for each event and TASK_CREATED for each task, in
	// one batch, and projects the views. A task names the event that triggered it, or none when a
	// trigger RPC created it (a standalone run, or a child of a task that is not durable).
	CreateTasks(ctx context.Context, tenantID uuid.UUID, namespace string, events []*UserEvent, tasks []CreateTaskOpts) error

	// SpawnDurable appends DURABLE_ENTRY_CREATED on the parent for each child, registers the
	// parent's wait on it, and creates the children as CreateTasks does, in one transaction. A
	// parent that is final returns an error IsTaskNotActive accepts, and a superseded invocation or a
	// log that moved past the first child's node one IsStaleInvocation accepts; nothing was written.
	SpawnDurable(ctx context.Context, tenantID uuid.UUID, namespace string, parent DurableSpawn, tasks []CreateTaskOpts) error

	// StartTask appends TASK_STARTED. attempt, when the worker named one, must be the task's
	// current attempt. A report the task's state refuses (already final, another attempt) returns
	// an error IsTaskNotActive accepts; nothing was written.
	StartTask(ctx context.Context, tenantID uuid.UUID, namespace string, taskID uuid.UUID, attempt *int32) error

	// FinalizeTask appends the final lifecycle event, moves the task to the finalized view and
	// satisfies the durable log entry waiting on it (DURABLE_ENTRY_SATISFIED on the waiter's
	// topic, in the same transaction; nothing when the waiter is already final). It returns the
	// satisfied entry when the caller delivers it. A report the task's state refuses returns an error
	// IsTaskNotActive accepts; nothing was written.
	FinalizeTask(ctx context.Context, tenantID uuid.UUID, namespace string, opts FinalizeTaskOpts) (*SatisfiedEntry, error)

	// GetTaskInfo reads what routes a worker's event for a task this process did not deliver, and
	// what a child spawned through the trigger RPCs takes from its parent. A task of another tenant
	// is not found.
	GetTaskInfo(ctx context.Context, tenantID, taskID uuid.UUID) (*TaskInfo, error)

	// FindChild reads the child, live or finalized, the parent already spawned under spawnKey
	// (SpawnKey): the trigger RPCs return it instead of creating a second one.
	FindChild(ctx context.Context, tenantID, parentID uuid.UUID, spawnKey string) (uuid.UUID, bool, error)

	// ReadInput reads a task's input from the log, for an assignment whose message did not carry
	// it: the TASK_CREATED event by primary key, (tenant_namespace_id, task id, created_event_id), in the
	// chunk the message names.
	ReadInput(ctx context.Context, msg *DispatchMessage) ([]byte, error)

	// ReadSatisfiedEntries reads, in one round trip, the output of each task that satisfied an
	// entry this process has to deliver. The entries' events are already in the log.
	ReadSatisfiedEntries(ctx context.Context, msgs []*DispatchMessage) ([]*SatisfiedEntry, error)

	// RegisterWorker appends WORKER_REGISTERED and creates the worker with its actions, slots
	// and labels.
	RegisterWorker(ctx context.Context, tenantID uuid.UUID, namespace string, opts CreateWorkerOpts) (uuid.UUID, error)
	GetWorker(ctx context.Context, tenantID, workerID uuid.UUID) (*Worker, error)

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
}

// viewController is the Postgres implementation: the prototype's ingest (tasks, ingest.go) and
// worker (worker.go) repositories behind one interface.
type viewController struct {
	*sharedRepository
	log        EventLog
	partitions *PartitionCache
	pubsub     msgqueue.PubSub
}

func newViewController(shared *sharedRepository, log EventLog, partitions *PartitionCache, pubsub msgqueue.PubSub) ViewController {
	return &viewController{sharedRepository: shared, log: log, partitions: partitions, pubsub: pubsub}
}
