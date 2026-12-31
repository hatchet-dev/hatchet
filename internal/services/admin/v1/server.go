package v1

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/hatchet-dev/hatchet/internal/enumerables"
	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/internal/operator/bulkrunactions"
	"github.com/hatchet-dev/hatchet/internal/services/controllers/task/trigger"
	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/internal/services/shared/routing"
	runtoken "github.com/hatchet-dev/hatchet/internal/services/shared/runtoken"
	tasktypes "github.com/hatchet-dev/hatchet/internal/services/shared/tasktypes/v1"
	"github.com/hatchet-dev/hatchet/internal/statusutils"
	"github.com/hatchet-dev/hatchet/pkg/analytics"
	pkgauthz "github.com/hatchet-dev/hatchet/pkg/auth/authz"
	"github.com/hatchet-dev/hatchet/pkg/client/types"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"

	schedulingv1 "github.com/hatchet-dev/hatchet/pkg/scheduling/v1"
)

func (a *AdminServiceImpl) CancelTasks(ctx context.Context, req *contracts.CancelTasksRequest) (*contracts.CancelTasksResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	if routing.IsV2(ctx) {
		return a.v2.CancelTasks(ctx, tenant.ID, req)
	}

	// FIXME-ANALYTICS: Count number of tasks cancelled
	a.analytics.Count(ctx, analytics.TaskRun, analytics.Cancel)

	externalIds, err := parseRunExternalIds(req.ExternalIds)

	if err != nil {
		return nil, err
	}

	if len(externalIds) != 0 && req.Filter != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("cannot provide both external ids and filter"))
	}

	if req.Filter != nil {
		bulkActionRunExternalId, err := a.triggerBulkRunAction(ctx, tenant.ID, v1.BulkCancelWorkflowName, req.Filter)

		if err != nil {
			return nil, err
		}

		matchingRunExternalIds := a.listRunsMatchingFilterForResponse(ctx, tenant.ID, req.Filter, maxRunsCancelledByFilterInResponse)

		return &contracts.CancelTasksResponse{
			CancelledTasks:          enumerables.Map(matchingRunExternalIds, uuid.UUID.String),
			BulkActionRunExternalId: new(bulkActionRunExternalId.String()),
		}, nil
	}

	if _, err := a.cancelRunsByExternalIds(ctx, tenant.ID, externalIds, false); err != nil {
		return nil, err
	}

	return &contracts.CancelTasksResponse{
		CancelledTasks: enumerables.Map(externalIds, uuid.UUID.String),
	}, nil
}

func (a *AdminServiceImpl) ReplayTasks(ctx context.Context, req *contracts.ReplayTasksRequest) (*contracts.ReplayTasksResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	if routing.IsV2(ctx) {
		return a.v2.ReplayTasks(ctx, tenant.ID, req)
	}

	// FIXME-ANALYTICS: Count number of tasks replayed
	a.analytics.Count(ctx, analytics.TaskRun, analytics.Replay)

	externalIds, err := parseRunExternalIds(req.ExternalIds)

	if err != nil {
		return nil, err
	}

	if len(externalIds) != 0 && req.Filter != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("cannot provide both external ids and filter"))
	}

	if req.Filter != nil {
		bulkActionRunExternalId, err := a.triggerBulkRunAction(ctx, tenant.ID, v1.BulkReplayWorkflowName, req.Filter)

		if err != nil {
			return nil, err
		}

		matchingRunExternalIds := a.listRunsMatchingFilterForResponse(ctx, tenant.ID, req.Filter, maxRunsReplayedByFilterInResponse)

		return &contracts.ReplayTasksResponse{
			ReplayedTasks:           enumerables.Map(matchingRunExternalIds, uuid.UUID.String),
			BulkActionRunExternalId: new(bulkActionRunExternalId.String()),
		}, nil
	}

	replayedTaskExternalIds, err := a.replayRunsByExternalIds(ctx, tenant.ID, externalIds, false)

	if err != nil {
		return nil, err
	}

	return &contracts.ReplayTasksResponse{
		ReplayedTasks: replayedTaskExternalIds,
	}, nil
}

const (
	maxRunsCancelledByFilterInResponse = 20000
	maxRunsReplayedByFilterInResponse  = 1000

	listRunsForResponseTimeout = 5 * time.Second
)

// listRunsMatchingFilterForResponse only logs errors, because the bulk action is already triggered when it is called,
// and failing the request would tell the caller that nothing is being cancelled or replayed.
func (a *AdminServiceImpl) listRunsMatchingFilterForResponse(ctx context.Context, tenantId uuid.UUID, filter *contracts.TasksFilter, limit int) []uuid.UUID {
	ctx, cancel := context.WithTimeout(ctx, listRunsForResponseTimeout)
	defer cancel()

	externalIds, _, err := a.ListRunsMatchingFilter(ctx, tenantId, filter, nil, limit)

	if err != nil {
		a.l.Warn().Ctx(ctx).Err(err).Msg("could not list runs matching the bulk action filter, responding without their ids")
		return nil
	}

	return externalIds
}

func (a *AdminServiceImpl) ReplayRunsByExternalIds(ctx context.Context, tenantId uuid.UUID, externalIds []uuid.UUID) error {
	_, err := a.replayRunsByExternalIds(ctx, tenantId, externalIds, true)

	return err
}

func (a *AdminServiceImpl) CancelRunsByExternalIds(ctx context.Context, tenantId uuid.UUID, externalIds []uuid.UUID) (*uuid.UUID, error) {
	return a.cancelRunsByExternalIds(ctx, tenantId, externalIds, true)
}

// A bulk action whose filter matches bulk action runs would cancel itself, or repeat an earlier bulk action.
func filterOutBulkRunActionTasks(tasks []*sqlcv1.FlattenExternalIdsRow) []*sqlcv1.FlattenExternalIdsRow {
	return enumerables.Filter(tasks, func(task *sqlcv1.FlattenExternalIdsRow) bool {
		return !slices.Contains(v1.BulkRunActionIds, task.ActionID)
	})
}

// triggerBulkRunAction returns the external id of the run that acts on the filter, which is an earlier run when
// one with the same filter has not finished.
func (a *AdminServiceImpl) triggerBulkRunAction(
	ctx context.Context,
	tenantId uuid.UUID,
	workflowName string,
	filter *contracts.TasksFilter,
) (uuid.UUID, error) {
	if _, err := listWorkflowRunOptsFromTasksFilter(filter); err != nil {
		return uuid.Nil, err
	}

	now := time.Now()
	isUntilNow := filter.Until == nil || filter.Until.AsTime().After(now)

	if isUntilNow {
		// Two requests for the runs until now have to get the same idempotency key.
		filter.Until = nil
	}

	filterForIdempotencyKey, err := proto.MarshalOptions{Deterministic: true}.Marshal(filter)

	if err != nil {
		return uuid.Nil, fmt.Errorf("could not marshal filter: %w", err)
	}

	if isUntilNow {
		filter.Until = timestamppb.New(now)
	}

	marshalledFilter, err := protojson.Marshal(filter)

	if err != nil {
		return uuid.Nil, fmt.Errorf("could not marshal filter: %w", err)
	}

	data, err := json.Marshal(bulkrunactions.Input{
		Filter: marshalledFilter,
		// Idempotency keys are unique per tenant, not per workflow.
		FilterIdempotencyKey: fmt.Sprintf("%s:%x", workflowName, sha256.Sum256(filterForIdempotencyKey)),
	})

	if err != nil {
		return uuid.Nil, fmt.Errorf("could not marshal bulk run action input: %w", err)
	}

	_, err = a.repo.Operators().UpsertOperator(ctx, tenantId, v1.UpsertOperatorOpts{
		Name:           bulkrunactions.OperatorName,
		Kind:           sqlcv1.V1OperatorKindBULKRUNACTIONS,
		LeasingManager: sqlcv1.V1OperatorLeasingManagerDISPATCHER,
	})

	if err != nil {
		return uuid.Nil, fmt.Errorf("could not upsert bulk run actions operator: %w", err)
	}

	if _, err := a.putWorkflow(ctx, bulkrunactions.WorkflowVersion(workflowName), false); err != nil {
		return uuid.Nil, fmt.Errorf("could not register workflow %s: %w", workflowName, err)
	}

	opt := &v1.WorkflowNameTriggerOpts{
		TriggerTaskData: &v1.TriggerTaskData{
			WorkflowName:       workflowName,
			Data:               data,
			IsExemptFromLimits: true,
		},
	}

	if err := a.generateExternalIds(ctx, tenantId, []*v1.WorkflowNameTriggerOpts{opt}); err != nil {
		return uuid.Nil, fmt.Errorf("could not generate external ids: %w", err)
	}

	idempotencyCollisions, err := a.ingest(ctx, tenantId, opt)

	if err != nil {
		return uuid.Nil, fmt.Errorf("could not trigger %s: %w", workflowName, err)
	}

	if len(idempotencyCollisions) > 0 {
		a.l.Info().Ctx(ctx).
			Str("tenant_id", tenantId.String()).
			Str("workflow_name", workflowName).
			Str("task_run_external_id", idempotencyCollisions[0].ExistingExternalId.String()).
			Msg("bulk run action with the same filter is already queued or running")

		return idempotencyCollisions[0].ExistingExternalId, nil
	}

	a.l.Info().Ctx(ctx).
		Str("tenant_id", tenantId.String()).
		Str("workflow_name", workflowName).
		Str("task_run_external_id", opt.ExternalId.String()).
		Msg("triggered bulk run action")

	return opt.ExternalId, nil
}

func parseRunExternalIds(ids []string) ([]uuid.UUID, error) {
	externalIds := make([]uuid.UUID, len(ids))

	for i, idStr := range ids {
		id, err := uuid.Parse(idStr)

		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid external id"))
		}

		externalIds[i] = id
	}

	return externalIds, nil
}

func listWorkflowRunOptsFromTasksFilter(filter *contracts.TasksFilter) (v1.ListWorkflowRunOpts, error) {
	runningFilter := v1.RunningStatusFilterAll

	switch filter.RunningFilter {
	case contracts.RunningFilter_RUNNING_FILTER_ALL:
	case contracts.RunningFilter_RUNNING_FILTER_ON_WORKER:
		runningFilter = v1.RunningStatusFilterOnWorker
	case contracts.RunningFilter_RUNNING_FILTER_EVICTED:
		runningFilter = v1.RunningStatusFilterEvicted
	default:
		return v1.ListWorkflowRunOpts{}, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid running filter: %s", filter.RunningFilter))
	}

	statuses, err := v1.ReadableStatusesForFilter(filter.Statuses, runningFilter)

	if err != nil {
		return v1.ListWorkflowRunOpts{}, connect.NewError(connect.CodeInvalidArgument, err)
	}

	workflowIds := make([]uuid.UUID, len(filter.WorkflowIds))

	for i, id := range filter.WorkflowIds {
		workflowIds[i], err = uuid.Parse(id)

		if err != nil {
			return v1.ListWorkflowRunOpts{}, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid workflow id"))
		}
	}

	var until *time.Time

	if filter.Until != nil {
		t := filter.Until.AsTime()
		until = &t
	}

	var additionalMetadataFilters map[string]interface{}

	if len(filter.AdditionalMetadata) > 0 {
		additionalMetadataFilters = make(map[string]interface{})

		for _, v := range filter.AdditionalMetadata {
			key, value, found := strings.Cut(v, ":")

			if !found {
				return v1.ListWorkflowRunOpts{}, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid additional metadata filter: %s", v))
			}

			additionalMetadataFilters[key] = value
		}
	}

	additionalMetadataOperator := v1.AdditionalMetadataOperatorOr

	switch filter.AdditionalMetadataOperator {
	case contracts.AdditionalMetadataOperator_ADDITIONAL_METADATA_OPERATOR_OR:
	case contracts.AdditionalMetadataOperator_ADDITIONAL_METADATA_OPERATOR_AND:
		additionalMetadataOperator = v1.AdditionalMetadataOperatorAnd
	default:
		return v1.ListWorkflowRunOpts{}, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid additional metadata operator: %s", filter.AdditionalMetadataOperator))
	}

	var idempotencyKeys *[]string

	if len(filter.IdempotencyKeys) > 0 {
		idempotencyKeys = &filter.IdempotencyKeys
	}

	return v1.ListWorkflowRunOpts{
		CreatedAfter:               filter.Since.AsTime(),
		FinishedBefore:             until,
		Statuses:                   statuses,
		WorkflowIds:                workflowIds,
		AdditionalMetadata:         additionalMetadataFilters,
		AdditionalMetadataOperator: additionalMetadataOperator,
		IdempotencyKeys:            idempotencyKeys,
		IncludePayloads:            false,
	}, nil
}

func (a *AdminServiceImpl) ListRunsMatchingFilter(
	ctx context.Context,
	tenantId uuid.UUID,
	filter *contracts.TasksFilter,
	listedAfterRun *v1.IdInsertedAt,
	limit int,
) ([]uuid.UUID, *v1.IdInsertedAt, error) {
	opts, err := listWorkflowRunOptsFromTasksFilter(filter)

	if err != nil {
		return nil, nil, err
	}

	opts.Limit = int64(limit)
	opts.ListedAfterRun = listedAfterRun

	runs, err := a.repo.OLAP().ListWorkflowRunIds(ctx, tenantId, opts)

	if err != nil {
		return nil, nil, err
	}

	if len(runs) == 0 {
		return nil, nil, nil
	}

	lastListedRun := runs[len(runs)-1]

	externalIds := enumerables.Map(runs, func(run *sqlcv1.FetchWorkflowRunIdsRow) uuid.UUID {
		return run.ExternalID
	})

	return externalIds, &v1.IdInsertedAt{ID: lastListedRun.ID, InsertedAtUnixMicros: lastListedRun.InsertedAt.Time.UnixMicro()}, nil
}

func (a *AdminServiceImpl) cancelRunsByExternalIds(ctx context.Context, tenantId uuid.UUID, externalIds []uuid.UUID, excludeBulkRunActions bool) (*uuid.UUID, error) {
	tasks, err := a.repo.Tasks().FlattenExternalIds(ctx, tenantId, externalIds)

	if err != nil {
		return nil, err
	}

	if excludeBulkRunActions {
		tasks = filterOutBulkRunActionTasks(tasks)
	}

	if len(tasks) == 0 {
		return nil, nil
	}

	tasksToCancel := []v1.TaskIdInsertedAtRetryCount{}

	for _, task := range tasks {
		tasksToCancel = append(tasksToCancel, v1.TaskIdInsertedAtRetryCount{
			Id:         task.ID,
			InsertedAt: task.InsertedAt,
			RetryCount: task.RetryCount,
		})
	}

	toCancel := tasktypes.CancelTasksPayload{
		Tasks: tasksToCancel,
	}

	msg, err := msgqueue.NewTenantMessage(
		tenantId,
		msgqueue.MsgIDCancelTasks,
		false,
		true,
		toCancel,
	)

	if err != nil {
		return nil, err
	}

	if err := a.mq.SendMessage(ctx, msgqueue.TASK_PROCESSING_QUEUE, msg); err != nil {
		return nil, err
	}

	return &tasks[len(tasks)-1].WorkflowRunExternalID, nil
}

func (a *AdminServiceImpl) HasRunFinished(ctx context.Context, tenantId uuid.UUID, externalId uuid.UUID) (bool, error) {
	finished, err := a.repo.Tasks().ListFinalizedWorkflowRuns(ctx, tenantId, []uuid.UUID{externalId})

	return len(finished) > 0, err
}

func (a *AdminServiceImpl) replayRunsByExternalIds(ctx context.Context, tenantId uuid.UUID, externalIds []uuid.UUID, excludeBulkRunActions bool) ([]string, error) {
	tasksToReplay := []tasktypes.TaskIdInsertedAtRetryCountWithExternalId{}

	tasks, err := a.repo.Tasks().FlattenExternalIds(ctx, tenantId, externalIds)

	if err != nil {
		return nil, err
	}

	if excludeBulkRunActions {
		tasks = filterOutBulkRunActionTasks(tasks)
	}

	wholeRunOrchestrators := make(map[uuid.UUID]bool)
	replayableTasks := make([]*sqlcv1.FlattenExternalIdsRow, 0, len(tasks))

	for _, task := range tasks {
		if !task.IsDagOrchestrator {
			replayableTasks = append(replayableTasks, task)
			continue
		}

		wholeRunOrchestrators[task.ExternalID] = true

		// a whole-run replay forces every step of the DAG to re-run
		childExternalIds, err := a.repo.Tasks().ListDurableOrchestratorChildExternalIds(ctx, tenantId, task.ExternalID)

		if err != nil {
			return nil, fmt.Errorf("failed to list orchestrator children for replay: %w", err)
		}

		branch, err := a.repo.DurableEvents().HandleBranchForDAGReplay(ctx, tenantId, task, childExternalIds)

		if err != nil {
			return nil, fmt.Errorf("failed to branch durable task for replay: %w", err)
		}

		if branch != nil && branch.TaskCannotBeReplayed {
			continue
		}

		replayableTasks = append(replayableTasks, task)
	}

	tasks, err = a.handleOperatorDAGStepReplays(ctx, tenantId, replayableTasks, wholeRunOrchestrators)

	if err != nil {
		return nil, err
	}

	// Deduplicate based on TaskIdInsertedAtRetryCountWithExternalId
	existingReplays := make(map[tasktypes.TaskIdInsertedAtRetryCountWithExternalId]bool)

	for _, task := range tasks {
		record := tasktypes.TaskIdInsertedAtRetryCountWithExternalId{
			TaskIdInsertedAtRetryCount: v1.TaskIdInsertedAtRetryCount{
				Id:         task.ID,
				InsertedAt: task.InsertedAt,
				RetryCount: task.RetryCount,
			},
			WorkflowRunExternalId: task.WorkflowRunID,
			TaskExternalId:        task.ExternalID,
		}

		if _, exists := existingReplays[record]; exists {
			continue
		}

		existingReplays[record] = true
		tasksToReplay = append(tasksToReplay, record)
	}

	workflowRunIdToTasksToReplay := make(map[uuid.UUID][]tasktypes.TaskIdInsertedAtRetryCountWithExternalId)
	for _, item := range tasksToReplay {
		workflowRunIdToTasksToReplay[item.WorkflowRunExternalId] = append(
			workflowRunIdToTasksToReplay[item.WorkflowRunExternalId],
			item,
		)
	}

	var batches [][]tasktypes.TaskIdInsertedAtRetryCountWithExternalId
	var currentBatch []tasktypes.TaskIdInsertedAtRetryCountWithExternalId
	batchSize := 100

	for _, tasksForWorkflowRun := range workflowRunIdToTasksToReplay {
		if len(currentBatch) > 0 && len(currentBatch)+len(tasksForWorkflowRun) > batchSize {
			// If the current batch would exceed the batch size if we added the current workflow run's tasks,
			// we "finalize" the batch and start a new one
			batches = append(batches, currentBatch)
			currentBatch = nil
		}

		if len(tasksForWorkflowRun) > batchSize {
			// If the current workflow run's task count exceeds the batch size on its own,
			// we let it be its own batch
			batches = append(batches, tasksForWorkflowRun)
		} else {
			// Otherwise, add it to the current batch
			currentBatch = append(currentBatch, tasksForWorkflowRun...)
		}
	}

	if len(currentBatch) > 0 {
		// Last case to handle - add the last batch if it has any tasks
		batches = append(batches, currentBatch)
	}

	replayedIds := make([]string, 0)

	for _, batch := range batches {
		// send the payload to the tasks controller, and send the list of tasks back to the client
		toReplay := tasktypes.ReplayTasksPayload{
			Tasks: batch,
		}

		msg, err := msgqueue.NewTenantMessage(
			tenantId,
			msgqueue.MsgIDReplayTasks,
			false,
			true,
			toReplay,
		)

		if err != nil {
			return nil, err
		}

		err = a.mq.SendMessage(ctx, msgqueue.TASK_PROCESSING_QUEUE, msg)

		if err != nil {
			return nil, err
		}

		for _, task := range batch {
			replayedIds = append(replayedIds, task.TaskExternalId.String())
		}

		time.Sleep(200 * time.Millisecond)
	}

	return replayedIds, nil
}

// handleOperatorDAGStepReplays rewrites the replay set for selected steps of operator-managed
// DAGs: resetting a child task alone would never re-trigger its descendants, so the orchestrator's
// log is branched with the selected children as the forced-replay set and the orchestrator
// replaces them in the replay batch.
func (a *AdminServiceImpl) handleOperatorDAGStepReplays(
	ctx context.Context,
	tenantId uuid.UUID,
	tasks []*sqlcv1.FlattenExternalIdsRow,
	wholeRunOrchestrators map[uuid.UUID]bool,
) ([]*sqlcv1.FlattenExternalIdsRow, error) {
	parentExternalIds := make([]uuid.UUID, 0)
	seenParents := make(map[uuid.UUID]bool)

	for _, task := range tasks {
		if task.IsDagOrchestrator || task.ParentTaskExternalID == nil || seenParents[*task.ParentTaskExternalID] {
			continue
		}

		seenParents[*task.ParentTaskExternalID] = true
		parentExternalIds = append(parentExternalIds, *task.ParentTaskExternalID)
	}

	if len(parentExternalIds) == 0 {
		return tasks, nil
	}

	parents, err := a.repo.Tasks().FlattenExternalIds(ctx, tenantId, parentExternalIds)

	if err != nil {
		return nil, fmt.Errorf("failed to look up parent tasks for replay: %w", err)
	}

	orchestrators := make(map[uuid.UUID]*sqlcv1.FlattenExternalIdsRow)

	for _, parent := range parents {
		if parent.IsDagOrchestrator {
			orchestrators[parent.ExternalID] = parent
		}
	}

	if len(orchestrators) == 0 {
		return tasks, nil
	}

	orchestratorToChildren := make(map[uuid.UUID][]uuid.UUID)
	childRows := make(map[uuid.UUID]*sqlcv1.FlattenExternalIdsRow)

	for _, task := range tasks {
		if task.IsDagOrchestrator || task.ParentTaskExternalID == nil {
			continue
		}

		orchestrator, ok := orchestrators[*task.ParentTaskExternalID]

		if !ok {
			continue
		}

		childRows[task.ExternalID] = task

		// when the whole run is also selected, its branch already replays every step
		if !wholeRunOrchestrators[orchestrator.ExternalID] {
			orchestratorToChildren[orchestrator.ExternalID] = append(orchestratorToChildren[orchestrator.ExternalID], task.ExternalID)
		}
	}

	if len(childRows) == 0 {
		return tasks, nil
	}

	result := make([]*sqlcv1.FlattenExternalIdsRow, 0, len(tasks))

	for _, task := range tasks {
		if _, ok := childRows[task.ExternalID]; ok {
			continue
		}

		result = append(result, task)
	}

	for orchestratorExternalId, childExternalIds := range orchestratorToChildren {
		orchestrator := orchestrators[orchestratorExternalId]

		branch, err := a.repo.DurableEvents().HandleBranchForDAGReplay(ctx, tenantId, orchestrator, childExternalIds)

		if err != nil {
			return nil, fmt.Errorf("failed to branch durable task for step replay: %w", err)
		}

		if branch == nil {
			// no durable event log to re-invoke; replay the selected children directly
			for _, childExternalId := range childExternalIds {
				result = append(result, childRows[childExternalId])
			}

			continue
		}

		if branch.TaskCannotBeReplayed {
			continue
		}

		result = append(result, orchestrator)
	}

	return result, nil
}

func (a *AdminServiceImpl) TriggerWorkflowRun(ctx context.Context, req *contracts.TriggerWorkflowRunRequest) (*contracts.TriggerWorkflowRunResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	if routing.IsV2(ctx) {
		return a.v2.TriggerWorkflowRun(ctx, tenant.ID, req)
	}

	a.analytics.Count(ctx, analytics.WorkflowRun, analytics.Create, analytics.Props(
		"has_priority", req.Priority != nil,
		"has_additional_meta", len(req.AdditionalMetadata) > 0,
		"has_desired_worker_labels", len(req.DesiredWorkerLabels) > 0,
	))

	canCreateTR, trLimit, err := a.repo.TenantLimit().CanCreate(
		ctx,
		enums.LimitResourceTASKRUN,
		tenantId,
		// NOTE: this isn't actually the number of tasks per workflow run, but we're just checking to see
		// if we've exceeded the limit
		1,
	)

	if err != nil {
		return nil, fmt.Errorf("could not check tenant limit: %w", err)
	}

	if !canCreateTR {
		return nil, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("tenant has reached %d%% of its task runs limit", trLimit))
	}

	opt, err := a.newTriggerOpt(ctx, tenantId, req, nil)

	if err != nil {
		if re, ok := err.(*v1.TriggerOptInvalidArgumentError); ok {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: %s", re.Err))
		}

		return nil, fmt.Errorf("could not create trigger opt: %w", err)
	}

	if err := v1.ValidateJSONB(opt.Data, "payload"); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: %s", err))
	}

	if err := v1.ValidateJSONB(opt.AdditionalMetadata, "additionalMetadata"); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: %s", err))
	}

	opt.AuthContext, err = runtoken.Authorize(ctx, a.repo, tenantId, req.WorkflowName, false)

	if err != nil {
		return nil, err
	}

	err = a.generateExternalIds(ctx, tenantId, []*v1.WorkflowNameTriggerOpts{opt})

	if err != nil {
		return nil, fmt.Errorf("could not generate external ids: %w", err)
	}

	idempotencyKeyCollisions, err := a.ingest(
		ctx,
		tenantId,
		opt,
	)

	if err != nil {
		return nil, err
	}

	for _, collision := range idempotencyKeyCollisions {
		if collision.RequestedExternalId == opt.ExternalId {
			detail, err := connect.NewErrorDetail(
				&contracts.IdempotencyCollisionError{
					ExistingRunExternalId: collision.ExistingExternalId.String(),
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

	return &contracts.TriggerWorkflowRunResponse{
		ExternalId: opt.ExternalId.String(),
	}, nil
}

func (a *AdminServiceImpl) BranchDurableTask(ctx context.Context, req *contracts.BranchDurableTaskRequest) (*contracts.BranchDurableTaskResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	if routing.IsV2(ctx) {
		return a.v2.BranchDurableTask(ctx, tenant.ID, req)
	}

	taskExternalId, err := uuid.Parse(req.TaskExternalId)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid task_external_id"))
	}

	a.analytics.Count(ctx, analytics.DurableTask, analytics.Branch)

	task, err := a.repo.Tasks().GetTaskByExternalId(ctx, tenantId, taskExternalId, true)
	if err != nil {
		return nil, fmt.Errorf("failed to get task: %w", err)
	}

	result, err := a.repo.DurableEvents().HandleBranch(ctx, tenantId, req.NodeId, req.BranchId, task)

	if err != nil {
		return nil, fmt.Errorf("failed to branch durable task: %w", err)
	}

	replayPayload := tasktypes.ReplayTasksPayload{
		Tasks: []tasktypes.TaskIdInsertedAtRetryCountWithExternalId{{
			TaskIdInsertedAtRetryCount: v1.TaskIdInsertedAtRetryCount{
				Id:         task.ID,
				InsertedAt: task.InsertedAt,
				RetryCount: task.RetryCount,
			},
			WorkflowRunExternalId: task.WorkflowRunExternalID,
			TaskExternalId:        task.ExternalID,
		}},
	}

	msg, err := msgqueue.NewTenantMessage(tenantId, msgqueue.MsgIDReplayTasks, false, true, replayPayload)
	if err != nil {
		return nil, fmt.Errorf("failed to create replay message: %w", err)
	}

	if err := a.mq.SendMessage(ctx, msgqueue.TASK_PROCESSING_QUEUE, msg); err != nil {
		return nil, fmt.Errorf("failed to send replay message: %w", err)
	}

	return &contracts.BranchDurableTaskResponse{
		TaskExternalId: taskExternalId.String(),
		NodeId:         result.NodeId,
		BranchId:       result.EventLogFile.LatestBranchID,
	}, nil
}

func (a *AdminServiceImpl) GetRunDetails(ctx context.Context, req *contracts.GetRunDetailsRequest) (*contracts.GetRunDetailsResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID

	if routing.IsV2(ctx) {
		return a.v2.GetRunDetails(ctx, tenant.ID, req)
	}

	a.analytics.Count(ctx, analytics.WorkflowRun, analytics.Get)

	externalId, err := uuid.Parse(req.ExternalId)

	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid external id"))
	}

	details, err := a.repo.Tasks().GetWorkflowRunResultDetails(ctx, tenantId, externalId)

	if err != nil {
		return nil, fmt.Errorf("could not get workflow run result details: %w", err)
	}

	if details == nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("workflow run not found"))
	}

	if principal, ok := pkgauthz.PrincipalFrom(ctx).(pkgauthz.TokenPrincipal); ok && !principal.MayReadRun(details.AuthContext) {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("this run token did not trigger that run"))
	}

	taskRunDetails := make(map[string]*contracts.TaskRunDetail)

	statuses := make([]statusutils.V1RunStatus, 0)

	for readableId, details := range details.ReadableIdToDetails {
		status, err := details.Status.ToProto()

		if err != nil {
			return nil, fmt.Errorf("could not convert status to proto: %w", err)
		}

		statuses = append(statuses, details.Status)

		taskRunDetails[string(readableId)] = &contracts.TaskRunDetail{
			Status:     *status,
			Error:      details.Error,
			Output:     details.OutputPayload,
			ReadableId: string(readableId),
			ExternalId: details.ExternalId.String(),
			IsEvicted:  details.Status.IsEvicted(),
		}
	}

	var derivedWorkflowRunStatus *statusutils.V1RunStatus

	if details.OrchestratorStatus != nil {
		derivedWorkflowRunStatus = details.OrchestratorStatus
		statuses = []statusutils.V1RunStatus{*details.OrchestratorStatus}
	} else {
		derivedWorkflowRunStatus, err = statusutils.DeriveWorkflowRunStatus(ctx, statuses)

		if err != nil {
			return nil, fmt.Errorf("could not derive workflow run status: %w", err)
		}
	}

	done := !enumerables.Any(statuses, "QUEUED") && !enumerables.Any(statuses, "RUNNING") && !enumerables.Any(statuses, "EVICTED")

	anyEvicted := enumerables.Any(statuses, "EVICTED")

	derivedStatusPtr, err := derivedWorkflowRunStatus.ToProto()

	if err != nil {
		return nil, fmt.Errorf("could not convert derived status to proto: %w", err)
	}

	return &contracts.GetRunDetailsResponse{
		Input:              details.InputPayload,
		AdditionalMetadata: details.AdditionalMetadata,
		TaskRuns:           taskRunDetails,
		Status:             *derivedStatusPtr,
		Done:               done,
		IsEvicted:          anyEvicted,
	}, nil
}

func (a *AdminServiceImpl) newTriggerOpt(
	ctx context.Context,
	tenantId uuid.UUID,
	req *contracts.TriggerWorkflowRunRequest,
	authContext []byte,
) (*v1.WorkflowNameTriggerOpts, error) {
	t := &v1.TriggerTaskData{
		WorkflowName:       req.WorkflowName,
		Data:               req.Input,
		AdditionalMetadata: req.AdditionalMetadata,
		AuthContext:        authContext,
	}

	if len(req.DesiredWorkerLabels) > 0 {
		t.DesiredWorkerLabels = protoMapToDesiredWorkerLabels(req.DesiredWorkerLabels)
	}

	if req.Priority != nil {
		if *req.Priority < 1 || *req.Priority > 3 {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("priority must be between 1 and 3, got %d", *req.Priority))
		}
		t.Priority = req.Priority
	}

	return &v1.WorkflowNameTriggerOpts{
		TriggerTaskData: t,
	}, nil
}

func (a *AdminServiceImpl) generateExternalIds(ctx context.Context, tenantId uuid.UUID, opts []*v1.WorkflowNameTriggerOpts) error {
	return a.repo.Triggers().PopulateExternalIdsForWorkflow(ctx, tenantId, opts)
}

func (a *AdminServiceImpl) ingest(ctx context.Context, tenantId uuid.UUID, opts ...*v1.WorkflowNameTriggerOpts) ([]v1.IdempotencyCollision, error) {
	optsToSend := make([]*v1.WorkflowNameTriggerOpts, 0)

	for _, opt := range opts {
		if opt.ShouldSkip {
			continue
		}

		optsToSend = append(optsToSend, opt)
	}

	if len(optsToSend) == 0 {
		return nil, nil
	}

	if a.localScheduler != nil {
		localWorkerIds := map[uuid.UUID]struct{}{}

		if a.localDispatcher != nil {
			localWorkerIds = a.localDispatcher.GetLocalWorkerIds()
		}

		localAssigned, idempotencyKeyCollisions, schedulingErr := a.localScheduler.RunOptimisticScheduling(ctx, tenantId, opts, localWorkerIds)

		// if we have a scheduling error, we'll fall back to normal ingestion
		if schedulingErr != nil {
			if !errors.Is(schedulingErr, schedulingv1.ErrTenantNotFound) && !errors.Is(schedulingErr, schedulingv1.ErrNoOptimisticSlots) {
				a.l.Error().Ctx(ctx).Err(schedulingErr).Msg("could not run optimistic scheduling")
			}
		}

		if a.localDispatcher != nil && len(localAssigned) > 0 {
			eg := errgroup.Group{}

			for workerId, assignedItems := range localAssigned {
				eg.Go(func() error {
					err := a.localDispatcher.HandleLocalAssignments(ctx, tenantId, workerId, assignedItems)

					if err != nil {
						return fmt.Errorf("could not dispatch assigned items: %w", err)
					}

					return nil
				})
			}

			dispatcherErr := eg.Wait()

			if dispatcherErr != nil {
				a.l.Error().Ctx(ctx).Err(dispatcherErr).Msg("could not handle local assignments")
			}

			// we return nil because the failed assignments would have been requeued by the local dispatcher,
			// and we have already written the tasks to the database
			return idempotencyKeyCollisions, nil
		}

		// if there's no scheduling error, we return here because the tasks have been scheduled optimistically
		if schedulingErr == nil {
			return idempotencyKeyCollisions, nil
		}
	}

	if err := a.repo.Triggers().PopulateWorkflowIdempotencyPresence(ctx, tenantId, optsToSend); err != nil {
		namesNotFound := &v1.ErrNamesNotFound{}

		if errors.As(err, &namesNotFound) {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New(err.Error()))
		}

		return nil, fmt.Errorf("could not populate workflow info: %w", err)
	}

	hasIdempotencyKeys := false
	for _, opt := range optsToSend {
		if opt.HasIdempotencyKey {
			hasIdempotencyKeys = true
			break
		}
	}

	// Idempotent batches cannot fall back to the queue: the claim must happen in this
	// transaction. Wait for a slot instead of fail-fast so a saturated gRPC fast-path
	// does not return Internal to the client.
	if hasIdempotencyKeys {
		idempotencyKeyCollisions, err := a.tw.TriggerFromWorkflowNamesWaiting(ctx, tenantId, optsToSend)
		if err != nil {
			if errors.Is(err, trigger.ErrNoTriggerSlots) {
				return nil, connect.NewError(connect.CodeResourceExhausted, err)
			}

			return nil, fmt.Errorf("could not trigger workflows: %w", err)
		}
		return idempotencyKeyCollisions, nil
	}

	msg, err := tasktypes.TriggerTaskMessage(tenantId, optsToSend...)

	if err != nil {
		return nil, fmt.Errorf("could not create trigger message: %w", err)
	}

	if err := a.mq.SendMessage(ctx, msgqueue.TASK_PROCESSING_QUEUE, msg); err != nil {
		return nil, fmt.Errorf("could not send trigger message: %w", err)
	}

	return nil, nil
}

func (a *AdminServiceImpl) PutWorkflow(ctx context.Context, req *contracts.CreateWorkflowVersionRequest) (*contracts.CreateWorkflowVersionResponse, error) {
	if err := validateNoReservedNames(req); err != nil {
		return nil, err
	}

	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	if routing.IsV2(ctx) {
		return a.v2.PutWorkflow(ctx, tenant.ID, req)
	}

	workflowVersion, err := a.putWorkflow(ctx, req, false)

	if err != nil {
		return nil, err
	}

	return &contracts.CreateWorkflowVersionResponse{
		Id:         workflowVersion.WorkflowVersion.ID.String(),
		WorkflowId: workflowVersion.WorkflowVersion.WorkflowId.String(),
	}, nil
}

func validateNoReservedNames(req *contracts.CreateWorkflowVersionRequest) error {
	actionIds := enumerables.Map(req.Tasks, (*contracts.CreateTaskOpts).GetAction)
	actionIds = append(actionIds, req.OnFailureTask.GetAction())

	if err := bulkrunactions.ValidateNoReservedNames(req.Name, actionIds...); err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}

	return nil
}

func (a *AdminServiceImpl) CreateDynamicDag(ctx context.Context, req *contracts.CreateWorkflowVersionRequest) (*contracts.DynamicDag, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	if routing.IsV2(ctx) {
		return a.v2.CreateDynamicDag(ctx, tenant.ID, req)
	}

	if fields := unsupportedDynamicDagFields(req); len(fields) > 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("dynamic dags do not support %s", strings.Join(fields, ", ")))
	}

	if err := validateNoReservedNames(req); err != nil {
		return nil, err
	}

	workflowVersion, err := a.putWorkflow(ctx, req, true)

	if err != nil {
		return nil, err
	}

	return a.buildDynamicDag(ctx, tenant.ID, workflowVersion)
}

func unsupportedDynamicDagFields(req *contracts.CreateWorkflowVersionRequest) []string {
	var fields []string

	if len(req.EventTriggers) > 0 {
		fields = append(fields, "event_triggers")
	}

	if len(req.CronTriggers) > 0 || req.CronInput != nil {
		fields = append(fields, "cron_triggers")
	}

	if req.Sticky != nil {
		fields = append(fields, "sticky")
	}

	if req.Idempotency != nil {
		fields = append(fields, "idempotency")
	}

	if len(req.DefaultFilters) > 0 {
		fields = append(fields, "default_filters")
	}

	if req.RequiresAuth {
		fields = append(fields, "requires_auth")
	}

	return fields
}

func (a *AdminServiceImpl) GetDynamicDag(ctx context.Context, req *contracts.GetDynamicDagRequest) (*contracts.DynamicDag, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	if routing.IsV2(ctx) {
		return a.v2.GetDynamicDag(ctx, tenant.ID, req)
	}

	workflowId, err := uuid.Parse(req.WorkflowId)

	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid workflow id"))
	}

	workflowVersion, err := a.repo.Workflows().GetLatestWorkflowVersion(ctx, tenant.ID, workflowId)

	if errors.Is(err, pgx.ErrNoRows) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("dynamic dag not found"))
	}

	if err != nil {
		return nil, err
	}

	if !workflowVersion.WorkflowVersion.IsDynamicDag {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("dynamic dag not found"))
	}

	return a.buildDynamicDag(ctx, tenant.ID, workflowVersion)
}

func (a *AdminServiceImpl) buildDynamicDag(ctx context.Context, tenantId uuid.UUID, workflowVersion *sqlcv1.GetWorkflowVersionForEngineRow) (*contracts.DynamicDag, error) {
	steps, err := a.repo.Workflows().ListStepsByWorkflowVersionId(ctx, tenantId, workflowVersion.WorkflowVersion.ID)

	if err != nil {
		return nil, err
	}

	stepIdToReadableId := make(map[uuid.UUID]string, len(steps))
	stepIds := make([]uuid.UUID, len(steps))

	for i, step := range steps {
		stepIdToReadableId[step.ID] = step.ReadableId.String
		stepIds[i] = step.ID
	}

	matchConditions, err := a.repo.Workflows().ListStepMatchConditions(ctx, tenantId, stepIds)

	if err != nil {
		return nil, err
	}

	stepIdToConditions := make(map[uuid.UUID]*contracts.TaskConditions)

	for _, matchCondition := range matchConditions {
		conditions, ok := stepIdToConditions[matchCondition.StepID]

		if !ok {
			conditions = &contracts.TaskConditions{}
			stepIdToConditions[matchCondition.StepID] = conditions
		}

		action, err := enums.ToProto[contracts.Action](matchCondition.Action)

		if err != nil {
			return nil, err
		}

		base := &contracts.BaseMatchCondition{
			ReadableDataKey: matchCondition.ReadableDataKey,
			Action:          action,
			OrGroupId:       matchCondition.OrGroupID.String(),
			Expression:      matchCondition.Expression.String,
		}

		switch matchCondition.Kind {
		case enums.V1StepMatchConditionKindPARENTOVERRIDE:
			conditions.ParentOverrideConditions = append(conditions.ParentOverrideConditions, &contracts.ParentOverrideMatchCondition{
				Base:             base,
				ParentReadableId: matchCondition.ParentReadableID.String,
			})
		case enums.V1StepMatchConditionKindSLEEP:
			conditions.SleepConditions = append(conditions.SleepConditions, &contracts.SleepMatchCondition{
				Base:     base,
				SleepFor: matchCondition.SleepDuration.String,
			})
		case enums.V1StepMatchConditionKindUSEREVENT:
			conditions.UserEventConditions = append(conditions.UserEventConditions, &contracts.UserEventMatchCondition{
				Base:         base,
				UserEventKey: matchCondition.EventKey.String,
			})
		default:
			return nil, fmt.Errorf("unknown match condition kind %q", matchCondition.Kind)
		}
	}

	tasks := make([]*contracts.CreateTaskOpts, 0, len(steps))
	var onFailureTask *contracts.CreateTaskOpts

	for _, step := range steps {
		if step.IsDagOrchestrator {
			continue
		}

		parents := make([]string, len(step.Parents))

		for i, parentId := range step.Parents {
			parents[i] = stepIdToReadableId[parentId]
		}

		task := &contracts.CreateTaskOpts{
			ReadableId: step.ReadableId.String,
			Action:     step.ActionId,
			Parents:    parents,
			Conditions: stepIdToConditions[step.ID],
		}

		if step.JobKind == sqlcv1.JobKindONFAILURE {
			onFailureTask = task
		} else {
			tasks = append(tasks, task)
		}
	}

	return &contracts.DynamicDag{
		Dag: &contracts.CreateWorkflowVersionRequest{
			Name:            workflowVersion.WorkflowName,
			Tasks:           tasks,
			OnFailureTask:   onFailureTask,
			InputJsonSchema: workflowVersion.WorkflowVersion.InputJsonSchema,
		},
		WorkflowId:        workflowVersion.WorkflowVersion.WorkflowId.String(),
		WorkflowVersionId: workflowVersion.WorkflowVersion.ID.String(),
	}, nil
}

func (a *AdminServiceImpl) putWorkflow(ctx context.Context, req *contracts.CreateWorkflowVersionRequest, isDynamicDag bool) (*sqlcv1.GetWorkflowVersionForEngineRow, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)
	tenantId := tenant.ID
	a.analytics.Count(ctx, analytics.Workflow, analytics.Create, putWorkflowFeatureFlags(req))

	createOpts, err := getCreateWorkflowOpts(req, isDynamicDag)

	if err != nil {
		// the request could not be turned into workflow options: a malformed duration,
		// expression or reference the caller supplied
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	// validate createOpts
	if apiErrors, err := a.v.ValidateAPI(createOpts); err != nil {
		return nil, err
	} else if apiErrors != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New(apiErrors.String()))
	}

	if err := validateMaxReassignmentsAllowed(createOpts, a.maxInternalRetryCount); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	currWorkflow, err := a.repo.Workflows().PutWorkflowVersion(
		ctx,
		tenantId,
		createOpts,
	)

	if err != nil {
		// tenant-concurrency registration errors are user-actionable and contain only
		// caller-supplied identifiers
		var tenantConcurrencyErr *v1.TenantConcurrencyError

		if errors.As(err, &tenantConcurrencyErr) {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New(tenantConcurrencyErr.Error()))
		}

		// a cycle among the tasks is a property of the workflow as declared; only a changed
		// declaration can fix it
		var cycleErr *v1.JobRunHasCycleError

		if errors.As(err, &cycleErr) {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New(cycleErr.Error()))
		}

		var dynamicDagErr *v1.DynamicDagError

		if errors.As(err, &dynamicDagErr) {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New(dynamicDagErr.Error()))
		}

		return nil, err
	}

	if len(createOpts.CronTriggers) > 0 {
		msg := tasktypes.NewCronUpdateMessage(tenantId, msgqueue.MsgIDCronUpdate)
		err = a.pubsub.Pub(ctx, msgqueue.CronRefreshTopic(), msg)
		if err != nil {
			a.l.Err(err).Ctx(ctx).Msg("could not send cron trigger update message")
		}
	}

	// notify that a new set of queues have been created
	// important: this assumes that actions correspond 1:1 with queues, which they do at the moment
	// but might not in the future
	actions, err := getActionsForTasks(req.Tasks)

	if err != nil {
		return nil, fmt.Errorf("could not get actions for tasks: %w", err)
	}

	if currWorkflow.WorkflowVersion.IsUsingDagOperator {
		actions = append(actions, strings.ToLower(req.Name+"_orchestrator"))
	}

	if tenant.SchedulerPartitionId.Valid {
		go func() {
			notifyCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			for _, action := range actions {
				msg, err := tasktypes.NotifyNewQueue(tenantId, action)

				if err != nil {
					a.l.Err(err).Ctx(ctx).Msg("could not create message for notifying new queue")
				} else {
					err = a.pubsub.Pub(
						notifyCtx,
						msgqueue.SchedulerPartitionTopic(tenant.SchedulerPartitionId.String),
						msg,
					)

					if err != nil {
						a.l.Err(err).Ctx(ctx).Msg("could not publish message to scheduler partition topic")
					}
				}
			}
		}()
	}

	return currWorkflow, nil
}

func getActionsForTasks(tasks []*contracts.CreateTaskOpts) ([]string, error) {
	actions := make([]string, len(tasks))

	for i, task := range tasks {
		if task == nil {
			return nil, fmt.Errorf("task at index %d is nil", i)
		}

		if task.Action == "" {
			return nil, fmt.Errorf("task at index %d is missing required field 'Action'", i)
		}

		actions[i] = task.Action
	}

	return actions, nil
}

func validateMaxReassignmentsAllowed(createOpts *v1.CreateWorkflowVersionOpts, maxInternalRetryCount int32) error {
	for _, task := range createOpts.Tasks {
		if err := validateTaskMaxReassignmentsAllowed(task, maxInternalRetryCount); err != nil {
			return err
		}
	}

	if createOpts.OnFailure != nil {
		return validateTaskMaxReassignmentsAllowed(*createOpts.OnFailure, maxInternalRetryCount)
	}

	return nil
}

func validateTaskMaxReassignmentsAllowed(task v1.CreateStepOpts, maxInternalRetryCount int32) error {
	if task.MaxReassignmentsAllowed != nil && *task.MaxReassignmentsAllowed > maxInternalRetryCount {
		return fmt.Errorf(
			"task %s sets max_reassignments_allowed to %d, which is above the maximum allowed of %d",
			task.ReadableId, *task.MaxReassignmentsAllowed, maxInternalRetryCount,
		)
	}

	return nil
}

func getCreateWorkflowOpts(req *contracts.CreateWorkflowVersionRequest, isDynamicDag bool) (*v1.CreateWorkflowVersionOpts, error) {
	tasks, err := getCreateTaskOpts(req.Tasks, "DEFAULT")

	if err != nil {
		if errors.Is(err, v1.ErrDagParentNotFound) {
			// Extract the additional error information
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New(err.Error()))
		}

		return nil, err
	}

	var onFailureTask *v1.CreateStepOpts

	if req.OnFailureTask != nil {
		onFailureTasks, err := getCreateTaskOpts([]*contracts.CreateTaskOpts{req.OnFailureTask}, "ON_FAILURE")

		if err != nil {
			return nil, err
		}

		if len(onFailureTasks) != 1 {
			return nil, fmt.Errorf("expected 1 on failure job, got %d", len(onFailureTasks))
		}

		onFailureTask = &onFailureTasks[0]
	}

	sticky, err := enums.FromProtoPtr[sqlcv1.StickyStrategy](req.Sticky)
	if err != nil {
		return nil, err
	}

	var concurrency []v1.CreateConcurrencyOpts

	if req.Concurrency != nil {
		if req.Concurrency.Expression == "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("CEL expression is required for concurrency"))
		}

		tenantScoped := req.Concurrency.IsTenantScoped != nil && *req.Concurrency.IsTenantScoped

		if tenantScoped && (req.Concurrency.Name == nil || *req.Concurrency.Name == "") {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("a name is required for tenant-scoped concurrency"))
		}

		limitStrategy, err := enums.FromProtoPtr[enums.V1ConcurrencyStrategy](req.Concurrency.LimitStrategy)
		if err != nil {
			return nil, err
		}

		var name string

		if req.Concurrency.Name != nil {
			name = *req.Concurrency.Name
		}

		concurrency = append(concurrency, v1.CreateConcurrencyOpts{
			LimitStrategy:     (*string)(limitStrategy),
			Expression:        req.Concurrency.Expression,
			MaxRuns:           req.Concurrency.MaxRuns,
			Name:              name,
			IsTenantScoped:    tenantScoped,
			MaxRunsExpression: req.Concurrency.MaxRunsExpression,
		})
	}

	for _, c := range req.ConcurrencyArr {
		if c.Expression == "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("CEL expression is required for concurrency"))
		}

		tenantScoped := c.IsTenantScoped != nil && *c.IsTenantScoped

		if tenantScoped && (c.Name == nil || *c.Name == "") {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("a name is required for tenant-scoped concurrency"))
		}

		limitStrategy, err := enums.FromProtoPtr[enums.V1ConcurrencyStrategy](c.LimitStrategy)
		if err != nil {
			return nil, err
		}

		var name string

		if c.Name != nil {
			name = *c.Name
		}

		concurrency = append(concurrency, v1.CreateConcurrencyOpts{
			LimitStrategy:     (*string)(limitStrategy),
			Expression:        c.Expression,
			MaxRuns:           c.MaxRuns,
			Name:              name,
			IsTenantScoped:    tenantScoped,
			MaxRunsExpression: c.MaxRunsExpression,
		})
	}

	var cronInput []byte

	if req.CronInput != nil {
		cronInput = []byte(*req.CronInput)
	}

	defaultFilters := make([]types.DefaultFilter, 0)

	for _, f := range req.DefaultFilters {
		if f.Payload != nil && !json.Valid(f.Payload) {
			return nil, fmt.Errorf("default filter payload is not valid JSON")
		}

		payload := make(map[string]interface{})

		if f.Payload != nil {
			if err := json.Unmarshal(f.Payload, &payload); err != nil {
				return nil, fmt.Errorf("default filter payload is not valid JSON: %w", err)
			}
		}

		defaultFilters = append(defaultFilters, types.DefaultFilter{
			Expression: f.Expression,
			Scope:      f.Scope,
			Payload:    payload,
		})
	}

	var idempotency *v1.IdempotencyConfig

	if req.Idempotency != nil {
		method := sqlcv1.IdempotencyMethodTTL

		if req.Idempotency.Method != nil {
			m, err := enums.FromProto[sqlcv1.IdempotencyMethod](*req.Idempotency.Method)
			if err != nil {
				return nil, err
			}
			method = m
		}

		idempotency = &v1.IdempotencyConfig{
			Expression: req.Idempotency.Expression,
			TTLMs:      req.Idempotency.TtlMs,
			Method:     method,
		}
	}

	return &v1.CreateWorkflowVersionOpts{
		Name:            req.Name,
		Concurrency:     concurrency,
		Description:     &req.Description,
		EventTriggers:   req.EventTriggers,
		CronTriggers:    req.CronTriggers,
		CronInput:       cronInput,
		Tasks:           tasks,
		OnFailure:       onFailureTask,
		Sticky:          (*string)(sticky),
		DefaultPriority: req.DefaultPriority,
		RequiresAuth:    req.RequiresAuth,
		DefaultFilters:  defaultFilters,
		InputJsonSchema: req.InputJsonSchema,
		Idempotency:     idempotency,
		IsDynamicDag:    isDynamicDag,
	}, nil
}

func getCreateTaskOpts(tasks []*contracts.CreateTaskOpts, kind string) ([]v1.CreateStepOpts, error) {
	// First, check if tasks is nil
	if tasks == nil {
		return nil, fmt.Errorf("tasks list cannot be nil")
	}

	steps := make([]v1.CreateStepOpts, len(tasks))
	stepReadableIdMap := make(map[string]bool)

	for j, step := range tasks {
		// Check if this specific task is nil
		if step == nil {
			return nil, fmt.Errorf("task at index %d is nil", j)
		}

		stepCp := step

		// Verify required fields exist
		if stepCp.Action == "" {
			return nil, fmt.Errorf("task at index %d is missing required field 'Action'", j)
		}

		if stepCp.ReadableId == "" {
			return nil, fmt.Errorf("task at index %d is missing required field 'ReadableId'", j)
		}

		parsedAction, err := types.ParseActionID(step.Action)
		if err != nil {
			return nil, err
		}

		retries := int(stepCp.Retries)
		stepReadableIdMap[stepCp.ReadableId] = true

		var affinity map[string]v1.DesiredWorkerLabelOpts

		if stepCp.WorkerLabels != nil {
			affinity = map[string]v1.DesiredWorkerLabelOpts{}
			for k, v := range stepCp.WorkerLabels {
				// Check if v is nil
				if v == nil {
					continue
				}

				var c *string
				if v.Comparator != nil {
					cPtr := v.Comparator.String()
					c = &cPtr
				}

				(affinity)[k] = v1.DesiredWorkerLabelOpts{
					Key:        k,
					StrValue:   v.StrValue,
					IntValue:   v.IntValue,
					Required:   v.Required,
					Weight:     v.Weight,
					Comparator: c,
				}
			}
		}

		// Create the step with minimal required fields
		steps[j] = v1.CreateStepOpts{
			ReadableId:              stepCp.ReadableId,
			Action:                  parsedAction.String(),
			Parents:                 nil, // Will be set safely below
			Retries:                 &retries,
			DesiredWorkerLabels:     affinity,
			TriggerConditions:       make([]v1.CreateStepMatchConditionOpt, 0),
			RateLimits:              make([]v1.CreateWorkflowStepRateLimitOpts, 0), // Initialize to avoid nil
			ScheduleTimeout:         stepCp.ScheduleTimeout,
			IsDurable:               stepCp.IsDurable,
			SlotRequests:            nil,
			MaxReassignmentsAllowed: stepCp.MaxReassignmentsAllowed,
		}

		if stepCp.SlotRequests != nil {
			steps[j].SlotRequests = stepCp.SlotRequests
		}

		// Safely set Parents
		if stepCp.Parents != nil {
			steps[j].Parents = stepCp.Parents
		} else {
			steps[j].Parents = []string{} // Use empty array instead of nil
		}

		// Safely handle optional fields
		if stepCp.BackoffFactor != nil {
			f64 := float64(*stepCp.BackoffFactor)
			steps[j].RetryBackoffFactor = &f64

			if stepCp.BackoffMaxSeconds != nil {
				maxInt := int(*stepCp.BackoffMaxSeconds)
				steps[j].RetryBackoffMaxSeconds = &maxInt
			} else {
				maxInt := 24 * 60 * 60
				steps[j].RetryBackoffMaxSeconds = &maxInt
			}
		}

		if stepCp.Timeout != "" {
			steps[j].Timeout = &stepCp.Timeout
		}

		// Safely handle rate limits
		if stepCp.RateLimits != nil {
			for _, rateLimit := range stepCp.RateLimits {
				// Skip nil rate limits
				if rateLimit == nil {
					continue
				}

				opt := v1.CreateWorkflowStepRateLimitOpts{
					Key:       rateLimit.Key,
					KeyExpr:   rateLimit.KeyExpr,
					LimitExpr: rateLimit.LimitValuesExpr,
					UnitsExpr: rateLimit.UnitsExpr,
				}

				if rateLimit.Duration != nil {
					dur := rateLimit.Duration.String()
					opt.Duration = &dur
				}

				if rateLimit.Units != nil {
					units := int(*rateLimit.Units)
					opt.Units = &units
				}

				steps[j].RateLimits = append(steps[j].RateLimits, opt)
			}
		}

		// Safely handle conditions
		if stepCp.Conditions != nil {
			// Check UserEventConditions
			if stepCp.Conditions.UserEventConditions != nil {
				for _, userEventCondition := range stepCp.Conditions.UserEventConditions {
					// Skip nil conditions
					if userEventCondition == nil || userEventCondition.Base == nil {
						continue
					}

					orGroupIdStr := userEventCondition.Base.OrGroupId

					if orGroupIdStr == "" || orGroupIdStr == uuid.Nil.String() {
						orGroupIdStr = uuid.New().String()
					}

					orGroupId, err := uuid.Parse(orGroupIdStr)
					if err != nil {
						return nil, fmt.Errorf("invalid OrGroupId in UserEventCondition for step %s: %w", stepCp.ReadableId, err)
					}

					eventKey := userEventCondition.UserEventKey

					action, err := enums.FromProto[enums.V1MatchConditionAction](userEventCondition.Base.Action)
					if err != nil {
						return nil, err
					}

					steps[j].TriggerConditions = append(steps[j].TriggerConditions, v1.CreateStepMatchConditionOpt{
						MatchConditionKind: "USER_EVENT",
						ReadableDataKey:    userEventCondition.Base.ReadableDataKey,
						Action:             string(action),
						OrGroupId:          orGroupId,
						Expression:         userEventCondition.Base.Expression,
						EventKey:           &eventKey,
					})
				}
			}

			// Check SleepConditions
			if stepCp.Conditions.SleepConditions != nil {
				for _, sleepCondition := range stepCp.Conditions.SleepConditions {
					// Skip nil conditions
					if sleepCondition == nil || sleepCondition.Base == nil {
						continue
					}

					duration := sleepCondition.SleepFor

					orGroupIdStr := sleepCondition.Base.OrGroupId

					if orGroupIdStr == "" || orGroupIdStr == uuid.Nil.String() {
						orGroupIdStr = uuid.New().String()
					}

					orGroupId, err := uuid.Parse(orGroupIdStr)
					if err != nil {
						return nil, fmt.Errorf("invalid OrGroupId in SleepCondition for step %s: %w", stepCp.ReadableId, err)
					}

					action, err := enums.FromProto[enums.V1MatchConditionAction](sleepCondition.Base.Action)
					if err != nil {
						return nil, err
					}

					steps[j].TriggerConditions = append(steps[j].TriggerConditions, v1.CreateStepMatchConditionOpt{
						MatchConditionKind: "SLEEP",
						ReadableDataKey:    sleepCondition.Base.ReadableDataKey,
						Action:             string(action),
						OrGroupId:          orGroupId,
						SleepDuration:      &duration,
					})
				}
			}

			// Check ParentOverrideConditions
			if stepCp.Conditions.ParentOverrideConditions != nil {
				for _, parentOverrideCondition := range stepCp.Conditions.ParentOverrideConditions {
					// Skip nil conditions
					if parentOverrideCondition == nil || parentOverrideCondition.Base == nil {
						continue
					}

					parentReadableId := parentOverrideCondition.ParentReadableId

					orGroupIdStr := parentOverrideCondition.Base.OrGroupId

					if orGroupIdStr == "" || orGroupIdStr == uuid.Nil.String() {
						orGroupIdStr = uuid.New().String()
					}

					orGroupId, err := uuid.Parse(orGroupIdStr)

					if err != nil {
						return nil, fmt.Errorf("invalid OrGroupId in ParentOverrideCondition for step %s: %w", stepCp.ReadableId, err)
					}

					action, err := enums.FromProto[enums.V1MatchConditionAction](parentOverrideCondition.Base.Action)
					if err != nil {
						return nil, err
					}

					steps[j].TriggerConditions = append(steps[j].TriggerConditions, v1.CreateStepMatchConditionOpt{
						MatchConditionKind: "PARENT_OVERRIDE",
						ReadableDataKey:    parentReadableId,
						Action:             string(action),
						Expression:         parentOverrideCondition.Base.Expression,
						OrGroupId:          orGroupId,
						ParentReadableId:   &parentReadableId,
					})
				}
			}

		}

		if stepCp.Concurrency != nil {
			for _, concurrency := range stepCp.Concurrency {
				// Skip nil concurrency
				if concurrency == nil {
					continue
				}

				if concurrency.Expression == "" {
					return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("CEL expression is required for concurrency (step %s)", stepCp.ReadableId))
				}

				tenantScoped := concurrency.IsTenantScoped != nil && *concurrency.IsTenantScoped

				if tenantScoped && (concurrency.Name == nil || *concurrency.Name == "") {
					return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("a name is required for tenant-scoped concurrency (step %s)", stepCp.ReadableId))
				}

				limitStrategy, err := enums.FromProtoPtr[enums.V1ConcurrencyStrategy](concurrency.LimitStrategy)
				if err != nil {
					return nil, err
				}

				var name string

				if concurrency.Name != nil {
					name = *concurrency.Name
				}

				steps[j].Concurrency = append(steps[j].Concurrency, v1.CreateConcurrencyOpts{
					Expression:        concurrency.Expression,
					MaxRuns:           concurrency.MaxRuns,
					LimitStrategy:     (*string)(limitStrategy),
					Name:              name,
					IsTenantScoped:    tenantScoped,
					MaxRunsExpression: concurrency.MaxRunsExpression,
				})
			}
		}

		if stepCp.Batch != nil {

			defaultBatchMaxInterval := int32(1000)
			defaultBatchGroupKey := "'default'"
			defaultBatchGroupMaxRuns := int32(100)

			steps[j].BatchConfig = &v1.StepBatchConfig{
				BatchMaxSize:      stepCp.Batch.BatchMaxSize,
				BatchMaxInterval:  &defaultBatchMaxInterval,
				BatchGroupKey:     &defaultBatchGroupKey,
				BatchGroupMaxRuns: &defaultBatchGroupMaxRuns,
			}

			if stepCp.Batch.BatchMaxIntervalMs != nil {
				steps[j].BatchConfig.BatchMaxInterval = stepCp.Batch.BatchMaxIntervalMs
			}

			if stepCp.Batch.BatchGroupKey != nil && *stepCp.Batch.BatchGroupKey != "" {
				steps[j].BatchConfig.BatchGroupKey = stepCp.Batch.BatchGroupKey
			}

			if stepCp.Batch.BatchGroupMaxRuns != nil {
				steps[j].BatchConfig.BatchGroupMaxRuns = stepCp.Batch.BatchGroupMaxRuns
			}

			if stepCp.Batch.BroadcastOutput != nil {
				steps[j].BatchConfig.BroadcastOutput = *stepCp.Batch.BroadcastOutput
			}

		}
	}

	// Check if parents are in the map
	for _, step := range steps {
		for _, parent := range step.Parents {
			if !stepReadableIdMap[parent] {
				return nil, fmt.Errorf("%w: parent step '%s' not found for step '%s'", v1.ErrDagParentNotFound, parent, step.ReadableId)
			}
		}
	}

	return steps, nil
}

func putWorkflowFeatureFlags(req *contracts.CreateWorkflowVersionRequest) map[string]interface{} {
	if req == nil {
		return nil
	}

	var hasTaskRateLimits, hasTaskWorkerLabels, hasTaskRetries, hasTaskBackoff,
		hasTaskTimeout, hasTaskDag, hasTaskConcurrency, hasTaskConditions,
		hasTaskDurable, hasTaskSlotRequests, hasTaskScheduleTimeout bool

	for _, t := range req.Tasks {
		if t == nil {
			continue
		}
		hasTaskRateLimits = hasTaskRateLimits || len(t.RateLimits) > 0
		hasTaskWorkerLabels = hasTaskWorkerLabels || len(t.WorkerLabels) > 0
		hasTaskRetries = hasTaskRetries || t.Retries > 0
		hasTaskBackoff = hasTaskBackoff || t.BackoffFactor != nil
		hasTaskTimeout = hasTaskTimeout || t.Timeout != ""
		hasTaskDag = hasTaskDag || len(t.Parents) > 0
		hasTaskConcurrency = hasTaskConcurrency || len(t.Concurrency) > 0
		hasTaskConditions = hasTaskConditions || t.Conditions != nil
		hasTaskDurable = hasTaskDurable || t.IsDurable
		hasTaskSlotRequests = hasTaskSlotRequests || len(t.SlotRequests) > 0
		hasTaskScheduleTimeout = hasTaskScheduleTimeout || t.ScheduleTimeout != nil
	}

	return analytics.Props(
		"has_wf_concurrency", len(req.ConcurrencyArr) > 0,
		"has_wf_sticky", req.Sticky != nil,
		"has_wf_default_priority", req.DefaultPriority != nil,
		"has_wf_on_failure", req.OnFailureTask != nil,
		"has_wf_cron_triggers", len(req.CronTriggers) > 0,
		"has_wf_event_triggers", len(req.EventTriggers) > 0,
		"has_wf_cron_input", req.CronInput != nil,
		"has_wf_default_filters", len(req.DefaultFilters) > 0,
		"has_wf_input_schema", len(req.InputJsonSchema) > 0,
		"has_task_rate_limits", hasTaskRateLimits,
		"has_task_worker_labels", hasTaskWorkerLabels,
		"has_task_retries", hasTaskRetries,
		"has_task_backoff", hasTaskBackoff,
		"has_task_timeout", hasTaskTimeout,
		"has_task_dag", hasTaskDag,
		"has_task_concurrency", hasTaskConcurrency,
		"has_task_conditions", hasTaskConditions,
		"has_task_durable", hasTaskDurable,
		"has_task_slot_requests", hasTaskSlotRequests,
		"has_task_schedule_timeout", hasTaskScheduleTimeout,
		"has_idempotency_key", req.Idempotency != nil,
	)
}

func protoMapToDesiredWorkerLabels(m map[string]*contracts.DesiredWorkerLabels) []*sqlcv1.GetDesiredLabelsRow {
	labels := make([]*sqlcv1.GetDesiredLabelsRow, 0, len(m))
	for key, label := range m {
		labels = append(labels, v1.ProtoToDesiredWorkerLabel(
			key,
			label.StrValue,
			label.IntValue,
			label.Required,
			label.Weight,
			label.Comparator,
		))
	}
	return labels
}
