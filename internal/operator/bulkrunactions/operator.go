package bulkrunactions

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/hatchet-dev/hatchet/internal/services/dispatcher/contracts"
	v1 "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/pkg/operator"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

const (
	OperatorName = "hatchet-bulk-run-actions"

	CancelWorkflowName = "hatchet-bulk-cancel"
	ReplayWorkflowName = "hatchet-bulk-replay"

	cancelActionId = CancelWorkflowName + ":" + CancelWorkflowName
	replayActionId = ReplayWorkflowName + ":" + ReplayWorkflowName

	slots = 10

	pageSize = 1000

	// A bulk action publishes its runs in pages with a pause between them, so its duration grows
	// with the number of runs the filter matches.
	taskTimeout = "24h"
)

type Input struct {
	TargetTenantId uuid.UUID   `json:"target_tenant_id"`
	ExternalIds    []uuid.UUID `json:"external_ids,omitempty"`

	Filter json.RawMessage `json:"filter,omitempty"`
}

type Output struct {
	RunCount int `json:"run_count"`
}

type RunActions interface {
	ListRunExternalIdsMatchingFilter(ctx context.Context, tenantId uuid.UUID, filter *v1.TasksFilter) ([]uuid.UUID, error)
	CancelRunsByExternalIds(ctx context.Context, tenantId uuid.UUID, externalIds []uuid.UUID) error
	ReplayRunsByExternalIds(ctx context.Context, tenantId uuid.UUID, externalIds []uuid.UUID) error
}

type Config struct{}

type Operator struct {
	*operator.SharedOperator[Config]

	runActions RunActions

	ctx    context.Context
	cancel context.CancelFunc
}

func New(op *sqlcv1.V1Operator, l *zerolog.Logger, runActions RunActions) (*Operator, error) {
	shared, err := operator.NewSharedOperator(op, l, nil, Config{})

	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())

	return &Operator{
		SharedOperator: shared,
		runActions:     runActions,
		ctx:            ctx,
		cancel:         cancel,
	}, nil
}

func OpenOpts() operator.OpenOpts {
	return operator.OpenOpts{
		SlotConfig: map[string]int32{repository.SlotTypeDurable: slots},
	}
}

func (o *Operator) Start(ctx context.Context, s operator.Session) error {
	if err := o.SharedOperator.Start(ctx, s); err != nil {
		return err
	}

	actions := make([]string, 0, 2)

	for _, workflow := range []*v1.CreateWorkflowVersionRequest{
		workflowVersion(CancelWorkflowName, cancelActionId),
		workflowVersion(ReplayWorkflowName, replayActionId),
	} {
		workflowActions, err := s.PutWorkflow(ctx, workflow)

		if err != nil {
			return fmt.Errorf("could not register workflow %s: %w", workflow.Name, err)
		}

		actions = append(actions, workflowActions...)
	}

	_, err := o.UpdateWorkerActions(ctx, actions)

	return err
}

func workflowVersion(name, actionId string) *v1.CreateWorkflowVersionRequest {
	maxRunsPerTargetTenant := int32(1)
	limitStrategy := v1.ConcurrencyLimitStrategy_GROUP_ROUND_ROBIN

	return &v1.CreateWorkflowVersionRequest{
		Name: name,
		Tasks: []*v1.CreateTaskOpts{{
			ReadableId: name,
			Action:     actionId,
			Timeout:    taskTimeout,
			IsDurable:  true,
		}},
		ConcurrencyArr: []*v1.Concurrency{{
			Expression:    "input.target_tenant_id",
			MaxRuns:       &maxRunsPerTargetTenant,
			LimitStrategy: &limitStrategy,
		}},
	}
}

func (o *Operator) Drain(ctx context.Context) {
	o.cancel()

	o.SharedOperator.Drain(ctx)
}

func (o *Operator) HandleAction(_ context.Context, action *contracts.AssignedAction) error {
	switch action.ActionType {
	case contracts.ActionType_START_STEP_RUN:
		release := o.RecordTask()
		ctx, unregister := o.RegisterCancellableContext(o.ctx, action.TaskRunExternalId)

		go func() {
			defer release()
			defer unregister()

			o.run(ctx, action)
		}()
	case contracts.ActionType_CANCEL_STEP_RUN:
		o.CancelTask(action.TaskRunExternalId)
	case contracts.ActionType_START_GET_GROUP_KEY, contracts.ActionType_START_BATCH:
	}

	return nil
}

func (o *Operator) run(ctx context.Context, action *contracts.AssignedAction) {
	l := o.Logger().With().Str("task_run_external_id", action.TaskRunExternalId).Str("action_id", action.ActionId).Logger()

	if err := o.SendStarted(action); err != nil {
		l.Error().Err(err).Msg("could not report bulk run action started")
	}

	runCount, err := o.execute(ctx, action)

	switch {
	case err == nil:
		output, err := json.Marshal(Output{RunCount: runCount})

		if err != nil {
			l.Error().Err(err).Msg("could not marshal bulk run action output")
		}

		if err := o.SendCompleted(action, output); err != nil {
			l.Error().Err(err).Msg("could not report bulk run action completed")
		}
	case o.ctx.Err() != nil:
		l.Warn().Err(err).Msg("bulk run action interrupted by operator shutdown; leaving task for reassignment")
	case ctx.Err() != nil:
		if err := o.SendCancelled(action); err != nil {
			l.Error().Err(err).Msg("could not report bulk run action cancelled")
		}
	default:
		l.Error().Err(err).Int("run_count", runCount).Msg("bulk run action failed")

		if err := o.SendFailed(action, err.Error(), false); err != nil {
			l.Error().Err(err).Msg("could not report bulk run action failed")
		}
	}
}

func (o *Operator) execute(ctx context.Context, action *contracts.AssignedAction) (int, error) {
	var payload struct {
		Input Input `json:"input"`
	}

	if err := json.Unmarshal([]byte(action.ActionPayload), &payload); err != nil {
		return 0, fmt.Errorf("could not decode input: %w", err)
	}

	input := payload.Input

	var actOnPage func(ctx context.Context, tenantId uuid.UUID, externalIds []uuid.UUID) error

	switch action.ActionId {
	case cancelActionId:
		actOnPage = o.runActions.CancelRunsByExternalIds
	case replayActionId:
		actOnPage = o.runActions.ReplayRunsByExternalIds
	default:
		return 0, fmt.Errorf("unknown action %s", action.ActionId)
	}

	taskExternalId, err := uuid.Parse(action.TaskRunExternalId)

	if err != nil {
		return 0, fmt.Errorf("invalid task run external id %q: %w", action.TaskRunExternalId, err)
	}

	durable, err := o.OpenDurable(ctx, taskExternalId, action.GetDurableTaskInvocationCount())

	if err != nil {
		return 0, fmt.Errorf("could not open durable session: %w", err)
	}

	defer func() { _ = durable.Close() }()

	externalIds := input.ExternalIds

	if len(input.Filter) > 0 {
		filter := &v1.TasksFilter{}

		if err := protojson.Unmarshal(input.Filter, filter); err != nil {
			return 0, fmt.Errorf("could not decode filter: %w", err)
		}

		// The matching runs are memoized because acting on a run can move it out of the filter, so
		// a later invocation that listed them again would skip the pages this one had not reached.
		memoizedExternalIds, err := memoize(ctx, durable, "matching_run_external_ids", func() ([]byte, error) {
			matching, err := o.runActions.ListRunExternalIdsMatchingFilter(ctx, input.TargetTenantId, filter)

			if err != nil {
				return nil, err
			}

			return json.Marshal(matching)
		})

		if err != nil {
			return 0, err
		}

		if err := json.Unmarshal(memoizedExternalIds, &externalIds); err != nil {
			return 0, fmt.Errorf("could not decode memoized run external ids: %w", err)
		}
	}

	for pageStart := 0; pageStart < len(externalIds); pageStart += pageSize {
		page := externalIds[pageStart:min(pageStart+pageSize, len(externalIds))]

		_, err := memoize(ctx, durable, fmt.Sprintf("page_starting_at_%d", pageStart), func() ([]byte, error) {
			return []byte("{}"), actOnPage(ctx, input.TargetTenantId, page)
		})

		if err != nil {
			return pageStart, err
		}
	}

	return len(externalIds), nil
}

func memoize(ctx context.Context, durable operator.DurableChannel, key string, compute func() ([]byte, error)) ([]byte, error) {
	err := durable.Send(ctx, &v1.DurableTaskRequest{
		Message: &v1.DurableTaskRequest_Memo{Memo: &v1.DurableTaskMemoRequest{Key: []byte(key)}},
	})

	if err != nil {
		return nil, fmt.Errorf("could not send memo request %s: %w", key, err)
	}

	var memoAck *v1.DurableTaskEventMemoAckResponse

	for memoAck == nil {
		resp, err := durable.Recv(ctx)

		if err != nil {
			return nil, fmt.Errorf("could not receive memo ack %s: %w", key, err)
		}

		switch m := resp.GetMessage().(type) {
		case *v1.DurableTaskResponse_MemoAck:
			memoAck = m.MemoAck
		case *v1.DurableTaskResponse_Error:
			return nil, fmt.Errorf("durable task error on memo %s: %s", key, m.Error.GetErrorMessage())
		case *v1.DurableTaskResponse_ServerEvict:
			return nil, fmt.Errorf("invocation evicted: %s", m.ServerEvict.GetReason())
		}
	}

	// A memo that an earlier invocation requested but never stored exists with no payload.
	if memoAck.GetMemoAlreadyExisted() && len(memoAck.GetMemoResultPayload()) > 0 {
		return memoAck.GetMemoResultPayload(), nil
	}

	payload, err := compute()

	if err != nil {
		return nil, err
	}

	err = durable.Send(ctx, &v1.DurableTaskRequest{
		Message: &v1.DurableTaskRequest_CompleteMemo{CompleteMemo: &v1.DurableTaskCompleteMemoRequest{
			Ref:     memoAck.GetRef(),
			MemoKey: []byte(key),
			Payload: payload,
		}},
	})

	if err != nil {
		return nil, fmt.Errorf("could not store memo %s: %w", key, err)
	}

	return payload, nil
}
