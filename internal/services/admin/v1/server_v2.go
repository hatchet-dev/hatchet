package v1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/opencontainers/go-digest"
	"google.golang.org/protobuf/proto"

	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/internal/services/shared/runtoken"
	"github.com/hatchet-dev/hatchet/pkg/analytics"
	pkgauthz "github.com/hatchet-dev/hatchet/pkg/auth/authz"
	"github.com/hatchet-dev/hatchet/pkg/client/types"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
	"github.com/hatchet-dev/hatchet/pkg/validator"
)

// AdminServiceV2 serves the service from the v2 engine: an engine configured for v2 registers it in
// place of AdminServiceImpl, and the methods it does not override are v1's.
type AdminServiceV2 struct {
	*AdminServiceImpl
}

// WithV2 returns the service the v2 engine registers in place of svc.
func WithV2(svc AdminService) AdminService {
	return &AdminServiceV2{svc.(*AdminServiceImpl)}
}

func (a *AdminServiceImpl) cancelTasksV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.CancelTasksRequest) (*contracts.CancelTasksResponse, error) {
	cancelled, err := a.onRunsV2(ctx, tenant.ID, req.ExternalIds, req.Filter, "cancel", a.repov2.Views().CancelRuns)

	if err != nil {
		return nil, err
	}

	return &contracts.CancelTasksResponse{CancelledTasks: cancelled}, nil
}

func (a *AdminServiceImpl) replayTasksV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.ReplayTasksRequest) (*contracts.ReplayTasksResponse, error) {
	replayed, err := a.onRunsV2(ctx, tenant.ID, req.ExternalIds, req.Filter, "replay", a.repov2.Views().ReplayRuns)

	if err != nil {
		return nil, err
	}

	return &contracts.ReplayTasksResponse{ReplayedTasks: replayed}, nil
}

// onRunsV2 applies a cancel or replay to the runs the request names, and gives the ids it applied to.
func (a *AdminServiceImpl) onRunsV2(ctx context.Context, tenantID uuid.UUID, externalIDs []string, filter *contracts.TasksFilter, verb string, apply func(context.Context, uuid.UUID, []uuid.UUID) ([]uuid.UUID, error)) ([]string, error) {
	ids, err := a.selectRunsV2(ctx, tenantID, externalIDs, filter)

	if err != nil {
		return nil, err
	}

	done, err := apply(ctx, tenantID, ids)

	if err != nil {
		return nil, fmt.Errorf("could not %s runs: %w", verb, err)
	}

	return uuidStrings(done), nil
}

// selectRunsV2 is the runs a cancel or replay request names: its ids, or the runs its filter
// matches.
func (a *AdminServiceImpl) selectRunsV2(ctx context.Context, tenantID uuid.UUID, externalIDs []string, filter *contracts.TasksFilter) ([]uuid.UUID, error) {
	if len(externalIDs) > 0 && filter != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("cannot provide both external ids and filter"))
	}

	if filter == nil {
		ids := make([]uuid.UUID, 0, len(externalIDs))

		for _, s := range externalIDs {
			id, err := uuid.Parse(s)

			if err != nil {
				return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid external id"))
			}

			ids = append(ids, id)
		}

		return ids, nil
	}

	opts := repov2.ListRunsOpts{Since: filter.GetSince().AsTime(), Limit: 10000}

	if filter.Until != nil {
		until := filter.Until.AsTime()
		opts.Until = &until
	}

	// as v1 (ReadableStatusesForFilter with RunningStatusFilterAll): RUNNING names the evicted too
	for _, s := range filter.Statuses {
		opts.Statuses = append(opts.Statuses, sqlcv2.V2OlapRunStatus(s))

		if s == string(sqlcv2.V2OlapRunStatusRUNNING) {
			opts.Statuses = append(opts.Statuses, sqlcv2.V2OlapRunStatusEVICTED)
		}
	}

	for _, s := range filter.WorkflowIds {
		id, err := uuid.Parse(s)

		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid workflow id"))
		}

		opts.TaskVersionIDs = append(opts.TaskVersionIDs, id)
	}

	if len(filter.AdditionalMetadata) > 0 {
		opts.AdditionalMetadata = make(map[string]string, len(filter.AdditionalMetadata))

		for _, kv := range filter.AdditionalMetadata {
			if k, v, ok := strings.Cut(kv, ":"); ok {
				opts.AdditionalMetadata[k] = v
			}
		}
	}

	runs, err := a.repov2.Views().ListRuns(ctx, tenantID, opts)

	if err != nil {
		return nil, err
	}

	ids := make([]uuid.UUID, 0, len(runs))

	for _, run := range runs {
		ids = append(ids, run.ID)
	}

	return ids, nil
}

func uuidStrings(ids []uuid.UUID) []string {
	out := make([]string, len(ids))

	for i, id := range ids {
		out[i] = id.String()
	}

	return out
}

// triggerWorkflowRunV2 creates one run of a task version by name for a tenant on the v2 engine: no
// user event is pushed, TASK_CREATED carries no trigger. The request has no parent fields (children
// are spawned through WorkflowService/TriggerWorkflow). Validation is the v1 handler's.
func (a *AdminServiceImpl) triggerWorkflowRunV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.TriggerWorkflowRunRequest) (*contracts.TriggerWorkflowRunResponse, error) {
	ctx, span := telemetry.NewSpan(ctx, "v2-trigger-workflow-run")
	defer span.End()

	if err := v1.ValidateJSONB(req.Input, "payload"); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: %s", err))
	}

	if err := v1.ValidateJSONB(req.AdditionalMetadata, "additionalMetadata"); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: %s", err))
	}

	if req.Priority != nil && (*req.Priority < 1 || *req.Priority > 3) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("priority must be between 1 and 3, got %d", *req.Priority))
	}

	if _, err := runtoken.Authorize(ctx, a.repo, tenant.ID, req.WorkflowName, false); err != nil {
		return nil, err
	}

	namespace := repov2.DefaultNamespace

	cfg, err := a.repov2.Configs().GetLatest(ctx, tenant.ID, namespace, req.WorkflowName)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("workflow names not found: %s", req.WorkflowName))
		}

		return nil, fmt.Errorf("could not resolve workflow %s: %w", req.WorkflowName, err)
	}

	taskID, err := uuid.NewV7()

	if err != nil {
		return nil, err
	}

	task := repov2.CreateTaskOpts{
		ID:         taskID,
		Config:     cfg,
		Input:      req.Input,
		RootTaskID: taskID,
		Priority:   req.Priority,
	}

	// an empty metadata string is no metadata, not an empty JSON document
	if len(req.AdditionalMetadata) > 0 {
		task.AdditionalMetadata = req.AdditionalMetadata
	}

	if len(req.DesiredWorkerLabels) > 0 {
		rows := make([]*sqlcv1.GetDesiredLabelsRow, 0, len(req.DesiredWorkerLabels))

		for key, label := range req.DesiredWorkerLabels {
			rows = append(rows, v1.ProtoToDesiredWorkerLabel(key, label.StrValue, label.IntValue, label.Required, label.Weight, label.Comparator))
		}

		if task.DesiredWorkerLabels, err = json.Marshal(rows); err != nil {
			return nil, fmt.Errorf("could not encode desired worker labels: %w", err)
		}
	}

	collisions, err := a.repov2.Views().CreateTasks(ctx, tenant.ID, namespace, nil, []repov2.CreateTaskOpts{task})

	if err != nil {
		if errors.Is(err, repov2.ErrNamespaceNotPlaced) {
			return nil, connect.NewError(connect.CodeUnavailable, err)
		}

		if errors.Is(err, repov2.ErrIdempotencyKeyExpression) || errors.Is(err, repov2.ErrInvalidPriority) {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}

		return nil, fmt.Errorf("could not trigger workflow: %w", err)
	}

	// v1's answer to a held key (server.go): AlreadyExists, the holder's run in the detail
	for _, collision := range collisions {
		if collision.TaskID == taskID {
			detail, err := connect.NewErrorDetail(
				&contracts.IdempotencyCollisionError{
					ExistingRunExternalId: collision.ExistingTaskID.String(),
				},
			)

			if err != nil {
				return nil, fmt.Errorf("failed to build idempotency collision error: %w", err)
			}

			collisionErr := connect.NewError(connect.CodeAlreadyExists, errors.New("idempotency key collision"))
			collisionErr.AddDetail(detail)

			return nil, collisionErr
		}
	}

	return &contracts.TriggerWorkflowRunResponse{ExternalId: taskID.String()}, nil
}

// branchDurableTaskV2 resets a finalized durable task from a node of its log (the SDKs'
// reset_durable_task, the REST durable-tasks/branch path). v1's (node_id, branch_id) names an
// entry by its position on a branch; v2 has generations instead of branches (one per replay,
// repov2.ReplayPoint) and node ids that never restart, so the request's branch_id is read as the
// generation (0 for the current one) and its node_id as the position in that generation's log,
// which is what v1's node ids were. The response's branch_id is the new generation.
func (a *AdminServiceImpl) branchDurableTaskV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.BranchDurableTaskRequest) (*contracts.BranchDurableTaskResponse, error) {
	taskID, err := uuid.Parse(req.TaskExternalId)

	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid task_external_id"))
	}

	if req.BranchId < 0 || req.BranchId > math.MaxInt32 {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid branch_id %d", req.BranchId))
	}

	a.analytics.Count(ctx, analytics.DurableTask, analytics.Branch)

	generation, err := a.repov2.Views().BranchDurableTask(ctx, tenant.ID, taskID, int32(req.BranchId), req.NodeId) // nolint: gosec // bounded above

	switch {
	case err == nil:
	case errors.Is(err, repov2.ErrNotDurableTask), errors.Is(err, repov2.ErrNoSuchBranch):
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	case repov2.IsTaskNotFinal(err):
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("durable task %s is still running: cancel it or wait for it to finish before resetting it", taskID))
	case errors.Is(err, repov2.ErrReplayedSince):
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	default:
		return nil, fmt.Errorf("could not reset durable task %s: %w", taskID, err)
	}

	return &contracts.BranchDurableTaskResponse{
		TaskExternalId: taskID.String(),
		NodeId:         req.NodeId,
		BranchId:       int64(generation),
	}, nil
}

// getRunDetailsV2 is GetRunDetails for a v2 run, which the Python SDK's run() and result() poll
// once a second. In phase 1 a run is one task, so task_runs has one entry, keyed by the task's name
// as the SDKs know it (repov2.TaskName, v1's step readable id). The input and the additional metadata are the TASK_CREATED
// event's body and header, a completed run's output the body of its final event, each read by
// primary key; the row statuses of a live run fold into the proto's QUEUED or RUNNING. A run token
// is refused: v1 admits one through the run's auth context, which v2 runs do not carry yet.
func (a *AdminServiceImpl) getRunDetailsV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.GetRunDetailsRequest) (*contracts.GetRunDetailsResponse, error) {
	runID, err := uuid.Parse(req.ExternalId)

	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid external id"))
	}

	if principal, ok := pkgauthz.PrincipalFrom(ctx).(pkgauthz.TokenPrincipal); ok && principal.Kind == pkgauthz.RunToken {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("this run token did not trigger that run"))
	}

	runs, err := a.repov2.Views().LookupRuns(ctx, tenant.ID, []uuid.UUID{runID})

	if err != nil {
		return nil, err
	}

	if len(runs) == 0 {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("workflow run not found"))
	}

	run := runs[0]

	place, err := a.repov2.Partitions().Resolve(ctx, tenant.ID, run.Namespace)

	if err != nil {
		return nil, err
	}

	header, input, err := a.repov2.Views().ReadEvent(ctx, place.TenantNamespaceID, run.Chunks, run.ID, run.CreatedEventID)

	if err != nil {
		return nil, fmt.Errorf("could not read the run's input: %w", err)
	}

	var created repov2.TaskCreatedHeader

	if err := json.Unmarshal(header, &created); err != nil {
		return nil, fmt.Errorf("could not decode the run's header: %w", err)
	}

	if v1.IsDAGOrchestratorActionId(created.ActionID) {
		return a.getDAGRunDetailsV2(ctx, run.ID, input, created)
	}

	// the action id of the header, not of the version row, which a registration rewrites in place
	name := repov2.TaskName(run.DisplayName, created.ActionID)
	status := contracts.RunStatus_QUEUED
	detail := &contracts.TaskRunDetail{ExternalId: run.ID.String(), ReadableId: name}

	switch {
	case run.Final != nil:
		switch run.Final.Status {
		case repov2.TaskFinalStatusCompleted:
			status = contracts.RunStatus_COMPLETED

			// the final event is in the last chunk, or the one before it
			chunks := slices.Clone(run.Chunks)
			slices.Reverse(chunks)

			_, output, err := a.repov2.Views().ReadEvent(ctx, place.TenantNamespaceID, chunks, run.ID, run.Final.EventID)

			if err != nil {
				return nil, fmt.Errorf("could not read the run's output: %w", err)
			}

			detail.Output = repov2.UnwrapOutput(output, name, run.DisplayName)
		case repov2.TaskFinalStatusFailed:
			status = contracts.RunStatus_FAILED
			detail.Error = run.Final.ErrorMessage
		case repov2.TaskFinalStatusCancelled:
			status = contracts.RunStatus_CANCELLED
			detail.Error = run.Final.ErrorMessage
		}
	case run.Status == string(sqlcv2.V2RunActiveStatusASSIGNED), run.Status == string(sqlcv2.V2RunActiveStatusRUNNING):
		status = contracts.RunStatus_RUNNING
	case run.Status == string(sqlcv2.V2RunActiveStatusEVICTED):
		// clients treat an evicted run as still running, as v1 tells them
		status = contracts.RunStatus_RUNNING
		detail.IsEvicted = true
	}

	detail.Status = status

	return &contracts.GetRunDetailsResponse{
		Input:              input,
		AdditionalMetadata: []byte(created.AdditionalMetadata),
		TaskRuns:           map[string]*contracts.TaskRunDetail{name: detail},
		Status:             status,
		Done:               run.Final != nil,
		IsEvicted:          detail.IsEvicted,
	}, nil
}

// getDAGRunDetailsV2 is GetRunDetails for a DAG run: task_runs has one entry per step, keyed by its
// readable id.
func (a *AdminServiceImpl) getDAGRunDetailsV2(ctx context.Context, runID uuid.UUID, input []byte, created repov2.TaskCreatedHeader) (*contracts.GetRunDetailsResponse, error) {
	details, err := a.repov2.Views().GetRunDetails(ctx, runID)

	if err != nil {
		return nil, err
	}

	if details == nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("workflow run not found"))
	}

	statuses := map[string]contracts.RunStatus{
		"QUEUED":    contracts.RunStatus_QUEUED,
		"RUNNING":   contracts.RunStatus_RUNNING,
		"COMPLETED": contracts.RunStatus_COMPLETED,
		"FAILED":    contracts.RunStatus_FAILED,
		"CANCELLED": contracts.RunStatus_CANCELLED,
	}

	res := &contracts.GetRunDetailsResponse{
		Input:              input,
		AdditionalMetadata: []byte(created.AdditionalMetadata),
		TaskRuns:           make(map[string]*contracts.TaskRunDetail, len(details.Tasks)),
		Status:             statuses[details.Run.Status],
		Done:               details.Run.Status != "QUEUED" && details.Run.Status != "RUNNING",
	}

	// a completed run's output has each step's as the run's result shows it, a skipped step's
	// {"skipped": true} where its task's own is empty
	var outputs map[string]json.RawMessage

	if details.Run.Status == "COMPLETED" {
		_ = json.Unmarshal(details.Run.Output, &outputs)
	}

	for _, task := range details.Tasks {
		output := task.Output

		if out, ok := outputs[task.Name]; ok {
			output = out
		}

		res.TaskRuns[task.Name] = &contracts.TaskRunDetail{
			ExternalId: task.ID.String(),
			ReadableId: task.Name,
			Status:     statuses[task.Status],
			Output:     output,
			Error:      task.Error,
		}
	}

	return res, nil
}

// putWorkflowV2 registers a definition for a tenant on the v2 engine: a single task is one
// v2_task_version row, a DAG is a row of its own plus one row per step and the DAG's shape. The row written is the one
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

// createDynamicDagV2 registers the DAG as a worker's registration would, and keeps the request on
// its version for GetDynamicDag. A name another workflow holds is refused.
func (a *AdminServiceImpl) createDynamicDagV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.CreateWorkflowVersionRequest) (*contracts.DynamicDag, error) {
	if fields := unsupportedDynamicDagFields(req); len(fields) > 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("dynamic dags do not support %s", strings.Join(fields, ", ")))
	}

	taken, err := a.repov2.Configs().NameTakenByOther(ctx, tenant.ID, repov2.DefaultNamespace, req.Name)

	if err != nil {
		return nil, err
	}

	if taken {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("the name %q belongs to a workflow that is not a dynamic dag", req.Name))
	}

	created, err := a.putWorkflowV2(ctx, tenant, req)

	if err != nil {
		return nil, err
	}

	versionID, err := uuid.Parse(created.Id)

	if err != nil {
		return nil, err
	}

	request, err := proto.Marshal(req)

	if err != nil {
		return nil, err
	}

	if err := a.repov2.Configs().SetDynamicDAG(ctx, versionID, request); err != nil {
		return nil, fmt.Errorf("could not keep the dynamic dag's request: %w", err)
	}

	return &contracts.DynamicDag{Dag: req, WorkflowId: created.WorkflowId, WorkflowVersionId: created.Id}, nil
}

func (a *AdminServiceImpl) getDynamicDagV2(ctx context.Context, req *contracts.GetDynamicDagRequest) (*contracts.DynamicDag, error) {
	versionID, err := uuid.Parse(req.WorkflowId)

	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid workflow id"))
	}

	request, err := a.repov2.Configs().DynamicDAG(ctx, versionID)

	if err != nil {
		return nil, err
	}

	if request == nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("dynamic dag not found"))
	}

	var dag contracts.CreateWorkflowVersionRequest

	if err := proto.Unmarshal(request, &dag); err != nil {
		return nil, err
	}

	return &contracts.DynamicDag{Dag: &dag, WorkflowId: req.WorkflowId, WorkflowVersionId: req.WorkflowId}, nil
}

// validateResourceName is the rule of the hatchet_resource_id domain (sql/schema/v2.sql) applied to a
// name the request sends, so a bad name is an InvalidArgument and not a constraint error: v1's
// hatchetName alphabet, at most 255 bytes. '/' is the engine's separator in a DAG step's definition
// name ("<dag>/<readable id>") and is refused in a name the user sends.
func validateResourceName(what, name string) error {
	if name == "" || len(name) > 255 || !validator.NameRegex.MatchString(name) {
		return fmt.Errorf("%s %q must be 1 to 255 characters of letters, digits, '.', '-' and '_'", what, name)
	}

	return nil
}

func putTaskConfigOpts(req *contracts.CreateWorkflowVersionRequest) (*repov2.PutTaskConfigOpts, error) {
	if len(req.Tasks) == 0 {
		return nil, errors.New("a workflow needs at least one task")
	}

	if err := validateResourceName("workflow name", req.Name); err != nil {
		return nil, err
	}

	// a step's definition is named "<dag>/<readable id>" and takes the same domain
	for _, task := range req.Tasks {
		if len(req.Name)+1+len(task.ReadableId) > 255 {
			return nil, fmt.Errorf("workflow name %q and task readable id %q are too long together: at most 254 characters", req.Name, task.ReadableId)
		}
	}

	// the checksum is of the request as sent; an unchanged registration writes nothing
	requestBytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(req)

	if err != nil {
		return nil, err
	}

	opts := &repov2.PutTaskConfigOpts{
		Name:            req.Name,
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
		if *req.DefaultPriority < 1 || *req.DefaultPriority > 3 {
			return nil, fmt.Errorf("default priority must be between 1 and 3, got %d", *req.DefaultPriority)
		}

		opts.DefaultPriority = *req.DefaultPriority
	}

	if req.Sticky != nil {
		opts.Sticky = sqlcv2.V2StickyStrategy(req.Sticky.String())
	}

	if req.Idempotency != nil {
		if opts.Idempotency, err = idempotencyOpts(req.Idempotency); err != nil {
			return nil, err
		}
	}

	// the workflow's strategies come first, in position order: the legacy single one, then the array,
	// as the v1 handler orders them
	var concurrency []*contracts.Concurrency

	if req.Concurrency != nil {
		concurrency = append(concurrency, req.Concurrency)
	}

	concurrency = append(concurrency, req.ConcurrencyArr...)

	// "/" separates a DAG's name from its steps' in the definitions a registration writes, so a
	// name holding one could name another DAG's step outside that DAG's lock
	if strings.Contains(req.Name, "/") {
		return nil, fmt.Errorf("the workflow name %q cannot contain '/'", req.Name)
	}

	readableIDs, err := validateTasks(req.Tasks)

	if err != nil {
		return nil, err
	}

	// a single task is its own root row; anything else is a DAG with step rows. A task with
	// conditions is a DAG's only step: the run waits on them before the task is created.
	if len(req.Tasks) == 1 && req.OnFailureTask == nil && !hasConditions(req.Tasks[0]) {
		task := req.Tasks[0]

		if opts.TaskConfigOpts, err = taskConfigOpts(task, append(concurrency, task.Concurrency...), opts); err != nil {
			return nil, err
		}

		return opts, nil
	}

	if opts.Concurrency, err = concurrencyOpts(concurrency, opts); err != nil {
		return nil, err
	}

	for _, task := range req.Tasks {
		taskOpts, err := taskConfigOpts(task, task.Concurrency, opts)

		if err != nil {
			return nil, err
		}

		opts.Steps = append(opts.Steps, repov2.StepOpts{ReadableID: task.ReadableId, Parents: task.Parents, TaskConfigOpts: taskOpts})
	}

	if req.OnFailureTask != nil {
		if req.OnFailureTask.ReadableId == "" || readableIDs[req.OnFailureTask.ReadableId] {
			return nil, errors.New("the on-failure task needs a readable id of its own")
		}

		taskOpts, err := taskConfigOpts(req.OnFailureTask, req.OnFailureTask.Concurrency, opts)

		if err != nil {
			return nil, err
		}

		opts.OnFailure = &repov2.StepOpts{ReadableID: req.OnFailureTask.ReadableId, TaskConfigOpts: taskOpts}
	}

	return opts, nil
}

// validateTasks checks that every task has its own readable id, that parents name tasks of the
// workflow and that the parent graph has no cycle; it returns the set of readable ids.
func validateTasks(tasks []*contracts.CreateTaskOpts) (map[string]bool, error) {
	readableIDs := make(map[string]bool, len(tasks))

	for _, task := range tasks {
		if err := validateResourceName("task readable id", task.ReadableId); err != nil {
			return nil, err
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

// taskConfigOpts maps one task of the request to its row's execution columns and policy rows;
// concurrency is the task's strategies in position order.
func taskConfigOpts(task *contracts.CreateTaskOpts, concurrency []*contracts.Concurrency, put *repov2.PutTaskConfigOpts) (repov2.TaskConfigOpts, error) {
	action, err := types.ParseActionID(task.Action)

	if err != nil {
		return repov2.TaskConfigOpts{}, err
	}

	opts := repov2.TaskConfigOpts{
		ActionID:         action.String(),
		IsDurable:        task.IsDurable,
		ScheduleTimeout:  5 * time.Minute,
		ExecutionTimeout: 60 * time.Second,
		Retries:          task.Retries,
		MaxReassignments: task.MaxReassignmentsAllowed,
		SlotRequests:     task.SlotRequests,
	}

	// the slot types are resource names (the column's domain); a request of no units is refused
	// here, where the message names the task, before the writer and the table's CHECK do
	for slotType, units := range task.SlotRequests {
		if err := validateResourceName("slot type", slotType); err != nil {
			return opts, fmt.Errorf("task %q: %w", task.ReadableId, err)
		}

		if units <= 0 {
			return opts, fmt.Errorf("task %q requests %d units of slot type %q: a slot request must be a positive number of units", task.ReadableId, units, slotType)
		}
	}

	if task.Timeout != "" {
		if opts.ExecutionTimeout, err = time.ParseDuration(task.Timeout); err != nil {
			return opts, fmt.Errorf("invalid timeout %q: %w", task.Timeout, err)
		}
	}

	if task.ScheduleTimeout != nil && *task.ScheduleTimeout != "" {
		if opts.ScheduleTimeout, err = time.ParseDuration(*task.ScheduleTimeout); err != nil {
			return opts, fmt.Errorf("invalid schedule timeout %q: %w", *task.ScheduleTimeout, err)
		}
	}

	if task.BackoffFactor != nil {
		factor := float64(*task.BackoffFactor)
		opts.RetryBackoffFactor = &factor
	}

	if task.BackoffMaxSeconds != nil {
		maxBackoff := time.Duration(*task.BackoffMaxSeconds) * time.Second
		opts.RetryMaxBackoff = &maxBackoff
	}

	if task.Batch != nil {
		// the v1 handler's defaults: one second, one group, 100 runs per group
		maxInterval, groupKey, groupMaxRuns := time.Second, "'default'", int32(100)

		if task.Batch.BatchMaxIntervalMs != nil {
			maxInterval = time.Duration(*task.Batch.BatchMaxIntervalMs) * time.Millisecond
		}

		if task.Batch.BatchGroupKey != nil && *task.Batch.BatchGroupKey != "" {
			groupKey = *task.Batch.BatchGroupKey
		}

		if task.Batch.BatchGroupMaxRuns != nil {
			groupMaxRuns = *task.Batch.BatchGroupMaxRuns
		}

		opts.Batch = &repov2.BatchOpts{MaxSize: task.Batch.BatchMaxSize, MaxInterval: &maxInterval, GroupKey: &groupKey, GroupMaxRuns: &groupMaxRuns}

		if task.Batch.BroadcastOutput != nil {
			opts.Batch.BroadcastOutput = *task.Batch.BroadcastOutput
		}
	}

	if opts.Concurrency, err = concurrencyOpts(concurrency, put); err != nil {
		return opts, err
	}

	for _, limit := range task.RateLimits {
		if limit.Key == "" {
			return opts, fmt.Errorf("a rate limit of task %q has no key", task.ReadableId)
		}

		rateLimit := repov2.RateLimitOpts{Key: limit.Key, KeyExpression: limit.KeyExpr, Units: 1, UnitsExpression: limit.UnitsExpr, LimitExpression: limit.LimitValuesExpr}

		if limit.Units != nil {
			rateLimit.Units = *limit.Units
		}

		if limit.Duration != nil {
			duration := limit.Duration.String()
			rateLimit.Duration = &duration
		}

		opts.RateLimits = append(opts.RateLimits, rateLimit)
	}

	for key, label := range task.WorkerLabels {
		if label == nil || (label.StrValue == nil) == (label.IntValue == nil) {
			return opts, fmt.Errorf("worker label %q of task %q needs exactly one of a string and an integer value", key, task.ReadableId)
		}

		desired := repov2.DesiredWorkerLabelOpts{Key: key, StrValue: label.StrValue, IntValue: label.IntValue, Comparator: sqlcv2.V2WorkerLabelComparatorEQUAL, Weight: 100}

		if label.Required != nil {
			desired.Required = *label.Required
		}

		if label.Weight != nil {
			desired.Weight = *label.Weight
		}

		if label.Comparator != nil {
			desired.Comparator = sqlcv2.V2WorkerLabelComparator(label.Comparator.String())

			if !desired.Comparator.Valid() {
				return opts, fmt.Errorf("worker label %q of task %q has an unknown comparator %s", key, task.ReadableId, label.Comparator)
			}
		}

		opts.DesiredWorkerLabels = append(opts.DesiredWorkerLabels, desired)
	}

	if opts.WaitConditions, err = waitConditionOpts(task); err != nil {
		return opts, err
	}

	return opts, nil
}

// concurrencyOpts maps strategies, in position order, to concurrency rows; a tenant-scoped strategy
// is written to put.SharedStrategies and referenced by name.
func concurrencyOpts(concurrency []*contracts.Concurrency, put *repov2.PutTaskConfigOpts) ([]repov2.ConcurrencyOpts, error) {
	opts := make([]repov2.ConcurrencyOpts, 0, len(concurrency))

	for _, c := range concurrency {
		if c.Expression == "" {
			return nil, errors.New("CEL expression is required for concurrency")
		}

		strategy := sqlcv2.V2ConcurrencyLimitStrategyCANCELINPROGRESS

		if c.LimitStrategy != nil {
			strategy = sqlcv2.V2ConcurrencyLimitStrategy(c.LimitStrategy.String())

			if !strategy.Valid() {
				return nil, fmt.Errorf("concurrency limit strategy %s is not supported", c.LimitStrategy)
			}
		}

		// the limit defaults to 1 unless an expression computes it per group
		maxRuns := c.MaxRuns

		if maxRuns == nil && c.MaxRunsExpression == nil {
			maxRuns = proto.Int32(1)
		}

		if c.IsTenantScoped != nil && *c.IsTenantScoped {
			if c.Name == nil || *c.Name == "" {
				return nil, errors.New("a name is required for tenant-scoped concurrency")
			}

			shared := repov2.SharedConcurrencyStrategyOpts{Name: *c.Name, Strategy: strategy, Expression: c.Expression, MaxRuns: 1, MaxRunsExpression: c.MaxRunsExpression}

			if maxRuns != nil {
				shared.MaxRuns = *maxRuns
			}

			put.SharedStrategies = append(put.SharedStrategies, shared)
			opts = append(opts, repov2.ConcurrencyOpts{SharedStrategyName: c.Name})

			continue
		}

		opts = append(opts, repov2.ConcurrencyOpts{Strategy: &strategy, Expression: c.Expression, MaxRuns: maxRuns, MaxRunsExpression: c.MaxRunsExpression})
	}

	return opts, nil
}

// waitConditionOpts maps the task's conditions to wait condition rows: user events, then sleeps,
// then parent overrides, as the v1 handler orders them.
func hasConditions(task *contracts.CreateTaskOpts) bool {
	c := task.Conditions

	return c != nil && len(c.SleepConditions)+len(c.UserEventConditions)+len(c.ParentOverrideConditions) > 0
}

func waitConditionOpts(task *contracts.CreateTaskOpts) ([]repov2.WaitConditionOpts, error) {
	if task.Conditions == nil {
		return nil, nil
	}

	var opts []repov2.WaitConditionOpts

	base := func(kind sqlcv2.V2TaskVersionWaitKind, b *contracts.BaseMatchCondition) (repov2.WaitConditionOpts, error) {
		if b == nil {
			return repov2.WaitConditionOpts{}, fmt.Errorf("a %s condition of task %q has no base", kind, task.ReadableId)
		}

		cond := repov2.WaitConditionOpts{Kind: kind, ReadableDataKey: b.ReadableDataKey, Action: sqlcv2.V2WaitAction(b.Action.String()), OrGroupID: uuid.New()}

		if !cond.Action.Valid() {
			return cond, fmt.Errorf("a %s condition of task %q has an unknown action %s", kind, task.ReadableId, b.Action)
		}

		if b.OrGroupId != "" && b.OrGroupId != uuid.Nil.String() {
			var err error

			if cond.OrGroupID, err = uuid.Parse(b.OrGroupId); err != nil {
				return cond, fmt.Errorf("a %s condition of task %q has an invalid or group id: %w", kind, task.ReadableId, err)
			}
		}

		if b.Expression != "" {
			cond.Expression = &b.Expression
		}

		return cond, nil
	}

	for _, c := range task.Conditions.UserEventConditions {
		cond, err := base(sqlcv2.V2TaskVersionWaitKindUSEREVENT, c.Base)

		if err != nil {
			return nil, err
		}

		cond.EventKey = &c.UserEventKey
		opts = append(opts, cond)
	}

	for _, c := range task.Conditions.SleepConditions {
		cond, err := base(sqlcv2.V2TaskVersionWaitKindSLEEP, c.Base)

		if err != nil {
			return nil, err
		}

		sleepFor, err := time.ParseDuration(c.SleepFor)

		if err != nil {
			return nil, fmt.Errorf("a sleep condition of task %q has an invalid duration %q: %w", task.ReadableId, c.SleepFor, err)
		}

		cond.SleepDuration, cond.Expression = &sleepFor, nil
		opts = append(opts, cond)
	}

	for _, c := range task.Conditions.ParentOverrideConditions {
		cond, err := base(sqlcv2.V2TaskVersionWaitKindPARENTOVERRIDE, c.Base)

		if err != nil {
			return nil, err
		}

		cond.ReadableDataKey, cond.ParentReadableID = c.ParentReadableId, &c.ParentReadableId
		opts = append(opts, cond)
	}

	return opts, nil
}

func idempotencyOpts(i *contracts.IdempotencyConfig) (*repov2.IdempotencyOpts, error) {
	if i.Expression == "" {
		return nil, errors.New("a CEL expression is required for idempotency")
	}

	// v1 requires the TTL under both methods (IdempotencyConfig.TTLMs, min=1): without one a TTL
	// key would never lapse
	if i.TtlMs <= 0 {
		return nil, errors.New("a positive TTL is required for idempotency")
	}

	ttl := time.Duration(i.TtlMs) * time.Millisecond
	opts := &repov2.IdempotencyOpts{KeyExpression: i.Expression, KeyTTL: &ttl, Method: sqlcv2.V2IdempotencyMethodTTL}

	if i.Method != nil {
		opts.Method = sqlcv2.V2IdempotencyMethod(i.Method.String())

		if !opts.Method.Valid() {
			return nil, fmt.Errorf("idempotency method %s is not supported", i.Method)
		}
	}

	return opts, nil
}

func (a *AdminServiceV2) CancelTasks(ctx context.Context, req *contracts.CancelTasksRequest) (*contracts.CancelTasksResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return a.cancelTasksV2(ctx, tenant, req)
}

func (a *AdminServiceV2) ReplayTasks(ctx context.Context, req *contracts.ReplayTasksRequest) (*contracts.ReplayTasksResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return a.replayTasksV2(ctx, tenant, req)
}

func (a *AdminServiceV2) TriggerWorkflowRun(ctx context.Context, req *contracts.TriggerWorkflowRunRequest) (*contracts.TriggerWorkflowRunResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return a.triggerWorkflowRunV2(ctx, tenant, req)
}

func (a *AdminServiceV2) BranchDurableTask(ctx context.Context, req *contracts.BranchDurableTaskRequest) (*contracts.BranchDurableTaskResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return a.branchDurableTaskV2(ctx, tenant, req)
}

func (a *AdminServiceV2) GetRunDetails(ctx context.Context, req *contracts.GetRunDetailsRequest) (*contracts.GetRunDetailsResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return a.getRunDetailsV2(ctx, tenant, req)
}

func (a *AdminServiceV2) CreateDynamicDag(ctx context.Context, req *contracts.CreateWorkflowVersionRequest) (*contracts.DynamicDag, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return a.createDynamicDagV2(ctx, tenant, req)
}

func (a *AdminServiceV2) GetDynamicDag(ctx context.Context, req *contracts.GetDynamicDagRequest) (*contracts.DynamicDag, error) {
	return a.getDynamicDagV2(ctx, req)
}

func (a *AdminServiceV2) PutWorkflow(ctx context.Context, req *contracts.CreateWorkflowVersionRequest) (*contracts.CreateWorkflowVersionResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return a.putWorkflowV2(ctx, tenant, req)
}
