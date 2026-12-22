package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"go.opentelemetry.io/otel/attribute"

	"github.com/google/cel-go/cel"
	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/internal/enumerables"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

type CandidateEventMatch struct {
	// A UUID for the event
	ID uuid.UUID

	// A timestamp for the event
	EventTimestamp time.Time

	// Key for the event
	Key string

	// Resource hint for the event
	ResourceHint *string

	// Data for the event
	Data []byte

	PayloadReferenceId *uuid.UUID
}

type ExternalCreateSignalMatchOpts struct {
	Conditions []CreateExternalSignalConditionOpt `validate:"required,min=1,dive"`

	SignalTaskId int64 `validate:"required,gt=0"`

	SignalTaskInsertedAt pgtype.Timestamptz

	SignalExternalId uuid.UUID `validate:"required"`

	SignalTaskExternalId uuid.UUID `validate:"required"`

	SignalKey string `validate:"required"`

	// Optional durable event log entry fields for durable WAIT_FOR
	DurableEventLogEntryNodeId   *int64
	DurableEventLogEntryBranchId *int64
}

type CreateExternalSignalConditionKind string

const (
	CreateExternalSignalConditionKindSLEEP     CreateExternalSignalConditionKind = "SLEEP"
	CreateExternalSignalConditionKindUSEREVENT CreateExternalSignalConditionKind = "USER_EVENT"
)

type CreateExternalSignalConditionOpt struct {
	Kind CreateExternalSignalConditionKind `validate:"required, oneof=SLEEP USER_EVENT"`

	ReadableDataKey string `validate:"required"`

	OrGroupId uuid.UUID `validate:"required"`

	UserEventKey *string

	UserEventScope *string

	UserEventConsiderEventsSince *time.Time

	SleepFor *string `validate:"omitempty,duration"`

	Expression string
}

type CreateMatchOpts struct {
	Kind sqlcv1.V1MatchKind

	ExistingMatchData []byte

	Conditions []GroupMatchCondition

	TriggerDAGId *int64

	TriggerDAGInsertedAt pgtype.Timestamptz

	TriggerExternalId *uuid.UUID

	TriggerWorkflowRunId *uuid.UUID

	TriggerStepId *uuid.UUID

	TriggerStepIndex pgtype.Int8

	TriggerExistingTaskId *int64

	TriggerExistingTaskInsertedAt pgtype.Timestamptz

	TriggerParentTaskExternalId *uuid.UUID

	TriggerParentTaskId pgtype.Int8

	TriggerParentTaskInsertedAt pgtype.Timestamptz

	TriggerChildIndex pgtype.Int8

	TriggerChildKey pgtype.Text

	TriggerPriority pgtype.Int4

	TriggerEventExternalId *uuid.UUID

	TriggerEventKey pgtype.Text

	TriggerDesiredWorkerLabels []byte

	SignalTaskId *int64

	SignalTaskInsertedAt pgtype.Timestamptz

	SignalTaskExternalId *uuid.UUID

	SignalExternalId *uuid.UUID

	SignalKey *string

	// Optional durable event log fields for durable WAIT_FOR
	DurableEventLogEntryNodeId   *int64
	DurableEventLogEntryBranchId *int64
}

type EventMatchResults struct {
	// The list of tasks which were created from the matches
	CreatedTasks []*V1TaskWithPayload

	// The list of tasks which were replayed from the matches
	ReplayedTasks []*V1TaskWithPayload

	// The list of satisfied durable event log entries from matches
	SatisfiedDurableEventLogEntries []SatisfiedEntry
}

type GroupMatchCondition struct {
	GroupId uuid.UUID `validate:"required"`

	EventType sqlcv1.V1EventType

	EventKey string

	// (optional) a hint for querying the event data
	EventResourceHint *string

	// the data key which gets inserted into the returned data from a satisfied match condition
	ReadableDataKey string

	Expression string

	Action enums.V1MatchConditionAction

	// (optional) the data which was used to satisfy the condition (relevant for replays)
	Data []byte
}

type SatisfiedEntry struct {
	DurableTaskInsertedAt pgtype.Timestamptz
	Data                  []byte
	ChildTaskIsFailure    bool
	ChildTaskErrorMessage *string
	DurableTaskId         int64
	NodeId                int64
	BranchId              int64
	SatisfiedOrder        *int64
	InvocationCount       int32
	DurableTaskExternalId uuid.UUID
	// RedeliveryCount is non-zero only when this entry is being re-dispatched from the
	// dead-letter path; it bounds that retry loop.
	RedeliveryCount int32
}

type MatchRepository interface {
	RegisterSignalMatchConditions(ctx context.Context, tenantId uuid.UUID, eventMatches []ExternalCreateSignalMatchOpts) error

	ProcessUserEventMatches(ctx context.Context, tenantId uuid.UUID, events []CandidateEventMatch) (*EventMatchResults, error)
	ProcessInternalEventMatches(ctx context.Context, tenantId uuid.UUID, events []CandidateEventMatch) (*EventMatchResults, error)

	EvalBoolExpr(ctx context.Context, expr string, vars map[string]interface{}) (bool, error)
}

type MatchRepositoryImpl struct {
	*sharedRepository
}

func newMatchRepository(s *sharedRepository) MatchRepository {
	return &MatchRepositoryImpl{
		sharedRepository: s,
	}
}

func (r *sharedRepository) EvalBoolExpr(ctx context.Context, expr string, vars map[string]interface{}) (bool, error) {
	return r.boolExprEvaluator.EvalBoolExpr(ctx, expr, vars)
}

func (r *sharedRepository) registerSignalMatchConditions(ctx context.Context, tx sqlcv1.DBTX, tenantId uuid.UUID, signalMatches []ExternalCreateSignalMatchOpts) error {
	eventMatches := make([]CreateMatchOpts, 0, len(signalMatches))

	for _, signalMatch := range signalMatches {
		conditions := make([]GroupMatchCondition, 0, len(signalMatch.Conditions))

		for _, condition := range signalMatch.Conditions {
			switch condition.Kind {
			case CreateExternalSignalConditionKindSLEEP:
				if condition.SleepFor == nil {
					return fmt.Errorf("sleep condition requires a duration")
				}

				c, err := r.durableSleepCondition(
					ctx,
					tx,
					tenantId,
					condition.OrGroupId,
					condition.ReadableDataKey,
					*condition.SleepFor,
					enums.V1MatchConditionActionCREATE,
				)

				if err != nil {
					return err
				}

				conditions = append(conditions, *c)
			case CreateExternalSignalConditionKindUSEREVENT:
				if condition.UserEventKey == nil {
					return fmt.Errorf("user event condition requires a user event key")
				}

				userEventCondition := r.userEventCondition(
					condition.OrGroupId,
					condition.ReadableDataKey,
					*condition.UserEventKey,
					condition.Expression,
					enums.V1MatchConditionActionCREATE,
				)
				userEventCondition.EventResourceHint = condition.UserEventScope
				conditions = append(conditions, userEventCondition)
			}
		}

		taskId := signalMatch.SignalTaskId
		externalId := signalMatch.SignalExternalId
		signalKey := signalMatch.SignalKey

		eventMatches = append(eventMatches, CreateMatchOpts{
			Kind:                         sqlcv1.V1MatchKindSIGNAL,
			Conditions:                   conditions,
			SignalTaskId:                 &taskId,
			SignalTaskInsertedAt:         signalMatch.SignalTaskInsertedAt,
			SignalTaskExternalId:         &signalMatch.SignalTaskExternalId,
			SignalExternalId:             &externalId,
			SignalKey:                    &signalKey,
			DurableEventLogEntryNodeId:   signalMatch.DurableEventLogEntryNodeId,
			DurableEventLogEntryBranchId: signalMatch.DurableEventLogEntryBranchId,
		})
	}

	return r.createEventMatches(ctx, tx, tenantId, eventMatches)
}

func (m *MatchRepositoryImpl) RegisterSignalMatchConditions(ctx context.Context, tenantId uuid.UUID, signalMatches []ExternalCreateSignalMatchOpts) error {
	db := m.pool.ForTenant(tenantId)

	// TODO: ADD BACK VALIDATION
	// if err := m.v.Validate(signalMatches); err != nil {
	// 	return err
	// }

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, db, m.l)

	if err != nil {
		return err
	}

	defer rollback()

	if err = m.registerSignalMatchConditions(ctx, tx, tenantId, signalMatches); err != nil {
		return err
	}

	if err = commit(ctx); err != nil {
		return err
	}

	return nil
}

// ownedTaskInputStoreOpts skips tasks that read their input from their run's payload row.
func ownedTaskInputStoreOpts(tasks []*V1TaskWithPayload) []StorePayloadOpts {
	storePayloadOpts := make([]StorePayloadOpts, 0, len(tasks))

	for _, task := range tasks {
		if task.PayloadReferenceID != nil {
			continue
		}

		storePayloadOpts = append(storePayloadOpts, PayloadRef[TaskInputShape]{
			Id:         task.ID,
			InsertedAt: task.InsertedAt,
			ExternalId: task.ExternalID,
			TenantId:   task.TenantID,
		}.StoreOpts(NewPayload[TaskInputShape](task.TaskInputPayload)))
	}

	return storePayloadOpts
}

// ProcessInternalEventMatches processes a list of internal events
func (m *MatchRepositoryImpl) ProcessInternalEventMatches(ctx context.Context, tenantId uuid.UUID, events []CandidateEventMatch) (*EventMatchResults, error) {
	db := m.pool.ForTenant(tenantId)

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, db, m.l)

	if err != nil {
		return nil, err
	}

	defer rollback()

	res, err := m.processEventMatches(ctx, tx, tenantId, events, sqlcv1.V1EventTypeINTERNAL)

	if err != nil {
		return nil, err
	}

	storePayloadOpts := ownedTaskInputStoreOpts(res.CreatedTasks)

	if len(storePayloadOpts) > 0 {
		err = m.payloadStore.Store(ctx, tx, storePayloadOpts...)

		if err != nil {
			return nil, fmt.Errorf("failed to store payloads for created tasks for internal event matches: %w", err)
		}
	}

	if err := commit(ctx); err != nil {
		return nil, err
	}

	return res, nil
}

// ProcessUserEventMatches processes a list of user events
func (m *MatchRepositoryImpl) ProcessUserEventMatches(ctx context.Context, tenantId uuid.UUID, events []CandidateEventMatch) (*EventMatchResults, error) {
	db := m.pool.ForTenant(tenantId)

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, db, m.l)

	if err != nil {
		return nil, err
	}

	defer rollback()

	res, err := m.processEventMatches(ctx, tx, tenantId, events, sqlcv1.V1EventTypeUSER)

	if err != nil {
		return nil, err
	}

	storePayloadOpts := ownedTaskInputStoreOpts(res.CreatedTasks)

	if len(storePayloadOpts) > 0 {
		err = m.payloadStore.Store(ctx, tx, storePayloadOpts...)

		if err != nil {
			return nil, fmt.Errorf("failed to store payloads for created tasks for user event matches: %w", err)
		}
	}

	if err := commit(ctx); err != nil {
		return nil, err
	}

	return res, nil
}

type DurableTaskNodeIdKey struct {
	DurableTaskInsertedAt time.Time
	DurableTaskId         int64
	NodeId                int64
	BranchId              int64
}

func (m *sharedRepository) processEventMatches(ctx context.Context, tx sqlcv1.DBTX, tenantId uuid.UUID, events []CandidateEventMatch, eventType sqlcv1.V1EventType) (*EventMatchResults, error) {
	return m.processEventMatchesForTarget(ctx, tx, tenantId, events, eventType, nil)
}

func (m *sharedRepository) processEventMatchesForTarget(ctx context.Context, tx sqlcv1.DBTX, tenantId uuid.UUID, events []CandidateEventMatch, eventType sqlcv1.V1EventType, targetMatchID *int64) (*EventMatchResults, error) {
	start := time.Now()

	res := &EventMatchResults{}

	eventKeysWithHints := make([]string, 0, len(events))
	eventKeysWithoutHints := make([]string, 0, len(events))
	resourceHints := make([]string, 0, len(events))
	payloadReferenceIds := make([]uuid.UUID, 0, len(events))

	type eventKeyWithHint struct {
		key                string
		hint               string
		payloadReferenceId uuid.UUID
	}

	uniqueEventKeysWithHints := make(map[eventKeyWithHint]struct{})
	uniqueEventKeysWithoutHints := make(map[string]struct{})

	for _, event := range events {
		// User event conditions without a resource hint match every scope.
		if eventType == sqlcv1.V1EventTypeUSER || event.ResourceHint == nil {
			if _, ok := uniqueEventKeysWithoutHints[event.Key]; !ok {
				uniqueEventKeysWithoutHints[event.Key] = struct{}{}
				eventKeysWithoutHints = append(eventKeysWithoutHints, event.Key)
			}
		}

		if event.ResourceHint != nil {
			keyWithHint := eventKeyWithHint{key: event.Key, hint: *event.ResourceHint}

			if event.PayloadReferenceId != nil {
				keyWithHint.payloadReferenceId = *event.PayloadReferenceId
			}

			if _, ok := uniqueEventKeysWithHints[keyWithHint]; ok {
				continue
			}

			uniqueEventKeysWithHints[keyWithHint] = struct{}{}
			eventKeysWithHints = append(eventKeysWithHints, event.Key)
			resourceHints = append(resourceHints, *event.ResourceHint)
			payloadReferenceIds = append(payloadReferenceIds, keyWithHint.payloadReferenceId)
		}
	}

	var matchConditions []*sqlcv1.ListMatchConditionsForEventRow

	if len(eventKeysWithHints) > 0 {
		matchConditionsWithHints, payloadRows, err := m.queries.ListMatchConditionsForEventWithHint(
			ctx,
			tx,
			sqlcv1.ListMatchConditionsForEventWithHintParams{
				Tenantid:            tenantId,
				Eventtype:           eventType,
				Eventkeys:           eventKeysWithHints,
				Eventresourcehints:  resourceHints,
				Payloadreferenceids: payloadReferenceIds,
			},
		)

		if err != nil {
			return nil, fmt.Errorf("failed to list match conditions with hints for event: %w", err)
		}

		events, err = m.resolveReferencedEventData(ctx, tx, tenantId, events, matchConditionsWithHints, payloadRows)

		if err != nil {
			return nil, err
		}

		matchConditions = append(matchConditions, matchConditionsWithHints...)
	}

	if len(eventKeysWithoutHints) > 0 {
		matchConditionsWithoutHints, err := m.queries.ListMatchConditionsForEventWithoutHint(
			ctx,
			tx,
			sqlcv1.ListMatchConditionsForEventWithoutHintParams{
				Tenantid:  tenantId,
				Eventtype: eventType,
				Eventkeys: eventKeysWithoutHints,
			},
		)

		if err != nil {
			return nil, fmt.Errorf("failed to list match conditions without hints for event: %w", err)
		}

		matchConditions = append(matchConditions, matchConditionsWithoutHints...)
	}

	if targetMatchID != nil {
		matchConditions = slices.DeleteFunc(matchConditions, func(condition *sqlcv1.ListMatchConditionsForEventRow) bool {
			return condition.V1MatchID != *targetMatchID
		})
	}

	idsToEvents := make(map[uuid.UUID]CandidateEventMatch, len(events))

	for _, event := range events {
		idsToEvents[event.ID] = event
	}

	// pass match conditions through CEL expressions parser
	matches, err := m.processCELExpressions(ctx, events, matchConditions, eventType)

	if err != nil {
		return nil, err
	}

	if len(matches) == 0 {
		return res, nil
	}

	type eventIdWithTime struct {
		id        uuid.UUID
		timestamp time.Time
	}

	sortedEventIds := make([]eventIdWithTime, 0, len(matches))

	for eventId := range matches {
		sortedEventIds = append(sortedEventIds, eventIdWithTime{
			id:        eventId,
			timestamp: idsToEvents[eventId].EventTimestamp,
		})
	}

	slices.SortFunc(sortedEventIds, func(a, b eventIdWithTime) int {
		if a.timestamp.After(b.timestamp) {
			return -1
		} else if a.timestamp.Before(b.timestamp) {
			return 1
		}
		return 0
	})

	matchIds := make([]int64, 0, len(matches))
	conditionIds := make([]int64, 0, len(matches))
	datas := make([][]byte, 0, len(matches))

	for _, eid := range sortedEventIds {
		for _, condition := range matches[eid.id] {
			event, ok := idsToEvents[eid.id]

			if !ok {
				m.l.Error().Ctx(ctx).Msgf("event with id %s not found", eid.id)
				continue
			}

			matchIds = append(matchIds, condition.V1MatchID)
			conditionIds = append(conditionIds, condition.ID)
			datas = append(datas, event.Data)
		}
	}

	// update condition rows in the database
	satisfiedMatchIds, err := m.queries.GetSatisfiedMatchConditions(
		ctx,
		tx,
		sqlcv1.GetSatisfiedMatchConditionsParams{
			Matchids:     matchIds,
			Conditionids: conditionIds,
			Datas:        datas,
		},
	)

	if err != nil {
		return nil, fmt.Errorf("failed to get satisfied match conditions: %w", err)
	}

	satisfiedMatches := make([]*sqlcv1.SaveSatisfiedMatchConditionsRow, 0)

	if len(satisfiedMatchIds) > 0 {
		if err := sqlchelpers.DisableJITForTransaction(ctx, tx); err != nil {
			return nil, err
		}

		satisfiedMatches, err = m.queries.SaveSatisfiedMatchConditions(
			ctx,
			tx,
			satisfiedMatchIds,
		)

		if err != nil {
			return nil, fmt.Errorf("failed to save satisfied match conditions: %w", err)
		}
	}

	// get any DAG input and additional metadata for the tasks
	dagIds := make([]int64, 0, len(satisfiedMatches))
	dagInsertedAts := make([]pgtype.Timestamptz, 0, len(satisfiedMatches))

	signalIds := make([]int64, 0, len(satisfiedMatches))

	for _, match := range satisfiedMatches {
		if match.TriggerDagID.Valid && match.TriggerDagInsertedAt.Valid {
			dagIds = append(dagIds, match.TriggerDagID.Int64)
			dagInsertedAts = append(dagInsertedAts, match.TriggerDagInsertedAt)
		}

		if match.SignalTaskID.Valid {
			signalIds = append(signalIds, match.SignalTaskID.Int64)
		}
	}

	tasks := make([]*V1TaskWithPayload, 0)

	if len(dagIds) > 0 {
		dagInputDatas, err := m.queries.GetDAGData(ctx, tx, sqlcv1.GetDAGDataParams{
			Dagids:           dagIds,
			Daginsertedats:   dagInsertedAts,
			Mindaginsertedat: sqlchelpers.MinTimestamptz(dagInsertedAts),
		})

		if err != nil {
			return nil, fmt.Errorf("failed to get DAG data: %w", err)
		}

		retrievePayloadOpts := make([]PayloadRef[DAGInputShape], len(dagInputDatas))
		for i, dagData := range dagInputDatas {
			retrievePayloadOpts[i] = PayloadRef[DAGInputShape]{
				Id:                 dagData.DagID,
				InsertedAt:         dagData.DagInsertedAt,
				TenantId:           tenantId,
				ExternalId:         dagData.ExternalID,
				PayloadReferenceId: dagData.PayloadReferenceID,
			}
		}

		payloads, err := m.payloadStore.DAGInputs().Retrieve(ctx, tx, retrievePayloadOpts...)

		if err != nil {
			return nil, fmt.Errorf("failed to retrieve dag input payloads: %w", err)
		}

		dagIdsToInput := make(map[int64][]byte)
		dagIdsToMetadata := make(map[int64][]byte)
		dagIdsToDesiredWorkerLabels := make(map[int64][]byte)
		dagIdsToPayloadReferenceId := make(map[int64]*uuid.UUID)

		for _, dagData := range dagInputDatas {
			retrieveOpts := PayloadRef[DAGInputShape]{
				Id:                 dagData.DagID,
				InsertedAt:         dagData.DagInsertedAt,
				TenantId:           tenantId,
				ExternalId:         dagData.ExternalID,
				PayloadReferenceId: dagData.PayloadReferenceID,
			}

			dagIdsToInput[dagData.DagID] = RetrievePayloadOrFallback(payloads, retrieveOpts, dagData.Input).Bytes()
			dagIdsToMetadata[dagData.DagID] = dagData.AdditionalMetadata
			dagIdsToDesiredWorkerLabels[dagData.DagID] = dagData.DesiredWorkerLabels
			dagIdsToPayloadReferenceId[dagData.DagID] = dagData.PayloadReferenceID
		}

		// determine which tasks to create based on step ids
		createTaskOpts := make([]CreateTaskOpts, 0, len(satisfiedMatches))
		replayTaskOpts := make([]ReplayTaskOpts, 0, len(satisfiedMatches))

		dependentMatches := make([]*sqlcv1.SaveSatisfiedMatchConditionsRow, 0)

		for _, match := range satisfiedMatches {
			if match.TriggerStepID != nil && match.TriggerExternalID != nil {
				if match.Action == enums.V1MatchConditionActionCREATEMATCH {
					dependentMatches = append(dependentMatches, match)
					continue
				}

				var input, additionalMetadata []byte

				if match.TriggerDagID.Valid {
					input = dagIdsToInput[match.TriggerDagID.Int64]
					additionalMetadata = dagIdsToMetadata[match.TriggerDagID.Int64]
				}

				matchData, err := NewMatchData(match.McAggregatedData)

				if err != nil {
					return nil, err
				}

				if match.TriggerExistingTaskID.Valid {
					opt := ReplayTaskOpts{
						TaskId:             match.TriggerExistingTaskID.Int64,
						InsertedAt:         match.TriggerExistingTaskInsertedAt,
						ExternalId:         *match.TriggerExternalID,
						StepId:             *match.TriggerStepID,
						AdditionalMetadata: additionalMetadata,
						InitialState:       sqlcv1.V1TaskInitialStateQUEUED,
					}

					switch matchData.Action() {
					case enums.V1MatchConditionActionQUEUE:
						opt.Input = m.newTaskInput(input, matchData, nil, nil)
						opt.InitialState = sqlcv1.V1TaskInitialStateQUEUED
					case enums.V1MatchConditionActionCANCEL:
						opt.InitialState = sqlcv1.V1TaskInitialStateCANCELLED
					case enums.V1MatchConditionActionSKIP:
						opt.InitialState = sqlcv1.V1TaskInitialStateSKIPPED
					case enums.V1MatchConditionActionCREATE, enums.V1MatchConditionActionCREATEMATCH:
					}

					replayTaskOpts = append(replayTaskOpts, opt)
				} else {
					opt := CreateTaskOpts{
						ExternalId:                *match.TriggerExternalID,
						WorkflowRunId:             *match.TriggerWorkflowRunID,
						StepId:                    *match.TriggerStepID,
						StepIndex:                 int(match.TriggerStepIndex.Int64),
						AdditionalMetadata:        additionalMetadata,
						InitialState:              sqlcv1.V1TaskInitialStateQUEUED,
						TriggeringEventExternalId: match.TriggerEventExternalID,
					}

					switch matchData.Action() {
					case enums.V1MatchConditionActionQUEUE:
						opt.Input = m.newTaskInput(input, matchData, nil, nil)
						opt.DesiredWorkerId = m.DesiredWorkerId(opt.Input)
						opt.InitialState = sqlcv1.V1TaskInitialStateQUEUED
					case enums.V1MatchConditionActionCANCEL:
						opt.InitialState = sqlcv1.V1TaskInitialStateCANCELLED
					case enums.V1MatchConditionActionSKIP:
						opt.InitialState = sqlcv1.V1TaskInitialStateSKIPPED
					case enums.V1MatchConditionActionCREATE, enums.V1MatchConditionActionCREATEMATCH:
					}

					if match.TriggerDagID.Valid && match.TriggerDagInsertedAt.Valid {
						opt.DagId = &match.TriggerDagID.Int64
						opt.DagInsertedAt = match.TriggerDagInsertedAt
						opt.PayloadReferenceId = m.sharedRunInputPayloadReferenceId(dagIdsToPayloadReferenceId[match.TriggerDagID.Int64])

						// Prefer labels stored on the match; fall back to the DAG for rows
						// created before the migration added trigger_desired_worker_labels.
						// fixme: remove this later when we've upgraded everyone and are sure there are no
						// more dags with desired worker labels only on the dag row
						rawLabels := match.TriggerDesiredWorkerLabels
						if len(rawLabels) == 0 {
							rawLabels = dagIdsToDesiredWorkerLabels[match.TriggerDagID.Int64]
						}

						if len(rawLabels) > 0 {
							var labels []*sqlcv1.GetDesiredLabelsRow
							if err := json.Unmarshal(rawLabels, &labels); err != nil {
								m.l.Error().Err(err).Msgf("failed to unmarshal desired worker labels for dag id %d and dag inserted at %s", *opt.DagId, opt.DagInsertedAt.Time)
							}

							for i, l := range labels {
								lCopy := *l
								lCopy.StepId = *match.TriggerStepID
								labels[i] = &lCopy
							}

							opt.DesiredWorkerLabels = labels
						}
					}

					if match.TriggerParentTaskExternalID != nil {
						opt.ParentTaskExternalId = match.TriggerParentTaskExternalID
					}

					if match.TriggerParentTaskID.Valid {
						opt.ParentTaskId = &match.TriggerParentTaskID.Int64
					}

					if match.TriggerParentTaskInsertedAt.Valid {
						opt.ParentTaskInsertedAt = &match.TriggerParentTaskInsertedAt.Time
					}

					if match.TriggerChildIndex.Valid {
						opt.ChildIndex = &match.TriggerChildIndex.Int64
					}

					if match.TriggerChildKey.Valid {
						opt.ChildKey = &match.TriggerChildKey.String
					}

					if match.TriggerPriority.Valid {
						opt.Priority = &match.TriggerPriority.Int32
					}

					if match.TriggerEventKey.Valid {
						opt.TriggeringEventKey = &match.TriggerEventKey.String
					}

					createTaskOpts = append(createTaskOpts, opt)
				}
			}
		}

		// create dependent matches
		if len(dependentMatches) > 0 {
			err = m.createAdditionalMatches(ctx, tx, tenantId, dependentMatches)

			if err != nil {
				return nil, fmt.Errorf("failed to create additional matches: %w", err)
			}
		}

		// create tasks
		tasks, err = m.createTasks(ctx, tx, tenantId, createTaskOpts)

		if err != nil {
			return nil, fmt.Errorf("failed to create tasks: %w", err)
		}

		if len(replayTaskOpts) > 0 {
			replayedTasks, err := m.replayTasks(ctx, tx, tenantId, replayTaskOpts)

			if err != nil {
				return nil, fmt.Errorf("failed to replay %d tasks: %w", len(replayTaskOpts), err)
			}

			res.ReplayedTasks = replayedTasks
		}
	}

	res.CreatedTasks = tasks

	durableTaskIds := make([]int64, 0)
	durableTaskInsertedAts := make([]pgtype.Timestamptz, 0)
	durableTaskNodeIds := make([]int64, 0)
	durableTaskBranchIds := make([]int64, 0)
	isFailures := make([]bool, 0)
	errorMessages := make([]string, 0)
	satisfiedKeys := make([][]byte, 0)
	payloadsToStore := make([]StorePayloadOpts, 0)
	idInsertedAtNodeIdToSatisfiedEntry := make(map[DurableTaskNodeIdKey]SatisfiedEntry)

	for _, match := range satisfiedMatches {
		durableTaskExternalId := match.SignalTaskExternalID
		durableTaskId := match.SignalTaskID
		durableTaskInsertedAt := match.SignalTaskInsertedAt
		nodeId := match.DurableEventLogEntryNodeID
		branchId := match.DurableEventLogEntryBranchID

		if nodeId.Valid && durableTaskExternalId != nil {

			key := DurableTaskNodeIdKey{
				DurableTaskId:         durableTaskId.Int64,
				DurableTaskInsertedAt: durableTaskInsertedAt.Time,
				NodeId:                nodeId.Int64,
				BranchId:              branchId.Int64,
			}

			isFailure, errorMessage, extractErr := ExtractFailureFromMatchData(match.McAggregatedData)

			if extractErr != nil {
				return nil, fmt.Errorf("failed to extract failure information from match data for durable task with external id %s, durable task id %d and durable task inserted at %s: %w", *durableTaskExternalId, durableTaskId.Int64, durableTaskInsertedAt.Time, extractErr)
			}

			keys, keysErr := satisfiedKeysFromMatchData(match.McAggregatedData)

			if keysErr != nil {
				m.l.Error().Err(keysErr).Msgf("failed to extract satisfied keys from match data for durable task with external id %s", *durableTaskExternalId)
				keys = nil
			}

			cb := SatisfiedEntry{
				DurableTaskExternalId: *durableTaskExternalId,
				DurableTaskId:         durableTaskId.Int64,
				DurableTaskInsertedAt: durableTaskInsertedAt,
				NodeId:                nodeId.Int64,
				BranchId:              branchId.Int64,
				Data:                  match.McAggregatedData,
				ChildTaskIsFailure:    isFailure,
				ChildTaskErrorMessage: errorMessage,
			}

			idInsertedAtNodeIdToSatisfiedEntry[key] = cb

			durableTaskIds = append(durableTaskIds, durableTaskId.Int64)
			durableTaskInsertedAts = append(durableTaskInsertedAts, durableTaskInsertedAt)
			durableTaskNodeIds = append(durableTaskNodeIds, nodeId.Int64)
			durableTaskBranchIds = append(durableTaskBranchIds, branchId.Int64)
			isFailures = append(isFailures, isFailure)

			errorMsgToInsert := ""
			if errorMessage != nil {
				errorMsgToInsert = *errorMessage
			}

			errorMessages = append(errorMessages, errorMsgToInsert)
			satisfiedKeys = append(satisfiedKeys, keys)
		}
	}

	durableTaskInsertedAtBounds := sqlchelpers.PartitionPruningTimeBounds(durableTaskInsertedAts)

	// NOTE: need an explicit lock here to prevent segfault caused by Postgres bug, see this issue: https://github.com/hatchet-dev/hatchet/issues/5101
	if len(durableTaskIds) > 0 {
		tenantIds := make([]uuid.UUID, len(durableTaskIds))
		for i := range tenantIds {
			tenantIds[i] = tenantId
		}

		_, err := m.queries.GetAndLockLogFilesWithBranchPoints(ctx, tx, sqlcv1.GetAndLockLogFilesWithBranchPointsParams{
			Durabletaskids:           durableTaskIds,
			Durabletaskinsertedats:   durableTaskInsertedAts,
			Tenantids:                tenantIds,
			Mindurabletaskinsertedat: durableTaskInsertedAtBounds.Min,
			Maxdurabletaskinsertedat: durableTaskInsertedAtBounds.Max,
		})

		if err != nil {
			return nil, fmt.Errorf("failed to lock durable event log files: %w", err)
		}
	}

	entries, err := m.queries.UpdateDurableEventLogEntriesSatisfied(ctx, tx, sqlcv1.UpdateDurableEventLogEntriesSatisfiedParams{
		Nodeids:                  durableTaskNodeIds,
		Branchids:                durableTaskBranchIds,
		Durabletaskids:           durableTaskIds,
		Durabletaskinsertedats:   durableTaskInsertedAts,
		Childtaskisfailures:      isFailures,
		Childtaskerrormessages:   errorMessages,
		Satisfiedkeys:            satisfiedKeys,
		Mindurabletaskinsertedat: durableTaskInsertedAtBounds.Min,
		Maxdurabletaskinsertedat: durableTaskInsertedAtBounds.Max,
	})

	if err != nil {
		return nil, fmt.Errorf("failed to list satisfied entries: %w", err)
	}

	satisfiedEntries := make([]SatisfiedEntry, 0)

	for _, cb := range entries {
		key := DurableTaskNodeIdKey{
			DurableTaskId:         cb.DurableTaskID,
			DurableTaskInsertedAt: cb.DurableTaskInsertedAt.Time,
			NodeId:                cb.NodeID,
			BranchId:              cb.BranchID,
		}

		initialEntry, ok := idInsertedAtNodeIdToSatisfiedEntry[key]

		if !ok {
			m.l.Error().Msgf("no initial entry found for satisfied entry with node id %d, durable task id %d and durable task inserted at %s", cb.NodeID, cb.DurableTaskID, cb.DurableTaskInsertedAt.Time)
			continue
		}

		if cb.Kind == enums.V1DurableEventLogKindRUN {
			if extracted, extractErr := ExtractOutputFromMatchData(initialEntry.Data); extractErr != nil {
				m.l.Error().Err(extractErr).Msgf("failed to extract output from RUN_COMPLETED match data for entry %d", cb.NodeID)
			} else {
				initialEntry.Data = extracted
			}
		}

		initialEntry.InvocationCount = cb.InvocationCount

		initialEntry.SatisfiedOrder = satisfiedOrderPtr(cb.SatisfiedOrder)

		if len(initialEntry.Data) > 0 {
			payloadsToStore = append(payloadsToStore, PayloadRef[DurableEventLogEntryResultDataShape]{
				Id:         cb.ID,
				InsertedAt: cb.InsertedAt,
				ExternalId: cb.ResultPayloadExternalID,
				TenantId:   tenantId,
			}.StoreOpts(NewPayload[DurableEventLogEntryResultDataShape](initialEntry.Data)))
		}

		satisfiedEntries = append(satisfiedEntries, initialEntry)
	}

	if len(payloadsToStore) > 0 {
		err = m.payloadStore.Store(ctx, tx, payloadsToStore...)

		if err != nil {
			return nil, fmt.Errorf("failed to store entry result payloads for satisfied entry: %w", err)
		}
	}

	res.SatisfiedDurableEventLogEntries = satisfiedEntries

	if len(signalIds) > 0 {
		// create a SIGNAL_COMPLETED event for any signal
		taskIds := make([]TaskIdInsertedAtRetryCount, 0, len(satisfiedMatches))
		datas := make([][]byte, 0, len(satisfiedMatches))
		eventKeys := make([]string, 0, len(satisfiedMatches))
		externalIds := make([]uuid.UUID, 0, len(satisfiedMatches))

		for _, match := range satisfiedMatches {
			if match.SignalTaskID.Valid && match.SignalTaskInsertedAt.Valid {
				taskIds = append(taskIds, TaskIdInsertedAtRetryCount{
					Id:         match.SignalTaskID.Int64,
					InsertedAt: match.SignalTaskInsertedAt,
					// signals are durable, meaning they persist between retries, so a retryCount of -1 is used
					RetryCount: -1,
				})
				if match.SignalExternalID != nil {
					externalIds = append(externalIds, *match.SignalExternalID)
				} else {
					externalIds = append(externalIds, uuid.Nil)
				}
				datas = append(datas, match.McAggregatedData)
				eventKeys = append(eventKeys, match.SignalKey.String)
			}
		}

		_, err = m.createTaskEvents(
			ctx,
			tx,
			tenantId,
			taskIds,
			externalIds,
			datas,
			makeEventTypeArr(sqlcv1.V1TaskEventTypeSIGNALCOMPLETED, len(taskIds)),
			eventKeys,
			nil,
			nil,
			nil,
		)

		if err != nil {
			return nil, fmt.Errorf("failed to create signal completed events: %w", err)
		}
	}

	end := time.Now()

	if end.Sub(start) > 100*time.Millisecond {
		m.l.Warn().Ctx(ctx).Msgf("processing internal event matches took %s", end.Sub(start))
	}

	return res, nil
}

func (m *sharedRepository) resolveReferencedEventData(
	ctx context.Context,
	tx sqlcv1.DBTX,
	tenantId uuid.UUID,
	events []CandidateEventMatch,
	matchConditions []*sqlcv1.ListMatchConditionsForEventRow,
	payloadRows []*sqlcv1.V1Payload,
) ([]CandidateEventMatch, error) {
	type eventKeyWithHint struct {
		key  string
		hint string
	}

	keysWithMatchCondition := enumerables.ToSet(matchConditions, func(condition *sqlcv1.ListMatchConditionsForEventRow) eventKeyWithHint {
		return eventKeyWithHint{key: condition.EventKey, hint: condition.EventResourceHint.String}
	})

	refsByEventId := make(map[uuid.UUID]PayloadRef[TaskCompletionEventShape])
	refs := make([]PayloadRef[TaskCompletionEventShape], 0)

	for _, event := range events {
		if event.PayloadReferenceId == nil || event.ResourceHint == nil {
			continue
		}

		if _, ok := keysWithMatchCondition[eventKeyWithHint{key: event.Key, hint: *event.ResourceHint}]; !ok {
			continue
		}

		ref := PayloadRef[TaskCompletionEventShape]{TenantId: tenantId, PayloadReferenceId: event.PayloadReferenceId}
		refsByEventId[event.ID] = ref
		refs = append(refs, ref)
	}

	if len(refs) == 0 {
		return events, nil
	}

	payloads, err := m.payloadStore.TaskCompletionEvents().Resolve(ctx, tx, payloadRows, refs...)

	if err != nil {
		return nil, fmt.Errorf("failed to resolve internal event payloads: %w", err)
	}

	eventsWithData := make([]CandidateEventMatch, len(events))

	for i, event := range events {
		if ref, ok := refsByEventId[event.ID]; ok {
			payload, found := payloads[ref]

			if !found {
				return nil, fmt.Errorf("no stored payload for internal event with payload reference id %s", event.PayloadReferenceId)
			}

			event.Data = payload.Bytes()
		}

		eventsWithData[i] = event
	}

	return eventsWithData, nil
}

func (m *sharedRepository) processCELExpressions(ctx context.Context, events []CandidateEventMatch, conditions []*sqlcv1.ListMatchConditionsForEventRow, eventType sqlcv1.V1EventType) (map[uuid.UUID][]*sqlcv1.ListMatchConditionsForEventRow, error) {
	ctx, span := telemetry.NewSpan(ctx, "MatchRepositoryImpl.processCELExpressions")
	defer span.End()

	span.SetAttributes(attribute.KeyValue{
		Key:   "match_repository.process_cel_expressions.events_count",
		Value: attribute.IntValue(len(events)),
	})

	span.SetAttributes(attribute.KeyValue{
		Key:   "match_repository.process_cel_expressions.conditions_count",
		Value: attribute.IntValue(len(conditions)),
	})

	programs := make(map[int64]cel.Program)
	conditionIdsToConditions := make(map[int64]*sqlcv1.ListMatchConditionsForEventRow)

	for _, condition := range conditions {
		program, err := m.boolExprEvaluator.Compile(condition.Expression.String)
		if err != nil {
			m.l.Error().Ctx(ctx).Err(err).Msgf("failed to compile CEL expression: %s", condition.Expression.String)
			continue
		}
		programs[condition.ID] = program
		conditionIdsToConditions[condition.ID] = condition
	}

	// map of event ids to matched conditions
	matches := make(map[uuid.UUID][]*sqlcv1.ListMatchConditionsForEventRow)

	for _, event := range events {
		inputData := map[string]interface{}{}
		outputData := map[string]interface{}{}

		if len(event.Data) > 0 {
			switch eventType {
			case sqlcv1.V1EventTypeINTERNAL:
				// first unmarshal to event data, then parse the output data
				outputEventData := &TaskOutputEvent{}

				err := json.Unmarshal(event.Data, &outputEventData)

				if err != nil {
					m.l.Warn().Ctx(ctx).Err(err).Msgf("[0] failed to unmarshal output event data. id: %s, key: %s", event.ID, event.Key)
					continue
				}

				if len(outputEventData.Output) > 0 {
					err = json.Unmarshal(outputEventData.Output, &outputData)

					if err != nil {
						m.l.Warn().Ctx(ctx).Err(err).Msgf("failed to unmarshal output event data, output subfield for task %d", outputEventData.TaskId)
						continue
					}
				} else {
					err = json.Unmarshal(event.Data, &inputData)

					if err != nil {
						m.l.Warn().Ctx(ctx).Err(err).Msgf("[1] failed to unmarshal output event data. id: %s, key: %s", event.ID, event.Key)
						continue
					}
				}
			case sqlcv1.V1EventTypeUSER:
				err := json.Unmarshal(event.Data, &inputData)

				if err != nil {
					m.l.Warn().Ctx(ctx).Err(err).Msgf("failed to unmarshal user event data. id: %s, key: %s", event.ID, event.Key)
					continue
				}
			}
		}

		for conditionId, program := range programs {
			condition := conditionIdsToConditions[conditionId]

			// if we don't match the event key and resource hint, skip
			if condition.EventKey != event.Key {
				continue
			}

			if condition.EventResourceHint.Valid {
				if event.ResourceHint == nil || condition.EventResourceHint.String != *event.ResourceHint {
					continue
				}
			} else if eventType != sqlcv1.V1EventTypeUSER && event.ResourceHint != nil {
				continue
			}

			out, _, err := program.ContextEval(ctx, map[string]interface{}{
				"input":  inputData,
				"output": outputData,
			})

			if err != nil {
				// FIXME: we'd like to display this error to the user somehow, which is difficult as the
				// task hasn't necessarily been created yet. Additionally, we might have other conditions
				// which are valid, so we don't necessarily want to fail the entire match process. At the
				// same time, we need to remove it from the database, so we'll want to mark the condition as
				// satisfied and write an error to it. If the relevant conditions have errors, the task
				// should be created in a failed state.
				// How should we handle signals?
				m.l.Warn().Ctx(ctx).Err(err).Msgf("failed to eval CEL program")
			}

			if b, ok := out.Value().(bool); ok && b {
				matches[event.ID] = append(matches[event.ID], conditionIdsToConditions[conditionId])
			}
		}
	}

	span.SetAttributes(attribute.KeyValue{
		Key:   "match_repository.process_cel_expressions.match_conditions_count",
		Value: attribute.IntValue(len(matches)),
	})

	return matches, nil
}

func (m *sharedRepository) createEventMatches(ctx context.Context, tx sqlcv1.DBTX, tenantId uuid.UUID, eventMatches []CreateMatchOpts) error {
	// Create maps to store match details by key
	matchByKey := make(map[string]CreateMatchOpts)

	// Separate DAG and signal matches
	dagMatches := make([]CreateMatchOpts, 0)
	signalMatches := make([]CreateMatchOpts, 0)

	// Group matches and create lookup map
	for _, match := range eventMatches {
		key := getMatchKey(match)
		matchByKey[key] = match

		if match.TriggerDAGId != nil && match.TriggerDAGInsertedAt.Valid && match.TriggerStepId != nil && match.TriggerExternalId != nil {
			dagMatches = append(dagMatches, match)
		} else if match.SignalTaskId != nil && match.SignalKey != nil && match.SignalTaskInsertedAt.Valid {
			signalMatches = append(signalMatches, match)
		}
	}

	// Create match conditions
	var matchConditionParams []sqlcv1.CreateMatchConditionsParams

	// Create DAG trigger matches
	if len(dagMatches) > 0 {
		// Prepare data for DAG trigger matches
		dagTenantIds := make([]uuid.UUID, len(dagMatches))
		dagKinds := make([]string, len(dagMatches))
		dagExistingDatas := make([][]byte, len(dagMatches))
		triggerDagIds := make([]int64, len(dagMatches))
		triggerDagInsertedAts := make([]pgtype.Timestamptz, len(dagMatches))
		triggerStepIds := make([]uuid.UUID, len(dagMatches))
		triggerStepIndices := make([]int64, len(dagMatches))
		triggerExternalIds := make([]uuid.UUID, len(dagMatches))
		triggerWorkflowRunIds := make([]*uuid.UUID, len(dagMatches))
		triggerExistingTaskIds := make([]pgtype.Int8, len(dagMatches))
		triggerExistingTaskInsertedAts := make([]pgtype.Timestamptz, len(dagMatches))
		triggerParentExternalIds := make([]*uuid.UUID, len(dagMatches))
		triggerParentTaskIds := make([]pgtype.Int8, len(dagMatches))
		triggerParentTaskInsertedAts := make([]pgtype.Timestamptz, len(dagMatches))
		triggerChildIndices := make([]pgtype.Int8, len(dagMatches))
		triggerChildKeys := make([]pgtype.Text, len(dagMatches))
		triggerPriorities := make([]pgtype.Int4, len(dagMatches))
		triggerEventExternalIds := make([]*uuid.UUID, len(dagMatches))
		triggerEventKeys := make([]pgtype.Text, len(dagMatches))
		triggerDesiredWorkerLabels := make([][]byte, len(dagMatches))

		for i, match := range dagMatches {
			dagTenantIds[i] = tenantId
			dagKinds[i] = string(match.Kind)
			dagExistingDatas[i] = match.ExistingMatchData
			triggerDagIds[i] = *match.TriggerDAGId
			triggerDagInsertedAts[i] = match.TriggerDAGInsertedAt
			triggerStepIds[i] = *match.TriggerStepId
			triggerStepIndices[i] = match.TriggerStepIndex.Int64
			triggerExternalIds[i] = *match.TriggerExternalId
			triggerParentExternalIds[i] = match.TriggerParentTaskExternalId
			triggerParentTaskIds[i] = match.TriggerParentTaskId
			triggerParentTaskInsertedAts[i] = match.TriggerParentTaskInsertedAt
			triggerChildIndices[i] = match.TriggerChildIndex
			triggerChildKeys[i] = match.TriggerChildKey
			triggerPriorities[i] = match.TriggerPriority

			if match.TriggerExistingTaskId != nil {
				triggerExistingTaskIds[i] = pgtype.Int8{Int64: *match.TriggerExistingTaskId, Valid: true}
			} else {
				triggerExistingTaskIds[i] = pgtype.Int8{}
			}

			triggerWorkflowRunIds[i] = match.TriggerWorkflowRunId

			triggerExistingTaskInsertedAts[i] = match.TriggerExistingTaskInsertedAt
			triggerEventExternalIds[i] = match.TriggerEventExternalId
			triggerEventKeys[i] = match.TriggerEventKey
			triggerDesiredWorkerLabels[i] = match.TriggerDesiredWorkerLabels
		}

		// Create matches in the database
		dagCreatedMatches, err := m.queries.CreateMatchesForDAGTriggers(
			ctx,
			tx,
			sqlcv1.CreateMatchesForDAGTriggersParams{
				Tenantids:                     dagTenantIds,
				Kinds:                         dagKinds,
				ExistingDatas:                 dagExistingDatas,
				Triggerdagids:                 triggerDagIds,
				Triggerdaginsertedats:         triggerDagInsertedAts,
				Triggerstepids:                triggerStepIds,
				Triggerstepindex:              triggerStepIndices,
				Triggerexternalids:            triggerExternalIds,
				Triggerworkflowrunids:         triggerWorkflowRunIds,
				Triggerexistingtaskids:        triggerExistingTaskIds,
				Triggerexistingtaskinsertedat: triggerExistingTaskInsertedAts,
				TriggerParentTaskExternalIds:  triggerParentExternalIds,
				TriggerParentTaskIds:          triggerParentTaskIds,
				TriggerParentTaskInsertedAt:   triggerParentTaskInsertedAts,
				TriggerChildIndex:             triggerChildIndices,
				TriggerChildKey:               triggerChildKeys,
				TriggerPriorities:             triggerPriorities,
				TriggerEventExternalIds:       triggerEventExternalIds,
				TriggerEventKeys:              triggerEventKeys,
				TriggerDesiredWorkerLabels:    triggerDesiredWorkerLabels,
			},
		)

		if err != nil {
			return err
		}

		// For each created match, generate a key from its properties and map it to its ID
		for _, createdMatch := range dagCreatedMatches {
			// Get existingTaskId pointer if valid
			var existingTaskId *int64
			if createdMatch.TriggerExistingTaskID.Valid {
				taskId := createdMatch.TriggerExistingTaskID.Int64
				existingTaskId = &taskId
			}

			// Generate key using the specific function for DAG matches
			key := getDagMatchKey(
				string(createdMatch.Kind),
				createdMatch.TriggerDagID.Int64,
				*createdMatch.TriggerExternalID,
				*createdMatch.TriggerStepID,
				existingTaskId,
				createdMatch.TriggerParentTaskID,
			)

			// Get the original match from the map
			match, exists := matchByKey[key]

			if !exists {
				return fmt.Errorf("match not found for key %s", key)
			}

			for _, condition := range match.Conditions {
				matchConditionParams = append(matchConditionParams, getConditionParam(tenantId, createdMatch.ID, condition))
			}
		}
	}

	// Create signal trigger matches
	if len(signalMatches) > 0 {
		// Prepare data for signal trigger matches
		signalTenantIds := make([]uuid.UUID, len(signalMatches))
		signalKinds := make([]string, len(signalMatches))
		signalTaskIds := make([]int64, len(signalMatches))
		signalTaskInsertedAts := make([]pgtype.Timestamptz, len(signalMatches))
		signalKeys := make([]string, len(signalMatches))
		durableLogEntryNodeIds := make([]*int64, len(signalMatches))
		durableLogEntryBranchIds := make([]*int64, len(signalMatches))
		signalTaskExternalIds := make([]*uuid.UUID, len(signalMatches))

		for i, match := range signalMatches {
			signalTenantIds[i] = tenantId
			signalKinds[i] = string(match.Kind)
			signalTaskIds[i] = *match.SignalTaskId
			signalTaskInsertedAts[i] = match.SignalTaskInsertedAt

			signalTaskExternalIds[i] = match.SignalTaskExternalId
			signalKeys[i] = *match.SignalKey

			durableLogEntryNodeIds[i] = match.DurableEventLogEntryNodeId
			durableLogEntryBranchIds[i] = match.DurableEventLogEntryBranchId
		}

		// Create matches in the database
		signalCreatedMatches, err := m.queries.CreateMatchesForSignalTriggers(
			ctx,
			tx,
			sqlcv1.CreateMatchesForSignalTriggersParams{
				Tenantids:                     signalTenantIds,
				Kinds:                         signalKinds,
				Signaltaskids:                 signalTaskIds,
				Signaltaskinsertedats:         signalTaskInsertedAts,
				Signaltaskexternalids:         signalTaskExternalIds,
				Signalkeys:                    signalKeys,
				Durableeventlogentrynodeids:   durableLogEntryNodeIds,
				Durableeventlogentrybranchids: durableLogEntryBranchIds,
			},
		)

		if err != nil {
			return err
		}

		// For each created match, generate a key from its properties and map it to its ID
		for _, createdMatch := range signalCreatedMatches {
			// Generate key using the specific function for signal matches
			key := getSignalMatchKey(
				string(createdMatch.Kind),
				createdMatch.SignalTaskID.Int64,
				createdMatch.SignalKey.String,
			)

			// Get the original match from the map
			match, exists := matchByKey[key]

			if !exists {
				return fmt.Errorf("match not found for key %s", key)
			}

			for _, condition := range match.Conditions {
				matchConditionParams = append(matchConditionParams, getConditionParam(tenantId, createdMatch.ID, condition))
			}
		}
	}

	// a COPY with zero rows still costs a round trip (CopyIn + CopyDone) and writes nothing
	if len(matchConditionParams) == 0 {
		return nil
	}

	_, err := m.queries.CreateMatchConditions(ctx, tx, matchConditionParams)

	if err != nil {
		return err
	}

	return nil
}

func getConditionParam(tenantId uuid.UUID, createdMatchId int64, condition GroupMatchCondition) sqlcv1.CreateMatchConditionsParams {
	param := sqlcv1.CreateMatchConditionsParams{
		V1MatchID:       createdMatchId,
		TenantID:        tenantId,
		EventType:       condition.EventType,
		EventKey:        condition.EventKey,
		ReadableDataKey: condition.ReadableDataKey,
		OrGroupID:       condition.GroupId,
		Expression:      sqlchelpers.TextFromStr(condition.Expression),
		Action:          condition.Action,
		IsSatisfied:     false,
		Data:            condition.Data,
	}

	// fixme: checking that the EventResourceHint is not a zero-valued uuid is a workaround,
	// but there's likely a bug somewhere upstream where it's set to that instead of being nil,
	// which would be better to fix at the root. This only applies to INTERNAL conditions, whose
	// hint is always an internally-generated task external ID; USER conditions carry a
	// caller-supplied scope string, which must always be taken literally (a scope value that
	// happens to equal the zero UUID is not a bug).
	if condition.EventResourceHint != nil && (condition.EventType != sqlcv1.V1EventTypeINTERNAL || *condition.EventResourceHint != uuid.Nil.String()) {
		param.EventResourceHint = sqlchelpers.TextFromStr(*condition.EventResourceHint)
	}

	return param
}

func getDagMatchKey(kind string, dagId int64, externalId uuid.UUID, stepId uuid.UUID, existingTaskId *int64, parentTaskId pgtype.Int8) string {
	existingTaskIdStr := ""
	if existingTaskId != nil {
		existingTaskIdStr = fmt.Sprintf("%d", *existingTaskId)
	}

	parentTaskIdStr := ""
	if parentTaskId.Valid {
		parentTaskIdStr = fmt.Sprintf("%d", parentTaskId.Int64)
	}

	return fmt.Sprintf("dag:%s:%d:%s:%s:%s:%s",
		kind,
		dagId,
		externalId,
		stepId,
		existingTaskIdStr,
		parentTaskIdStr)
}

func getSignalMatchKey(kind string, signalTaskId int64, signalKey string) string {
	return fmt.Sprintf("signal:%s:%d:%s", kind, signalTaskId, signalKey)
}

func getMatchKey(match CreateMatchOpts) string {
	// For DAG triggers
	if match.TriggerDAGId != nil && match.TriggerStepId != nil && match.TriggerExternalId != nil {
		return getDagMatchKey(
			string(sqlcv1.V1MatchKindTRIGGER),
			*match.TriggerDAGId,
			*match.TriggerExternalId,
			*match.TriggerStepId,
			match.TriggerExistingTaskId,
			match.TriggerParentTaskId)
	}

	// For signal triggers
	if match.SignalTaskId != nil && match.SignalKey != nil {
		return getSignalMatchKey(
			string(sqlcv1.V1MatchKindSIGNAL),
			*match.SignalTaskId,
			*match.SignalKey)
	}

	// Fallback for incomplete match data
	return uuid.New().String()
}

func (m *sharedRepository) createAdditionalMatches(ctx context.Context, tx sqlcv1.DBTX, tenantId uuid.UUID, satisfiedMatches []*sqlcv1.SaveSatisfiedMatchConditionsRow) error { // nolint: unused
	additionalMatchStepIds := make([]uuid.UUID, 0, len(satisfiedMatches))

	for _, match := range satisfiedMatches {
		if match.Action == enums.V1MatchConditionActionCREATEMATCH && match.TriggerStepID != nil {
			additionalMatchStepIds = append(additionalMatchStepIds, *match.TriggerStepID)
		}
	}

	// get the configs for the additional matches
	stepMatchConditions, err := m.queries.ListStepMatchConditions(
		ctx,
		tx,
		sqlcv1.ListStepMatchConditionsParams{
			Tenantid: tenantId,
			Stepids:  additionalMatchStepIds,
		},
	)

	if err != nil {
		return err
	}

	stepIdsToConditions := make(map[string][]*sqlcv1.V1StepMatchCondition)

	for _, condition := range stepMatchConditions {
		stepId := condition.StepID.String()
		if _, ok := stepIdsToConditions[stepId]; !ok {
			stepIdsToConditions[stepId] = make([]*sqlcv1.V1StepMatchCondition, 0)
		}

		stepIdsToConditions[stepId] = append(stepIdsToConditions[stepId], condition)
	}

	additionalMatches := make([]CreateMatchOpts, 0, len(satisfiedMatches))

	for _, match := range satisfiedMatches {
		if match.TriggerStepID != nil && match.Action == enums.V1MatchConditionActionCREATEMATCH {
			conditions, ok := stepIdsToConditions[match.TriggerStepID.String()]

			if !ok {
				continue
			}

			triggerExternalId := match.TriggerExternalID
			triggerWorkflowRunId := match.TriggerWorkflowRunID
			triggerStepId := match.TriggerStepID
			var triggerExistingTaskId *int64

			if match.TriggerExistingTaskID.Valid {
				triggerExistingTaskId = &match.TriggerExistingTaskID.Int64
			}

			// copy over the match data
			opt := CreateMatchOpts{
				Kind:                          sqlcv1.V1MatchKindTRIGGER,
				ExistingMatchData:             match.McAggregatedData,
				Conditions:                    make([]GroupMatchCondition, 0),
				TriggerDAGId:                  &match.TriggerDagID.Int64,
				TriggerDAGInsertedAt:          match.TriggerDagInsertedAt,
				TriggerExternalId:             triggerExternalId,
				TriggerWorkflowRunId:          triggerWorkflowRunId,
				TriggerStepId:                 triggerStepId,
				TriggerStepIndex:              match.TriggerStepIndex,
				TriggerExistingTaskId:         triggerExistingTaskId,
				TriggerExistingTaskInsertedAt: match.TriggerExistingTaskInsertedAt,
				TriggerParentTaskExternalId:   match.TriggerParentTaskExternalID,
				TriggerParentTaskId:           match.TriggerParentTaskID,
				TriggerParentTaskInsertedAt:   match.TriggerParentTaskInsertedAt,
				TriggerChildIndex:             match.TriggerChildIndex,
				TriggerChildKey:               match.TriggerChildKey,
				TriggerPriority:               match.TriggerPriority,
				TriggerEventExternalId:        match.TriggerEventExternalID,
				TriggerEventKey:               match.TriggerEventKey,
				TriggerDesiredWorkerLabels:    match.TriggerDesiredWorkerLabels,
			}

			for _, condition := range conditions {
				switch condition.Kind {
				case enums.V1StepMatchConditionKindSLEEP:
					c, err := m.durableSleepCondition(
						ctx,
						tx,
						tenantId,
						condition.OrGroupID,
						condition.ReadableDataKey,
						condition.SleepDuration.String,
						condition.Action,
					)

					if err != nil {
						return err
					}

					opt.Conditions = append(opt.Conditions, *c)
				case enums.V1StepMatchConditionKindUSEREVENT:
					opt.Conditions = append(opt.Conditions, m.userEventCondition(
						condition.OrGroupID,
						condition.ReadableDataKey,
						condition.EventKey.String,
						condition.Expression.String,
						condition.Action,
					))
				case enums.V1StepMatchConditionKindPARENTOVERRIDE:
					continue
				}
			}

			additionalMatches = append(additionalMatches, opt)
		}
	}

	if len(additionalMatches) > 0 {
		err := m.createEventMatches(ctx, tx, tenantId, additionalMatches)

		if err != nil {
			return err
		}
	}

	return nil
}

func (m *sharedRepository) durableSleepCondition(ctx context.Context, tx sqlcv1.DBTX, tenantId uuid.UUID, orGroupId uuid.UUID, readableDataKey, sleepDuration string, action enums.V1MatchConditionAction) (*GroupMatchCondition, error) {
	// FIXME: make this a proper bulk write
	sleep, err := m.queries.CreateDurableSleep(ctx, tx, sqlcv1.CreateDurableSleepParams{
		TenantID:       tenantId,
		SleepDurations: []string{sleepDuration},
	})

	if err != nil {
		return nil, err
	}

	if len(sleep) != 1 {
		return nil, fmt.Errorf("expected 1 sleep to be created, but got %d", len(sleep))
	}

	eventKey := getDurableSleepEventKey(sleep[0].ID)
	eventType := sqlcv1.V1EventTypeINTERNAL
	expression := "true"

	return &GroupMatchCondition{
		GroupId:         orGroupId,
		EventType:       eventType,
		EventKey:        eventKey,
		ReadableDataKey: readableDataKey,
		Expression:      expression,
		Action:          action,
	}, nil
}

func (m *sharedRepository) userEventCondition(orGroupId uuid.UUID, readableDataKey, eventKey, expression string, action enums.V1MatchConditionAction) GroupMatchCondition {
	return GroupMatchCondition{
		GroupId:         orGroupId,
		EventType:       sqlcv1.V1EventTypeUSER,
		EventKey:        eventKey,
		ReadableDataKey: readableDataKey,
		Expression:      expression,
		Action:          action,
	}
}

func getDurableSleepEventKey(sleepId int64) string {
	return fmt.Sprintf("sleep-%d", sleepId)
}
