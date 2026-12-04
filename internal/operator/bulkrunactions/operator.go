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
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

const (
	OperatorName = "hatchet-bulk-run-actions"

	CancelWorkflowName = "hatchet-bulk-cancel"
	ReplayWorkflowName = "hatchet-bulk-replay"

	cancelActionId = CancelWorkflowName + ":" + CancelWorkflowName
	replayActionId = ReplayWorkflowName + ":" + ReplayWorkflowName

	slots = 10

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
	CancelRuns(ctx context.Context, tenantId uuid.UUID, externalIds []uuid.UUID, filter *v1.TasksFilter) (int, error)
	ReplayRuns(ctx context.Context, tenantId uuid.UUID, externalIds []uuid.UUID, filter *v1.TasksFilter) (int, error)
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
		SlotConfig: map[string]int32{"default": slots},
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

		go func() {
			defer release()

			o.run(action)
		}()
	case contracts.ActionType_CANCEL_STEP_RUN:
		o.CancelTask(action.TaskRunExternalId)
	case contracts.ActionType_START_GET_GROUP_KEY, contracts.ActionType_START_BATCH:
	}

	return nil
}

func (o *Operator) run(action *contracts.AssignedAction) {
	l := o.Logger().With().Str("task_run_external_id", action.TaskRunExternalId).Str("action_id", action.ActionId).Logger()

	ctx, unregister := o.RegisterCancellableContext(o.ctx, action.TaskRunExternalId)
	defer unregister()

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

	var filter *v1.TasksFilter

	if len(input.Filter) > 0 {
		filter = &v1.TasksFilter{}

		if err := protojson.Unmarshal(input.Filter, filter); err != nil {
			return 0, fmt.Errorf("could not decode filter: %w", err)
		}
	}

	switch action.ActionId {
	case cancelActionId:
		return o.runActions.CancelRuns(ctx, input.TargetTenantId, input.ExternalIds, filter)
	case replayActionId:
		return o.runActions.ReplayRuns(ctx, input.TargetTenantId, input.ExternalIds, filter)
	default:
		return 0, fmt.Errorf("unknown action %s", action.ActionId)
	}
}
