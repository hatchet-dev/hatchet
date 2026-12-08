package v1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/opencontainers/go-digest"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// isV2 reports whether the tenant's calls are served by the v2 engine.
func (a *AdminServiceImpl) isV2(ctx context.Context, tenant *sqlcv1.Tenant) bool {
	return a.repov2 != nil && a.repov2.Tenants().IsV2(ctx, tenant.ID)
}

var errUnimplemented = connect.NewError(connect.CodeUnimplemented, errors.New("the v2 engine does not serve this RPC yet"))

func (a *AdminServiceImpl) cancelTasksV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.CancelTasksRequest) (*contracts.CancelTasksResponse, error) {
	return nil, errUnimplemented
}

func (a *AdminServiceImpl) replayTasksV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.ReplayTasksRequest) (*contracts.ReplayTasksResponse, error) {
	return nil, errUnimplemented
}

func (a *AdminServiceImpl) triggerWorkflowRunV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.TriggerWorkflowRunRequest) (*contracts.TriggerWorkflowRunResponse, error) {
	return nil, errUnimplemented
}

func (a *AdminServiceImpl) branchDurableTaskV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.BranchDurableTaskRequest) (*contracts.BranchDurableTaskResponse, error) {
	return nil, errUnimplemented
}

func (a *AdminServiceImpl) getRunDetailsV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.GetRunDetailsRequest) (*contracts.GetRunDetailsResponse, error) {
	return nil, errUnimplemented
}

// putWorkflowV2 registers a definition for a tenant on the v2 engine: a single task is one
// v2_task_config row, a DAG is a root row with one child row per step. The row written is the one
// of req.Version, or the latest when the request names none.
func (a *AdminServiceImpl) putWorkflowV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.CreateWorkflowVersionRequest) (*contracts.CreateWorkflowVersionResponse, error) {
	opts, err := putTaskConfigOpts(req)

	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	cfg, err := a.repov2.Configs().PutTaskConfig(ctx, tenant.ID, repov2.DefaultNamespace, *opts)

	if err != nil {
		return nil, fmt.Errorf("could not register task config: %w", err)
	}

	return &contracts.CreateWorkflowVersionResponse{
		Id:         cfg.ID.String(),
		WorkflowId: cfg.ID.String(),
	}, nil
}

func putTaskConfigOpts(req *contracts.CreateWorkflowVersionRequest) (*repov2.PutTaskConfigOpts, error) {
	if len(req.Tasks) == 0 {
		return nil, errors.New("a workflow needs at least one task")
	}

	// the checksum is of the request as sent; an unchanged registration writes nothing
	requestBytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(req)

	if err != nil {
		return nil, err
	}

	opts := &repov2.PutTaskConfigOpts{
		Name:            req.Name,
		Kind:            sqlcv2.V2TaskConfigKindDAG,
		Checksum:        digest.SHA512.FromBytes(requestBytes).String(),
		DefaultPriority: 1,
		Sticky:          sqlcv2.V2StickyStrategyNONE,
		EventTriggers:   req.EventTriggers,
		InputSchema:     req.InputJsonSchema,
		TaskConfigOpts:  repov2.TaskConfigOpts{ScheduleTimeout: 5 * time.Minute, ExecutionTimeout: 60 * time.Second},
	}

	if req.Version != "" {
		version, err := repov2.NormalizeVersion(req.Version)

		if err != nil {
			return nil, err
		}

		opts.Version = &version
	}

	if req.DefaultPriority != nil {
		opts.DefaultPriority = *req.DefaultPriority
	}

	if req.Sticky != nil {
		opts.Sticky = sqlcv2.V2StickyStrategy(req.Sticky.String())
	}

	concurrency := req.ConcurrencyArr

	if req.Concurrency != nil {
		concurrency = append(concurrency, req.Concurrency)
	}

	readableIDs, err := validateTasks(req.Tasks)

	if err != nil {
		return nil, err
	}

	var errs []error

	jsonb := func(b []byte, err error) []byte {
		errs = append(errs, err)
		return b
	}

	opts.Idempotency = jsonb(messageJSON(req.Idempotency))

	// a single task is its own root row; anything else is a DAG with step rows
	if len(req.Tasks) == 1 && req.OnFailureTask == nil {
		task := req.Tasks[0]

		opts.Kind = taskKind(task)
		opts.TaskConfigOpts = taskConfigOpts(task, &errs)
		opts.Concurrency = jsonb(messageListJSON(append(concurrency, task.Concurrency...)))

		return opts, errors.Join(errs...)
	}

	opts.Concurrency = jsonb(messageListJSON(concurrency))

	for _, task := range req.Tasks {
		opts.Steps = append(opts.Steps, repov2.StepOpts{
			ReadableID: task.ReadableId, Kind: taskKind(task), Parents: task.Parents, TaskConfigOpts: taskConfigOpts(task, &errs),
		})
	}

	if req.OnFailureTask != nil {
		if req.OnFailureTask.ReadableId == "" || readableIDs[req.OnFailureTask.ReadableId] {
			return nil, errors.New("the on-failure task needs a readable id of its own")
		}

		opts.OnFailure = &repov2.StepOpts{
			ReadableID: req.OnFailureTask.ReadableId, Kind: taskKind(req.OnFailureTask), TaskConfigOpts: taskConfigOpts(req.OnFailureTask, &errs),
		}
	}

	return opts, errors.Join(errs...)
}

// validateTasks checks that every task has its own readable id, that parents name tasks of the
// workflow and that the parent graph has no cycle; it returns the set of readable ids.
func validateTasks(tasks []*contracts.CreateTaskOpts) (map[string]bool, error) {
	readableIDs := make(map[string]bool, len(tasks))

	for _, task := range tasks {
		if task.ReadableId == "" {
			return nil, fmt.Errorf("task %q is missing a readable id", task.Action)
		}

		if readableIDs[task.ReadableId] {
			return nil, fmt.Errorf("task %q is declared twice", task.ReadableId)
		}

		readableIDs[task.ReadableId] = true
	}

	// peel tasks whose parents are all peeled; what cannot be peeled is a cycle
	waiting := make(map[string][]string, len(tasks))

	for _, task := range tasks {
		for _, parent := range task.Parents {
			if !readableIDs[parent] {
				return nil, fmt.Errorf("parent %q of task %q is not a task of the workflow", parent, task.ReadableId)
			}
		}

		waiting[task.ReadableId] = task.Parents
	}

	for len(waiting) > 0 {
		peeled := false

		for id, parents := range waiting {
			ready := true

			for _, parent := range parents {
				if _, blocked := waiting[parent]; blocked {
					ready = false
					break
				}
			}

			if ready {
				delete(waiting, id)
				peeled = true
			}
		}

		if !peeled {
			return nil, errors.New("the tasks of the workflow depend on each other in a cycle")
		}
	}

	return readableIDs, nil
}

func taskKind(task *contracts.CreateTaskOpts) sqlcv2.V2TaskConfigKind {
	if task.IsDurable {
		return sqlcv2.V2TaskConfigKindDURABLETASK
	}

	return sqlcv2.V2TaskConfigKindTASK
}

// taskConfigOpts maps one task of the request to its row's execution columns, appending any
// malformed-field error to errs.
func taskConfigOpts(task *contracts.CreateTaskOpts, errs *[]error) repov2.TaskConfigOpts {
	opts := repov2.TaskConfigOpts{
		ActionID:         task.Action,
		ScheduleTimeout:  5 * time.Minute,
		ExecutionTimeout: 60 * time.Second,
		Retries:          task.Retries,
	}

	jsonb := func(b []byte, err error) []byte {
		*errs = append(*errs, err)
		return b
	}

	if task.Timeout != "" {
		d, err := time.ParseDuration(task.Timeout)

		if err != nil {
			*errs = append(*errs, fmt.Errorf("invalid timeout %q: %w", task.Timeout, err))
		}

		opts.ExecutionTimeout = d
	}

	if task.ScheduleTimeout != nil && *task.ScheduleTimeout != "" {
		d, err := time.ParseDuration(*task.ScheduleTimeout)

		if err != nil {
			*errs = append(*errs, fmt.Errorf("invalid schedule timeout %q: %w", *task.ScheduleTimeout, err))
		}

		opts.ScheduleTimeout = d
	}

	if task.BackoffFactor != nil {
		factor := float64(*task.BackoffFactor)
		opts.RetryBackoffFactor = &factor
	}

	if task.BackoffMaxSeconds != nil {
		maxBackoff := time.Duration(*task.BackoffMaxSeconds) * time.Second
		opts.RetryMaxBackoff = &maxBackoff
	}

	opts.Concurrency = jsonb(messageListJSON(task.Concurrency))
	opts.RateLimits = jsonb(messageListJSON(task.RateLimits))
	opts.DesiredWorkerLabels = jsonb(messageMapJSON(task.WorkerLabels))
	opts.Batch = jsonb(messageJSON(task.Batch))
	opts.WaitConditions = jsonb(messageJSON(task.Conditions))

	if len(task.SlotRequests) > 0 {
		opts.SlotRequests = jsonb(json.Marshal(task.SlotRequests))
	}

	return opts
}

// messageJSON, messageListJSON and messageMapJSON render request messages for the jsonb policy
// columns, nil when there is nothing to store.
func messageJSON(m proto.Message) ([]byte, error) {
	if m == nil || !m.ProtoReflect().IsValid() {
		return nil, nil
	}

	return protojson.Marshal(m)
}

func messageListJSON[M proto.Message](msgs []M) ([]byte, error) {
	if len(msgs) == 0 {
		return nil, nil
	}

	items := make([]json.RawMessage, len(msgs))

	for i, m := range msgs {
		b, err := protojson.Marshal(m)

		if err != nil {
			return nil, err
		}

		items[i] = b
	}

	return json.Marshal(items)
}

func messageMapJSON[M proto.Message](msgs map[string]M) ([]byte, error) {
	if len(msgs) == 0 {
		return nil, nil
	}

	items := make(map[string]json.RawMessage, len(msgs))

	for key, m := range msgs {
		b, err := protojson.Marshal(m)

		if err != nil {
			return nil, err
		}

		items[key] = b
	}

	return json.Marshal(items)
}
