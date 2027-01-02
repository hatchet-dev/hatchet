package scheduling

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

// QueueResults is the result set a queuer emits after flushing a batch of
// scheduling decisions to the database.
type QueueResults struct {
	TenantId uuid.UUID
	Assigned []*v1.AssignedItem
	Buffered []*v1.AssignedItem

	Unassigned         []*sqlcv1.V1QueueItem
	SchedulingTimedOut []*sqlcv1.V1QueueItem
	RateLimited        []*v1.RateLimitResult
}

// ConcurrencyResults is the result set a concurrency strategy emits after a run.
type ConcurrencyResults struct {
	*v1.RunConcurrencyResult

	TenantId uuid.UUID
}

// AssignedItemWithTask pairs an optimistic scheduling assignment with its task.
type AssignedItemWithTask struct {
	AssignedItem *v1.AssignedItem
	Task         *v1.V1TaskWithPayload
}

// Sentinel errors returned from optimistic scheduling.
var ErrTenantNotFound = fmt.Errorf("tenant not found in pool")
var ErrNoOptimisticSlots = fmt.Errorf("no optimistic slots for scheduling")

// Pool is the engine-facing surface of a tenant scheduling pool.
type Pool interface {
	GetResultsCh() chan *QueueResults
	GetConcurrencyResultsCh() chan *ConcurrencyResults
	GetRateLimitPausesEndedCh() chan uuid.UUID

	// AddExtension registers a scheduler extension (metrics, autoscaling, ...)
	// against the pool.
	AddExtension(ext SchedulerExtension)

	SetTenants(tenants []*sqlcv1.Tenant)
	// DrainResults stops the pool's scheduling runs from committing further assignments and
	// waits until the runs already committing have sent their results, so that nothing more
	// arrives on the results channel once it returns nil. It returns ctx's error when ctx
	// ends first; runs may then still send.
	DrainResults(ctx context.Context) error
	Replenish(ctx context.Context, tenantId uuid.UUID)

	NotifyQueues(ctx context.Context, tenantId uuid.UUID, queueNames []string)
	NotifyConcurrency(ctx context.Context, tenantId uuid.UUID, strategyIds []int64)
	NotifyRateLimitsChanged(ctx context.Context, tenantId uuid.UUID)
	NotifyNewWorker(ctx context.Context, tenantId uuid.UUID, workerId uuid.UUID)
	// RemoveWorker drops a worker from the tenant's in-memory scheduling view ahead of the
	// next worker lease refresh, for a worker the scheduler just learned is gone.
	RemoveWorker(ctx context.Context, tenantId uuid.UUID, workerId uuid.UUID)
	NotifyNewQueue(ctx context.Context, tenantId uuid.UUID, queueName string)
	NotifyNewConcurrencyStrategy(ctx context.Context, tenantId uuid.UUID, strategyId int64)

	RunOptimisticScheduling(ctx context.Context, tenantId uuid.UUID, opts []*v1.WorkflowNameTriggerOpts, localWorkerIds map[uuid.UUID]struct{}) (map[uuid.UUID][]*AssignedItemWithTask, []*v1.V1TaskWithPayload, []*v1.DAGWithData, []v1.IdempotencyCollision, error)
	RunOptimisticSchedulingFromEvents(ctx context.Context, tenantId uuid.UUID, opts []v1.EventTriggerOpts, localWorkerIds map[uuid.UUID]struct{}) (map[uuid.UUID][]*AssignedItemWithTask, *v1.TriggerFromEventsResult, error)
}
