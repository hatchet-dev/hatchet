package bulkrunactions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/rs/zerolog"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/hatchet-dev/hatchet/internal/services/dispatcher/contracts"
	v1 "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/pkg/operator"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

const (
	OperatorName = "hatchet-bulk-run-actions"

	slots = 100

	cancelPageSize = 5000

	sleepBeforeFinishedCheck = 500 * time.Millisecond

	sleepBeforeFinishedCheckOfPagesWithoutStoredSleep = time.Second

	maxWaitForPageToFinish = time.Minute

	replayPageSize = 100

	taskTimeout = "24h"

	taskScheduleTimeout = "24h"

	maxRetries = 5

	// The key is released when the run finishes. This is only how long it lives when the run never does.
	idempotencyKeyTTL = 48 * time.Hour

	// An engine older than the idempotency config can trigger this workflow version during a rolling deploy.
	// Its input has no key, and an expression that fails to evaluate starts the run as failed.
	idempotencyKeyExpression = "has(input.filter_idempotency_key) ? input.filter_idempotency_key : input.filter.until"

	pagesBetweenProgressLogs = 100

	initialListWindow = time.Hour

	minListWindow = time.Minute

	maxListWindow = 30 * 24 * time.Hour

	maxListDurationToDoubleWindow = 5 * time.Second
)

type Input struct {
	Filter               json.RawMessage `json:"filter"`
	FilterIdempotencyKey string          `json:"filter_idempotency_key"`
}

type Output struct {
	RunCount int `json:"run_count"`
}

type filterPage struct {
	LastListedRun              *repository.IdInsertedAt `json:"last_listed_run,omitempty"`
	LastCancelledRunExternalId *uuid.UUID               `json:"last_cancelled_run_external_id,omitempty"`
	RunCount                   int                      `json:"run_count"`
	// A resumed invocation has to repeat the exact sleeps of the page, also after a deploy that changes their duration.
	SleepBeforeFinishedCheck time.Duration `json:"sleep_before_finished_check,omitempty"`
}

type RunActions interface {
	ListRunsMatchingFilter(ctx context.Context, tenantId uuid.UUID, filter *v1.TasksFilter, listedAfterRun *repository.IdInsertedAt, limit int) ([]uuid.UUID, *repository.IdInsertedAt, error)
	// CancelRunsByExternalIds only publishes the cancellations. It returns the run whose cancellation was published last.
	CancelRunsByExternalIds(ctx context.Context, tenantId uuid.UUID, externalIds []uuid.UUID) (*uuid.UUID, error)
	HasRunFinished(ctx context.Context, tenantId uuid.UUID, externalId uuid.UUID) (bool, error)
	ReplayRunsByExternalIds(ctx context.Context, tenantId uuid.UUID, externalIds []uuid.UUID) error
}

type Operator struct {
	*operator.SharedOperator[struct{}]

	runActions RunActions

	ctx    context.Context
	cancel context.CancelFunc
}

func New(op *sqlcv1.V1Operator, l *zerolog.Logger, runActions RunActions) (*Operator, error) {
	shared, err := operator.NewSharedOperator(op, l, nil, struct{}{})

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

	_, err := o.UpdateWorkerActions(ctx, repository.BulkRunActionIds)

	return err
}

func ValidateNoReservedNames(workflowName string, actionIds ...string) error {
	for _, reservedName := range repository.BulkRunActionWorkflowNames {
		if strings.EqualFold(workflowName, reservedName) {
			return fmt.Errorf("workflow name %s is reserved", workflowName)
		}
	}

	for _, actionId := range actionIds {
		for _, reservedActionId := range repository.BulkRunActionIds {
			if strings.EqualFold(actionId, reservedActionId) {
				return fmt.Errorf("action %s is reserved", actionId)
			}
		}
	}

	return nil
}

func WorkflowVersion(name string) *v1.CreateWorkflowVersionRequest {
	idempotencyMethod := v1.IdempotencyMethod_STATUS
	scheduleTimeout := taskScheduleTimeout
	backoffFactor := float32(2)
	backoffMaxSeconds := int32(300)

	return &v1.CreateWorkflowVersionRequest{
		Name: name,
		Tasks: []*v1.CreateTaskOpts{{
			ReadableId: name,
			Action:     name + ":" + name,
			Timeout:    taskTimeout,
			IsDurable:  true,

			ScheduleTimeout: &scheduleTimeout,

			Retries:           maxRetries,
			BackoffFactor:     &backoffFactor,
			BackoffMaxSeconds: &backoffMaxSeconds,
		}},
		Idempotency: &v1.IdempotencyConfig{
			Expression: idempotencyKeyExpression,
			TtlMs:      idempotencyKeyTTL.Milliseconds(),
			Method:     &idempotencyMethod,
		},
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

	runCount, err := o.execute(ctx, action, &l)

	switch {
	case err == nil:
		output, err := json.Marshal(Output{RunCount: runCount})

		if err != nil {
			l.Error().Err(err).Msg("could not marshal bulk run action output")
		}

		if err := o.SendCompleted(action, output); err != nil {
			l.Error().Err(err).Msg("could not report bulk run action completed")
		}
	case o.ctx.Err() != nil || errors.Is(err, operator.ErrInvocationEvicted):
		// Reporting a result here would end the task for the invocation that takes over from this one.
		l.Warn().Err(err).Msg("bulk run action interrupted by operator shutdown or eviction")
	case ctx.Err() != nil:
		if err := o.SendCancelled(action); err != nil {
			l.Error().Err(err).Msg("could not report bulk run action cancelled")
		}
	default:
		l.Error().Err(err).Int("run_count", runCount).Msg("bulk run action failed")

		if err := o.SendFailed(action, "internal error while running the bulk action", false); err != nil {
			l.Error().Err(err).Msg("could not report bulk run action failed")
		}
	}
}

func (o *Operator) execute(ctx context.Context, action *contracts.AssignedAction, l *zerolog.Logger) (int, error) {
	parsedAction, err := o.parseBulkAction(action)

	if err != nil {
		return 0, err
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

	runCount := 0

	var listedAfterRun *repository.IdInsertedAt

	listWindow := initialListWindow

	for pageNumber := 0; ; pageNumber++ {
		// The last page only finds that the whole range is listed, so it has no label and the dashboard hides it.
		pageLabel := ""

		if !hasListedWholeRange(parsedAction.filter, listedAfterRun) {
			listedBefore := parsedAction.filter.Until.AsTime()

			if listedAfterRun != nil {
				listedBefore = time.UnixMicro(listedAfterRun.InsertedAtUnixMicros)
			}

			pageLabel = fmt.Sprintf("%s runs created before %s (%d runs so far)", parsedAction.presentParticiple, listedBefore.UTC().Format(time.RFC3339), runCount)
		}

		page, err := operator.Memo(ctx, durable, fmt.Sprintf("filter_page_%d", pageNumber), pageLabel, func() (filterPage, error) {
			if hasListedWholeRange(parsedAction.filter, listedAfterRun) {
				return filterPage{}, nil
			}

			runs, err := o.listRunsInWindow(ctx, parsedAction, listedAfterRun, listWindow, l)

			if err != nil {
				return filterPage{}, err
			}

			listWindow = runs.nextListWindow

			return o.actOnListedRuns(ctx, parsedAction, runs)
		})

		if err != nil {
			return runCount, err
		}

		if page.LastListedRun == nil {
			return runCount, nil
		}

		runCount += page.RunCount
		listedAfterRun = page.LastListedRun

		if (pageNumber+1)%pagesBetweenProgressLogs == 0 {
			l.Info().Int("run_count", runCount).Msg("bulk run action in progress")
		}

		if page.LastCancelledRunExternalId != nil {
			if err := o.waitForRunToFinish(ctx, durable, pageNumber, *page.LastCancelledRunExternalId, page.SleepBeforeFinishedCheck, l); err != nil {
				return runCount, err
			}
		}
	}
}

func (o *Operator) waitForRunToFinish(ctx context.Context, durable operator.DurableChannel, pageNumber int, externalId uuid.UUID, sleepBeforeCheck time.Duration, l *zerolog.Logger) error {
	if sleepBeforeCheck == 0 {
		sleepBeforeCheck = sleepBeforeFinishedCheckOfPagesWithoutStoredSleep
	}

	for check := range int(maxWaitForPageToFinish / sleepBeforeCheck) {
		if err := operator.SleepFor(ctx, durable, sleepBeforeCheck); err != nil {
			return err
		}

		// The result is memoized because it decides how many sleeps a resumed invocation has to repeat.
		hasFinished, err := operator.Memo(ctx, durable, fmt.Sprintf("filter_page_%d_finished_check_%d", pageNumber, check), "", func() (bool, error) {
			return o.runActions.HasRunFinished(ctx, o.TenantId(), externalId)
		})

		if err != nil {
			return err
		}

		if hasFinished {
			return nil
		}
	}

	l.Warn().Str("run_external_id", externalId.String()).Msg("last cancelled run of the page has not finished, continuing with the next page")

	return nil
}

type bulkAction struct {
	filter   *v1.TasksFilter
	pageSize int
	// presentParticiple starts the label of each page in the dashboard, e.g. "Cancelling runs created before ... (10000 runs so far)".
	presentParticiple string
	actOnRuns         func(ctx context.Context, tenantId uuid.UUID, externalIds []uuid.UUID) (lastCancelledRunExternalId *uuid.UUID, err error)
}

func (o *Operator) parseBulkAction(action *contracts.AssignedAction) (bulkAction, error) {
	var payload struct {
		Input Input `json:"input"`
	}

	if err := json.Unmarshal([]byte(action.ActionPayload), &payload); err != nil {
		return bulkAction{}, fmt.Errorf("could not decode input: %w", err)
	}

	filter := &v1.TasksFilter{}

	if err := protojson.Unmarshal(payload.Input.Filter, filter); err != nil {
		return bulkAction{}, fmt.Errorf("could not decode filter: %w", err)
	}

	if filter.Until == nil {
		return bulkAction{}, errors.New("filter must have until")
	}

	switch action.ActionId {
	case repository.BulkCancelActionId:
		return bulkAction{
			filter:            filter,
			pageSize:          cancelPageSize,
			presentParticiple: "Cancelling",
			actOnRuns:         o.runActions.CancelRunsByExternalIds,
		}, nil
	case repository.BulkReplayActionId:
		return bulkAction{
			filter:            filter,
			pageSize:          replayPageSize,
			presentParticiple: "Replaying",
			actOnRuns: func(ctx context.Context, tenantId uuid.UUID, externalIds []uuid.UUID) (*uuid.UUID, error) {
				return nil, o.runActions.ReplayRunsByExternalIds(ctx, tenantId, externalIds)
			},
		}, nil
	default:
		return bulkAction{}, fmt.Errorf("unknown action %s", action.ActionId)
	}
}

type listedRuns struct {
	externalIds    []uuid.UUID
	lastListedRun  *repository.IdInsertedAt
	nextListWindow time.Duration
}

func hasListedWholeRange(filter *v1.TasksFilter, listedAfterRun *repository.IdInsertedAt) bool {
	return listedAfterRun != nil && listedAfterRun.ID == 0 && listedAfterRun.InsertedAtUnixMicros <= filter.Since.AsTime().UnixMicro()
}

// listRunsInWindow lists one window of the filter's time range, because a query over the whole range reads
// every run in it when few of them match, and times out.
func (o *Operator) listRunsInWindow(ctx context.Context, action bulkAction, listedAfterRun *repository.IdInsertedAt, listWindow time.Duration, l *zerolog.Logger) (listedRuns, error) {
	since, until := action.filter.Since.AsTime(), action.filter.Until.AsTime()

	if listedAfterRun != nil {
		until = time.UnixMicro(listedAfterRun.InsertedAtUnixMicros)
	}

	for {
		windowStart := until.Add(-listWindow)

		if windowStart.Before(since) {
			windowStart = since
		}

		windowFilter := proto.Clone(action.filter).(*v1.TasksFilter)
		windowFilter.Since = timestamppb.New(windowStart)
		windowFilter.Until = timestamppb.New(until)

		listStartedAt := time.Now()

		externalIds, lastListedRun, err := o.runActions.ListRunsMatchingFilter(ctx, o.TenantId(), windowFilter, listedAfterRun, action.pageSize)

		if listedDuration := until.Sub(windowStart); isStatementTimeout(err) && listedDuration > minListWindow {
			l.Warn().Err(err).Dur("listed_duration", listedDuration).Msg("listing runs for bulk run action timed out, retrying with half the window")
			listWindow = listedDuration / 2

			continue
		}

		if err != nil {
			return listedRuns{}, fmt.Errorf("could not list runs: %w", err)
		}

		if len(externalIds) == action.pageSize {
			return listedRuns{externalIds: externalIds, lastListedRun: lastListedRun, nextListWindow: listWindow}, nil
		}

		if time.Since(listStartedAt) < maxListDurationToDoubleWindow {
			listWindow = min(listWindow*2, maxListWindow)
		}

		return listedRuns{
			externalIds: externalIds,
			// Run ids start at 1, so id 0 continues with the runs inserted before windowStart.
			lastListedRun:  &repository.IdInsertedAt{ID: 0, InsertedAtUnixMicros: windowStart.UnixMicro()},
			nextListWindow: listWindow,
		}, nil
	}
}

func isStatementTimeout(err error) bool {
	var pgErr *pgconn.PgError

	return errors.As(err, &pgErr) && pgErr.Code == pgerrcode.QueryCanceled
}

func (o *Operator) actOnListedRuns(ctx context.Context, action bulkAction, runs listedRuns) (filterPage, error) {
	if len(runs.externalIds) == 0 {
		return filterPage{LastListedRun: runs.lastListedRun}, nil
	}

	lastCancelledRunExternalId, err := action.actOnRuns(ctx, o.TenantId(), runs.externalIds)

	if err != nil {
		return filterPage{}, err
	}

	return filterPage{
		LastListedRun:              runs.lastListedRun,
		LastCancelledRunExternalId: lastCancelledRunExternalId,
		RunCount:                   len(runs.externalIds),
		SleepBeforeFinishedCheck:   sleepBeforeFinishedCheck,
	}, nil
}
