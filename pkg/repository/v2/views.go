package v2

import (
	"context"

	"github.com/google/uuid"
)

// ViewController projects what users and workers do onto the views. Every task write is one
// pipelined batch that appends the events through the EventLog, writes the view rows and hands the
// namespace's scheduler its message, then publishes the wake-up once the batch has committed; the
// worker writes are one transaction each. The gRPC services depend on this interface only.
type ViewController interface {
	// CreateTasks appends TASK_CREATED for each task (and USER_EVENT_RECEIVED for the event that
	// triggered them, and DURABLE_ENTRY_CREATED on the parent for durable spawns), projects the
	// views and hands the tasks to the namespace's scheduler.
	CreateTasks(ctx context.Context, tenantID uuid.UUID, namespace string, event *UserEvent, tasks []CreateTaskOpts) error

	// StartTask appends TASK_STARTED. attempt, when the worker named one, must be the task's
	// current attempt. delivered, if set, is deleted in the same batch.
	StartTask(ctx context.Context, tenantID uuid.UUID, namespace string, taskID uuid.UUID, attempt *int32, delivered *DeliveredMessage) error

	// FinalizeTask appends the final lifecycle event, moves the task to the finalized view,
	// satisfies the durable log entry waiting on it (DURABLE_ENTRY_SATISFIED on the waiter's
	// topic, in the same batch) and tells the scheduler. It returns the satisfied entry when
	// there is one for the caller to deliver.
	FinalizeTask(ctx context.Context, tenantID uuid.UUID, namespace string, opts FinalizeTaskOpts) (*SatisfiedEntry, error)

	// GetTaskInfo reads what routes a worker's event for a task this process did not deliver.
	GetTaskInfo(ctx context.Context, tenantID, taskID uuid.UUID) (*TaskInfo, error)

	// ReadInput reads a task's input from the log, for an assignment whose message did not carry it.
	ReadInput(ctx context.Context, msg *DispatchMessage) ([]byte, error)

	// ReadSatisfiedEntries reads, in one round trip, the output of each task that satisfied an
	// entry this process has to deliver. The entries' events are already in the log.
	ReadSatisfiedEntries(ctx context.Context, msgs []*DispatchMessage) ([]*SatisfiedEntry, error)

	// RegisterWorker creates the worker with its actions and slots.
	RegisterWorker(ctx context.Context, tenantID uuid.UUID, namespace string, opts CreateWorkerOpts) (uuid.UUID, error)
	GetWorker(ctx context.Context, tenantID, workerID uuid.UUID) (*Worker, error)
	Heartbeat(ctx context.Context, workerID uuid.UUID) error

	// ListenerConnected records which process holds the worker's action stream and tells the scheduler.
	ListenerConnected(ctx context.Context, tenantID uuid.UUID, namespace string, workerID, processID uuid.UUID) error
	// DurableListenerConnected records which process holds the worker's durable task stream.
	DurableListenerConnected(ctx context.Context, tenantID uuid.UUID, namespace string, workerID, processID uuid.UUID) error
	ListenerDisconnected(ctx context.Context, tenantID uuid.UUID, namespace string, workerID, processID uuid.UUID) error
}

// viewController is the Postgres implementation: the prototype's ingest (tasks, ingest.go) and
// worker (worker.go) repositories behind one interface.
type viewController struct {
	*sharedRepository
	log        EventLog
	partitions *PartitionCache
	outbox     *Outbox
}

func newViewController(shared *sharedRepository, log EventLog, partitions *PartitionCache, outbox *Outbox) ViewController {
	return &viewController{sharedRepository: shared, log: log, partitions: partitions, outbox: outbox}
}
