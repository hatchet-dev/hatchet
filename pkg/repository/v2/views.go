package v2

import (
	"context"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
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

	// RegisterWorker appends WORKER_REGISTERED and creates the worker with its actions, slots
	// and labels.
	RegisterWorker(ctx context.Context, tenantID uuid.UUID, namespace string, opts CreateWorkerOpts) (uuid.UUID, error)
	// ImportWorker is the cutover's copy of a live v1 worker under its v1 id: the row, down and
	// without a process, with its actions, slots and labels, and WORKER_REGISTERED on a topic
	// minted here, which it returns. ErrWorkerExists when the id has a row.
	ImportWorker(ctx context.Context, tenantID uuid.UUID, namespace string, opts ImportWorkerOpts) (uuid.UUID, error)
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
	// wakes is nil when there is no pub/sub to publish on (tools)
	wakes *wakeQueue
	// reports batches the workers' start and final reports
	reports *reportBatcher
}

func newViewController(shared *sharedRepository, log EventLog, partitions *PartitionCache, pubsub msgqueue.PubSub) ViewController {
	r := &viewController{sharedRepository: shared, log: log, partitions: partitions}
	r.reports = newReportBatcher(r)

	if pubsub != nil {
		r.wakes = &wakeQueue{pubsub: pubsub, l: shared.l}
	}

	return r
}
