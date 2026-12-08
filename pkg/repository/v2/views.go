package v2

import (
	"context"

	"github.com/google/uuid"
)

// ViewController projects what users and workers do onto the views. Every write is one
// transaction; a task write appends its events to the log, projects them onto the views from their
// payloads and hands the namespace's scheduler its messages (see ingest.go), and the wake-ups are
// published once the transaction has committed. The gRPC services depend on this interface only.
type ViewController interface {
	// CreateTasks appends TASK_CREATED for each task (and USER_EVENT_RECEIVED for the event that
	// triggered them, and DURABLE_ENTRY_CREATED on the parent for durable spawns), projects the
	// views and hands the tasks to the namespace's scheduler.
	CreateTasks(ctx context.Context, tenantID uuid.UUID, namespace string, event *UserEvent, tasks []CreateTaskOpts) error

	// StartTask appends TASK_STARTED. attempt, when the worker named one, must be the task's
	// current attempt. delivered, if set, is deleted in the same transaction.
	StartTask(ctx context.Context, tenantID uuid.UUID, namespace string, taskID uuid.UUID, attempt *int32, delivered *DeliveredMessage) error

	// FinalizeTask appends the final lifecycle event, moves the task to the finalized view,
	// satisfies the durable log entry waiting on it while the waiting task is active
	// (DURABLE_ENTRY_SATISFIED on the waiter's topic, in the same transaction) and tells the
	// scheduler. It returns the satisfied entry when there is one for the caller to deliver.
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
	partitions *PartitionCache
	outbox     *Outbox
}

func newViewController(shared *sharedRepository, partitions *PartitionCache, outbox *Outbox) ViewController {
	return &viewController{sharedRepository: shared, partitions: partitions, outbox: outbox}
}
