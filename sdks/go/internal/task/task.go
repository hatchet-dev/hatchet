package task

import (
	"fmt"
	"strings"
	"time"

	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/pkg/client/create"
	"github.com/hatchet-dev/hatchet/pkg/client/types"
	"github.com/hatchet-dev/hatchet/pkg/worker/condition"
)

type NamedTaskImpl struct {
	Name string
}

type TaskBase interface {
	Dump(workflowName string, taskDefaults *create.TaskDefaults) *contracts.CreateTaskOpts
}

const (
	slotTypeDefault = "default"
	slotTypeDurable = "durable"
)

// EvictionPolicyOpts holds eviction policy parameters for durable tasks.
type EvictionPolicyOpts struct {
	TTL                   time.Duration
	AllowCapacityEviction bool
	Priority              int
}

type TaskShared struct {
	// ExecutionTimeout specifies the maximum duration a task can run before being terminated
	ExecutionTimeout *time.Duration

	// ScheduleTimeout specifies the maximum time a task can wait to be scheduled
	ScheduleTimeout *time.Duration

	// Retries defines the number of times to retry a failed task
	Retries *int32

	// RetryBackoffFactor is the multiplier for increasing backoff between retries
	RetryBackoffFactor *float32

	// RetryMaxBackoffSeconds is the maximum backoff duration in seconds between retries
	RetryMaxBackoffSeconds *int32

	// RateLimits define constraints on how frequently the task can be executed
	RateLimits []*types.RateLimit

	// WorkerLabels specify requirements for workers that can execute this task
	WorkerLabels map[string]*types.DesiredWorkerLabel

	// Concurrency defines constraints on how many instances of this task can run simultaneously
	Concurrency []*types.Concurrency

	// SlotCost is the number of default worker slots a non-durable task consumes. Defaults to one.
	// Durable tasks ignore it.
	SlotCost *int32

	// MaxReassignmentsAllowed is the number of times the engine may move this task to a new worker
	// after its worker stops heartbeating or never acknowledges the assignment. When nil, the
	// server's default limit applies.
	MaxReassignmentsAllowed *int32

	// Batch configures the task as a batch task. When set, the engine buffers concurrent
	// runs of this task and dispatches them together; retries is always forced to 0.
	Batch *types.BatchConfig

	// The function to execute when the task runs
	// must be a function that takes an input and a Hatchet context and returns an output and an error
	Fn interface{}
}

// TaskDeclaration represents a standard (non-durable) task configuration that can be added to a workflow.
type TaskDeclaration[I any] struct {
	TaskBase
	NamedTaskImpl
	TaskShared

	// The friendly name of the task
	Name string

	// The tasks that must successfully complete before this task can start
	Parents []string

	// WaitFor represents a set of conditions which must be satisfied before the task can run.
	WaitFor condition.Condition

	// SkipIf represents a set of conditions which, if satisfied, will cause the task to be skipped.
	SkipIf condition.Condition

	// CancelIf represents a set of conditions which, if satisfied, will cause the task to be canceled.
	CancelIf condition.Condition

	// The function to execute when the task runs
	// must be a function that takes an input and a Hatchet context and returns an output and an error
	Fn interface{}
}

// DurableTaskDeclaration represents a durable task configuration that can be added to a workflow.
// Durable tasks can use the DurableHatchetContext for operations that persist across worker restarts.
type DurableTaskDeclaration[I any] struct {
	TaskBase
	NamedTaskImpl
	TaskShared

	// The friendly name of the task
	Name string

	// The tasks that must successfully complete before this task can start
	Parents []string

	// Concurrency defines constraints on how many instances of this task can run simultaneously
	// and group key expression to evaluate when determining if a task can run
	Concurrency []*types.Concurrency

	// WaitFor represents a set of conditions which must be satisfied before the task can run.
	WaitFor condition.Condition

	// SkipIf represents a set of conditions which, if satisfied, will cause the task to be skipped.
	SkipIf condition.Condition

	// CancelIf represents a set of conditions which, if satisfied, will cause the task to be canceled.
	CancelIf condition.Condition

	// EvictionPolicy controls how this durable task participates in worker-slot eviction.
	// When nil, the task is non-evictable.
	EvictionPolicy *EvictionPolicyOpts

	// The function to execute when the task runs
	// must be a function that takes an input and a DurableHatchetContext and returns an output and an error
	Fn interface{}
}

// OnFailureTaskDeclaration represents a task that will be executed if
// any tasks in the workflow fail.
type OnFailureTaskDeclaration[I any] struct {
	TaskBase
	TaskShared

	// The function to execute when any tasks in the workflow have failed
	Fn interface{}
}

func makeContractTaskOpts(t *TaskShared, taskDefaults *create.TaskDefaults) *contracts.CreateTaskOpts {
	taskOpts := &contracts.CreateTaskOpts{
		RateLimits:  make([]*contracts.CreateTaskRateLimit, len(t.RateLimits)),
		Concurrency: make([]*contracts.Concurrency, len(t.Concurrency)),
	}

	for j, rateLimit := range t.RateLimits {
		rlContract := &contracts.CreateTaskRateLimit{
			Key:             rateLimit.Key,
			KeyExpr:         rateLimit.KeyExpr,
			UnitsExpr:       rateLimit.UnitsExpr,
			LimitValuesExpr: rateLimit.LimitValueExpr,
		}

		if rateLimit.Units != nil {
			units32 := int32(*rateLimit.Units) // nolint: gosec
			rlContract.Units = &units32
		}

		if rateLimit.Duration != nil {
			var duration contracts.RateLimitDuration

			switch *rateLimit.Duration {
			case types.Year:
				duration = contracts.RateLimitDuration_YEAR
			case types.Month:
				duration = contracts.RateLimitDuration_MONTH
			case types.Day:
				duration = contracts.RateLimitDuration_DAY
			case types.Hour:
				duration = contracts.RateLimitDuration_HOUR
			case types.Minute:
				duration = contracts.RateLimitDuration_MINUTE
			case types.Second:
				duration = contracts.RateLimitDuration_SECOND
			default:
				duration = contracts.RateLimitDuration_MINUTE
			}

			rlContract.Duration = &duration
		}

		taskOpts.RateLimits[j] = rlContract
	}

	for j, concurrency := range t.Concurrency {
		concurrencyOpts := &contracts.Concurrency{
			Expression: concurrency.Expression,
			MaxRuns:    concurrency.MaxRuns,
		}

		if concurrency.Name != "" {
			name := concurrency.Name
			concurrencyOpts.Name = &name
		}

		if concurrency.IsTenantScoped {
			tenantScoped := true
			concurrencyOpts.IsTenantScoped = &tenantScoped
		}

		if concurrency.MaxRunsExpression != nil {
			concurrencyOpts.MaxRunsExpression = concurrency.MaxRunsExpression
		}

		if concurrency.LimitStrategy != nil {
			strategy := *concurrency.LimitStrategy
			strategyInt := contracts.ConcurrencyLimitStrategy_value[string(strategy)]
			strategyEnum := contracts.ConcurrencyLimitStrategy(strategyInt)
			concurrencyOpts.LimitStrategy = &strategyEnum
		}

		taskOpts.Concurrency[j] = concurrencyOpts
	}

	if t.ExecutionTimeout != nil {
		taskOpts.Timeout = durationToSeconds(*t.ExecutionTimeout)
	}

	if t.ScheduleTimeout != nil {
		scheduleTimeout := durationToSeconds(*t.ScheduleTimeout)
		taskOpts.ScheduleTimeout = &scheduleTimeout
	}

	// Only set Retries if it's not nil
	if t.Retries != nil {
		taskOpts.Retries = *t.Retries
	}

	if t.RetryBackoffFactor != nil {
		taskOpts.BackoffFactor = t.RetryBackoffFactor
	}

	if t.RetryMaxBackoffSeconds != nil {
		taskOpts.BackoffMaxSeconds = t.RetryMaxBackoffSeconds
	}

	taskOpts.MaxReassignmentsAllowed = t.MaxReassignmentsAllowed

	if t.Batch != nil {
		batchProto := &contracts.TaskBatchConfig{
			BatchMaxSize: t.Batch.MaxSize,
		}

		if t.Batch.MaxInterval != nil {
			intervalMs := int32(t.Batch.MaxInterval.Milliseconds()) // #nosec G115 -- developer-configured interval, not attacker-controlled
			if intervalMs <= 0 {
				panic("batch_max_interval must be positive when provided")
			}
			batchProto.BatchMaxIntervalMs = &intervalMs
		}

		if t.Batch.GroupKey != nil {
			batchProto.BatchGroupKey = t.Batch.GroupKey
		}

		if t.Batch.GroupMaxRuns != nil {
			batchProto.BatchGroupMaxRuns = t.Batch.GroupMaxRuns
		}

		if t.Batch.BroadcastOutput {
			broadcastOutput := true
			batchProto.BroadcastOutput = &broadcastOutput
		}

		taskOpts.Batch = batchProto

		// Batch tasks buffer many concurrent runs into a single execution; per-item retry
		// semantics don't apply, so retries is always forced to 0.
		zeroRetries := int32(0)
		taskOpts.Retries = zeroRetries
	}

	// Apply workflow task defaults if they are not set
	if taskDefaults != nil {
		if t.Retries == nil && t.Batch == nil && taskDefaults.Retries != 0 {
			taskOpts.Retries = taskDefaults.Retries
		}

		if t.ExecutionTimeout == nil && taskDefaults.ExecutionTimeout != 0 {
			taskOpts.Timeout = durationToSeconds(taskDefaults.ExecutionTimeout)
		}

		if t.ScheduleTimeout == nil && taskDefaults.ScheduleTimeout != 0 {
			scheduleTimeout := durationToSeconds(taskDefaults.ScheduleTimeout)
			taskOpts.ScheduleTimeout = &scheduleTimeout
		}

		if t.RetryBackoffFactor == nil && taskDefaults.RetryBackoffFactor != 0 {
			taskOpts.BackoffFactor = &taskDefaults.RetryBackoffFactor
		}

		if t.RetryMaxBackoffSeconds == nil && taskDefaults.RetryMaxBackoffSeconds != 0 {
			taskOpts.BackoffMaxSeconds = &taskDefaults.RetryMaxBackoffSeconds
		}
	}

	return taskOpts
}

// Dump converts the task declaration into a protobuf request.
func (t *TaskDeclaration[I]) Dump(workflowName string, taskDefaults *create.TaskDefaults) *contracts.CreateTaskOpts {
	base := makeContractTaskOpts(&t.TaskShared, taskDefaults)
	base.ReadableId = t.Name
	base.Action = getActionID(workflowName, t.Name)
	base.IsDurable = false
	if base.SlotRequests == nil {
		units := int32(1)
		if t.SlotCost != nil {
			units = *t.SlotCost
		}
		base.SlotRequests = map[string]int32{slotTypeDefault: units}
	}
	base.Parents = make([]string, len(t.Parents))
	copy(base.Parents, t.Parents)
	base.Conditions = BuildTaskConditionsProto(t.WaitFor, t.SkipIf, t.CancelIf)

	return base
}

// BuildTaskConditionsProto converts a task's conditions into the proto sent to Hatchet. Any of them may be nil.
func BuildTaskConditionsProto(waitFor, skipIf, cancelIf condition.Condition) *contracts.TaskConditions {
	sleepConditions := make([]*contracts.SleepMatchCondition, 0)
	userEventConditions := make([]*contracts.UserEventMatchCondition, 0)
	parentOverrideConditions := make([]*contracts.ParentOverrideMatchCondition, 0)

	if waitFor != nil {
		cs := waitFor.ToPB(contracts.Action_QUEUE)

		sleepConditions = append(sleepConditions, cs.SleepConditions...)
		userEventConditions = append(userEventConditions, cs.UserEventConditions...)
		parentOverrideConditions = append(parentOverrideConditions, cs.ParentConditions...)
	}

	if skipIf != nil {
		cs := skipIf.ToPB(contracts.Action_SKIP)

		sleepConditions = append(sleepConditions, cs.SleepConditions...)
		userEventConditions = append(userEventConditions, cs.UserEventConditions...)
		parentOverrideConditions = append(parentOverrideConditions, cs.ParentConditions...)
	}

	if cancelIf != nil {
		cs := cancelIf.ToPB(contracts.Action_CANCEL)

		sleepConditions = append(sleepConditions, cs.SleepConditions...)
		userEventConditions = append(userEventConditions, cs.UserEventConditions...)
		parentOverrideConditions = append(parentOverrideConditions, cs.ParentConditions...)
	}

	return &contracts.TaskConditions{
		SleepConditions:          sleepConditions,
		UserEventConditions:      userEventConditions,
		ParentOverrideConditions: parentOverrideConditions,
	}
}

func durationToSeconds(d time.Duration) string {
	if d == 0 {
		return "0s"
	}

	return fmt.Sprintf("%ds", int(d.Seconds()))
}

func (t *DurableTaskDeclaration[I]) Dump(workflowName string, taskDefaults *create.TaskDefaults) *contracts.CreateTaskOpts {
	base := makeContractTaskOpts(&t.TaskShared, taskDefaults)
	base.ReadableId = t.Name
	base.Action = getActionID(workflowName, t.Name)
	base.IsDurable = true
	if base.SlotRequests == nil {
		base.SlotRequests = map[string]int32{slotTypeDurable: 1}
	}
	base.Parents = make([]string, len(t.Parents))
	copy(base.Parents, t.Parents)
	base.Conditions = BuildTaskConditionsProto(t.WaitFor, t.SkipIf, t.CancelIf)

	return base
}

// Dump converts the on failure task declaration into a protobuf request.
func (t *OnFailureTaskDeclaration[I]) Dump(workflowName string, taskDefaults *create.TaskDefaults) *contracts.CreateTaskOpts {
	base := makeContractTaskOpts(&t.TaskShared, taskDefaults)

	base.ReadableId = "on-failure"
	base.Action = getActionID(workflowName, "on-failure")
	base.IsDurable = false
	if base.SlotRequests == nil {
		base.SlotRequests = map[string]int32{slotTypeDefault: 1}
	}

	return base
}

// Implement GetName for TaskDeclaration
func (t *TaskDeclaration[I]) GetName() string {
	return t.Name
}

// Implement GetName for DurableTaskDeclaration
func (t *DurableTaskDeclaration[I]) GetName() string {
	return t.Name
}

// Implement GetName for NamedTask
func (t *NamedTaskImpl) GetName() string {
	return t.Name
}

func getActionID(workflowName, taskName string) string {
	return strings.ToLower(fmt.Sprintf("%s:%s", workflowName, taskName))
}
