package sqlcv1

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

type ListMatchConditionsForEventRow struct {
	V1MatchID         int64              `json:"v1_match_id"`
	ID                int64              `json:"id"`
	RegisteredAt      pgtype.Timestamptz `json:"registered_at"`
	EventType         V1EventType        `json:"event_type"`
	EventKey          string             `json:"event_key"`
	EventResourceHint pgtype.Text        `json:"event_resource_hint"`
	ReadableDataKey   string             `json:"readable_data_key"`
	Expression        pgtype.Text        `json:"expression"`
}

const listMatchConditionsForEventWithHint = `-- name: ListMatchConditionsForEventWithHint :many
WITH input AS (
    SELECT
        event_key, event_resource_hint, payload_reference_id
    FROM
        unnest($3::text[], $4::text[], $5::uuid[]) AS t(event_key, event_resource_hint, payload_reference_id)
), conditions AS (
    SELECT
        m.v1_match_id,
        m.id,
        m.registered_at,
        m.event_type,
        m.event_key,
        m.event_resource_hint,
        m.readable_data_key,
        m.expression
    FROM
        v1_match_condition m
    JOIN
        (SELECT DISTINCT event_key, event_resource_hint FROM input) i
        ON m.event_key = i.event_key AND m.event_resource_hint = i.event_resource_hint
    WHERE
        m.tenant_id = $1::uuid
        AND m.event_type = $2::v1_event_type
        AND m.is_satisfied = FALSE
), payloads AS (
    SELECT
        p.*
    FROM
        read_payloads(
            array_fill($1::uuid, ARRAY[cardinality($3::text[])]),
            NULL::bigint[],
            NULL::timestamptz[],
            NULL::v1_payload_type[],
            $5::uuid[]
        ) p
    WHERE
        (p.external_id IN (
            SELECT i.payload_reference_id
            FROM input i
            JOIN conditions c ON c.event_key = i.event_key AND c.event_resource_hint = i.event_resource_hint
        )) IS TRUE
)
SELECT
    c.v1_match_id,
    c.id,
    c.registered_at,
    c.event_type,
    c.event_key,
    c.event_resource_hint,
    c.readable_data_key,
    c.expression,
    NULL::bigint AS payload_id,
    NULL::timestamptz AS payload_inserted_at,
    NULL::uuid AS payload_external_id,
    NULL::v1_payload_type AS payload_type,
    NULL::v1_payload_location AS payload_location,
    NULL::text AS payload_external_location_key,
    NULL::jsonb AS payload_inline_content,
    NULL::timestamptz AS payload_updated_at
FROM
    conditions c
UNION ALL
SELECT
    NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL,
    p.id,
    p.inserted_at,
    p.external_id,
    p.type,
    p.location,
    p.external_location_key,
    p.inline_content,
    p.updated_at
FROM
    payloads p
`

type ListMatchConditionsForEventWithHintParams struct {
	Tenantid            uuid.UUID   `json:"tenantid"`
	Eventtype           V1EventType `json:"eventtype"`
	Eventkeys           []string    `json:"eventkeys"`
	Eventresourcehints  []string    `json:"eventresourcehints"`
	Payloadreferenceids []uuid.UUID `json:"payloadreferenceids"`
}

func (q *Queries) ListMatchConditionsForEventWithHint(ctx context.Context, db DBTX, arg ListMatchConditionsForEventWithHintParams) ([]*ListMatchConditionsForEventRow, []*V1Payload, error) {
	rows, err := db.Query(ctx, listMatchConditionsForEventWithHint,
		arg.Tenantid,
		arg.Eventtype,
		arg.Eventkeys,
		arg.Eventresourcehints,
		arg.Payloadreferenceids,
	)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var conditions []*ListMatchConditionsForEventRow
	var payloads []*V1Payload
	for rows.Next() {
		var (
			condition         ListMatchConditionsForEventRow
			matchID           pgtype.Int8
			conditionID       pgtype.Int8
			eventType         NullV1EventType
			eventKey          pgtype.Text
			readableDataKey   pgtype.Text
			payload           V1Payload
			payloadID         pgtype.Int8
			payloadExternalID *uuid.UUID
			payloadType       NullV1PayloadType
			payloadLocation   NullV1PayloadLocation
		)
		if err := rows.Scan(
			&matchID,
			&conditionID,
			&condition.RegisteredAt,
			&eventType,
			&eventKey,
			&condition.EventResourceHint,
			&readableDataKey,
			&condition.Expression,
			&payloadID,
			&payload.InsertedAt,
			&payloadExternalID,
			&payloadType,
			&payloadLocation,
			&payload.ExternalLocationKey,
			&payload.InlineContent,
			&payload.UpdatedAt,
		); err != nil {
			return nil, nil, err
		}
		if payloadID.Valid {
			payload.TenantID = arg.Tenantid
			payload.ID = payloadID.Int64
			payload.ExternalID = *payloadExternalID
			payload.Type = payloadType.V1PayloadType
			payload.Location = payloadLocation.V1PayloadLocation
			payloads = append(payloads, &payload)
			continue
		}
		condition.V1MatchID = matchID.Int64
		condition.ID = conditionID.Int64
		condition.EventType = eventType.V1EventType
		condition.EventKey = eventKey.String
		condition.ReadableDataKey = readableDataKey.String
		conditions = append(conditions, &condition)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return conditions, payloads, nil
}

const listMatchConditionsForEventWithoutHint = `-- name: ListMatchConditionsForEventWithoutHint :many
WITH input AS (
    SELECT
        event_key
    FROM
        (
            SELECT
                unnest($3::text[]) AS event_key
        ) AS subquery
)
SELECT
    v1_match_id,
    id,
    registered_at,
    event_type,
    m.event_key,
    m.event_resource_hint,
    readable_data_key,
    expression
FROM
    v1_match_condition m, input i
WHERE
    m.tenant_id = $1::uuid
    AND m.event_type = $2::v1_event_type
    AND m.event_key = i.event_key
    AND m.is_satisfied = FALSE
    AND m.event_resource_hint IS NULL
`

type ListMatchConditionsForEventWithoutHintParams struct {
	Tenantid  uuid.UUID   `json:"tenantid"`
	Eventtype V1EventType `json:"eventtype"`
	Eventkeys []string    `json:"eventkeys"`
}

func (q *Queries) ListMatchConditionsForEventWithoutHint(ctx context.Context, db DBTX, arg ListMatchConditionsForEventWithoutHintParams) ([]*ListMatchConditionsForEventRow, error) {
	rows, err := db.Query(ctx, listMatchConditionsForEventWithoutHint,
		arg.Tenantid,
		arg.Eventtype,
		arg.Eventkeys,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []*ListMatchConditionsForEventRow
	for rows.Next() {
		var i ListMatchConditionsForEventRow
		if err := rows.Scan(
			&i.V1MatchID,
			&i.ID,
			&i.RegisteredAt,
			&i.EventType,
			&i.EventKey,
			&i.EventResourceHint,
			&i.ReadableDataKey,
			&i.Expression,
		); err != nil {
			return nil, err
		}
		items = append(items, &i)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

const createMatchesForDAGTriggers = `-- name: CreateMatchesForDAGTriggers :many
WITH input AS (
	SELECT
		unnest($1::uuid[]) AS tenant_id,
		unnest(cast($2::text[] as v1_match_kind[])) AS kind,
		unnest($3::bigint[]) AS trigger_dag_id,
		unnest($4::timestamptz[]) AS trigger_dag_inserted_at,
		unnest($5::uuid[]) AS trigger_step_id,
		unnest($6::bigint[]) AS trigger_step_index,
		unnest($7::uuid[]) AS trigger_external_id,
		unnest($8::uuid[]) AS trigger_workflow_run_id,
		unnest($9::bigint[]) AS trigger_existing_task_id,
		unnest($10::timestamptz[]) AS trigger_existing_task_inserted_at,
		unnest($11::uuid[]) AS trigger_parent_task_external_id,
		unnest($12::bigint[]) AS trigger_parent_task_id,
		unnest($13::timestamptz[]) AS trigger_parent_task_inserted_at,
		unnest($14::bigint[]) AS trigger_child_index,
		unnest($15::text[]) AS trigger_child_key,
		unnest($16::jsonb[]) AS existing_data,
		unnest($17::integer[]) AS trigger_priority,
		unnest($18::uuid[]) AS trigger_event_external_id,
		unnest($19::text[]) AS trigger_event_key,
		unnest($20::jsonb[]) AS trigger_desired_worker_labels
)
INSERT INTO v1_match (
    tenant_id,
    kind,
	existing_data,
    trigger_dag_id,
    trigger_dag_inserted_at,
    trigger_step_id,
	trigger_step_index,
    trigger_external_id,
	trigger_workflow_run_id,
    trigger_existing_task_id,
	trigger_existing_task_inserted_at,
	trigger_parent_task_external_id,
	trigger_parent_task_id,
	trigger_parent_task_inserted_at,
    trigger_child_index,
    trigger_child_key,
	trigger_priority,
	trigger_event_external_id,
	trigger_event_key,
	trigger_desired_worker_labels
)
SELECT
    i.tenant_id,
    i.kind,
	i.existing_data,
    i.trigger_dag_id,
    i.trigger_dag_inserted_at,
    i.trigger_step_id,
	i.trigger_step_index,
    i.trigger_external_id,
	i.trigger_workflow_run_id,
    i.trigger_existing_task_id,
	i.trigger_existing_task_inserted_at,
	i.trigger_parent_task_external_id,
	i.trigger_parent_task_id,
	i.trigger_parent_task_inserted_at,
	i.trigger_child_index,
	i.trigger_child_key,
	i.trigger_priority,
	i.trigger_event_external_id,
	i.trigger_event_key,
	i.trigger_desired_worker_labels
FROM
    input i
RETURNING
    id, tenant_id, kind, existing_data, is_satisfied, signal_task_id, signal_task_inserted_at, signal_external_id, signal_key, trigger_dag_id, trigger_dag_inserted_at, trigger_step_id, trigger_step_index, trigger_external_id, trigger_workflow_run_id, trigger_existing_task_id, trigger_existing_task_inserted_at, trigger_parent_task_external_id, trigger_parent_task_id, trigger_parent_task_inserted_at, trigger_child_index, trigger_child_key, trigger_priority, trigger_event_external_id, trigger_event_key, trigger_desired_worker_labels
`

type CreateMatchesForDAGTriggersParams struct {
	Tenantids                     []uuid.UUID          `json:"tenantids"`
	Kinds                         []string             `json:"kinds"`
	ExistingDatas                 [][]byte             `json:"existingDatas"`
	Triggerdagids                 []int64              `json:"triggerdagids"`
	Triggerdaginsertedats         []pgtype.Timestamptz `json:"triggerdaginsertedats"`
	Triggerstepids                []uuid.UUID          `json:"triggerstepids"`
	Triggerstepindex              []int64              `json:"triggerstepindex"`
	Triggerexternalids            []uuid.UUID          `json:"triggerexternalids"`
	Triggerworkflowrunids         []*uuid.UUID         `json:"triggerworkflowrunids"`
	Triggerexistingtaskids        []pgtype.Int8        `json:"triggerexistingtaskids"`
	Triggerexistingtaskinsertedat []pgtype.Timestamptz `json:"triggerexistingtaskinsertedat"`
	TriggerParentTaskExternalIds  []*uuid.UUID         `json:"triggerparentTaskExternalIds"`
	TriggerParentTaskIds          []pgtype.Int8        `json:"triggerparentTaskIds"`
	TriggerParentTaskInsertedAt   []pgtype.Timestamptz `json:"triggerparentTaskInsertedAt"`
	TriggerChildIndex             []pgtype.Int8        `json:"triggerchildIndex"`
	TriggerChildKey               []pgtype.Text        `json:"triggerchildKey"`
	TriggerPriorities             []pgtype.Int4        `json:"triggerPriorities"`
	TriggerEventExternalIds       []*uuid.UUID         `json:"triggerEventExternalIds"`
	TriggerEventKeys              []pgtype.Text        `json:"triggerEventKeys"`
	TriggerDesiredWorkerLabels    [][]byte             `json:"triggerDesiredWorkerLabels"`
}

func (q *Queries) CreateMatchesForDAGTriggers(ctx context.Context, db DBTX, arg CreateMatchesForDAGTriggersParams) ([]*V1Match, error) {
	rows, err := db.Query(ctx, createMatchesForDAGTriggers,
		arg.Tenantids,
		arg.Kinds,
		arg.Triggerdagids,
		arg.Triggerdaginsertedats,
		arg.Triggerstepids,
		arg.Triggerstepindex,
		arg.Triggerexternalids,
		arg.Triggerworkflowrunids,
		arg.Triggerexistingtaskids,
		arg.Triggerexistingtaskinsertedat,
		arg.TriggerParentTaskExternalIds,
		arg.TriggerParentTaskIds,
		arg.TriggerParentTaskInsertedAt,
		arg.TriggerChildIndex,
		arg.TriggerChildKey,
		arg.ExistingDatas,
		arg.TriggerPriorities,
		arg.TriggerEventExternalIds,
		arg.TriggerEventKeys,
		arg.TriggerDesiredWorkerLabels,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []*V1Match
	for rows.Next() {
		var i V1Match
		if err := rows.Scan(
			&i.ID,
			&i.TenantID,
			&i.Kind,
			&i.ExistingData,
			&i.IsSatisfied,
			&i.SignalTaskID,
			&i.SignalTaskInsertedAt,
			&i.SignalExternalID,
			&i.SignalKey,
			&i.TriggerDagID,
			&i.TriggerDagInsertedAt,
			&i.TriggerStepID,
			&i.TriggerStepIndex,
			&i.TriggerExternalID,
			&i.TriggerWorkflowRunID,
			&i.TriggerExistingTaskID,
			&i.TriggerExistingTaskInsertedAt,
			&i.TriggerParentTaskExternalID,
			&i.TriggerParentTaskID,
			&i.TriggerParentTaskInsertedAt,
			&i.TriggerChildIndex,
			&i.TriggerChildKey,
			&i.TriggerPriority,
			&i.TriggerEventExternalID,
			&i.TriggerEventKey,
			&i.TriggerDesiredWorkerLabels,
		); err != nil {
			return nil, err
		}
		items = append(items, &i)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

const createMatchesForSignalTriggers = `-- name: CreateMatchesForSignalTriggers :many
WITH input AS (
    SELECT
        tenant_id,
		kind,
		signal_task_id,
		signal_task_inserted_at,
		signal_task_external_id,
		signal_external_id,
		signal_key,
		durable_event_log_entry_node_id,
		durable_event_log_entry_branch_id
    FROM
        (
            SELECT
                unnest($1::uuid[]) AS tenant_id,
                unnest(cast($2::text[] as v1_match_kind[])) AS kind,
                unnest($3::bigint[]) AS signal_task_id,
                unnest($4::timestamptz[]) AS signal_task_inserted_at,
				unnest($5::uuid[]) AS signal_task_external_id,
                unnest($6::uuid[]) AS signal_external_id,
                unnest($7::text[]) AS signal_key,
                unnest($8::bigint[]) AS durable_event_log_entry_node_id,
                unnest($9::bigint[]) AS durable_event_log_entry_branch_id
        ) AS subquery
)
INSERT INTO v1_match (
    tenant_id,
    kind,
    signal_task_id,
    signal_task_inserted_at,
	signal_task_external_id,
    signal_external_id,
    signal_key,
    durable_event_log_entry_node_id,
	durable_event_log_entry_branch_id
)
SELECT
    i.tenant_id,
    i.kind,
    i.signal_task_id,
    i.signal_task_inserted_at,
	i.signal_task_external_id,
    i.signal_external_id,
    i.signal_key,
    i.durable_event_log_entry_node_id,
	i.durable_event_log_entry_branch_id
FROM
    input i
RETURNING
    id, tenant_id, kind, is_satisfied, existing_data, signal_task_id, signal_task_inserted_at, signal_task_external_id, signal_external_id, signal_key, trigger_dag_id, trigger_dag_inserted_at, trigger_step_id, trigger_step_index, trigger_external_id, trigger_workflow_run_id, trigger_parent_task_external_id, trigger_parent_task_id, trigger_parent_task_inserted_at, trigger_child_index, trigger_child_key, trigger_existing_task_id, trigger_existing_task_inserted_at, trigger_priority, durable_event_log_entry_node_id, durable_event_log_entry_branch_id
`

type CreateMatchesForSignalTriggersParams struct {
	Tenantids                     []uuid.UUID          `json:"tenantids"`
	Kinds                         []string             `json:"kinds"`
	Signaltaskids                 []int64              `json:"signaltaskids"`
	Signaltaskinsertedats         []pgtype.Timestamptz `json:"signaltaskinsertedats"`
	Signaltaskexternalids         []*uuid.UUID         `json:"signaltaskexternalids"`
	Signalexternalids             []uuid.UUID          `json:"signalexternalids"`
	Signalkeys                    []string             `json:"signalkeys"`
	Durableeventlogentrynodeids   []*int64             `json:"durableeventlogentrynodeids"`
	Durableeventlogentrybranchids []*int64             `json:"durableeventlogentrybranchids"`
}

func (q *Queries) CreateMatchesForSignalTriggers(ctx context.Context, db DBTX, arg CreateMatchesForSignalTriggersParams) ([]*V1Match, error) {
	rows, err := db.Query(ctx, createMatchesForSignalTriggers,
		arg.Tenantids,
		arg.Kinds,
		arg.Signaltaskids,
		arg.Signaltaskinsertedats,
		arg.Signaltaskexternalids,
		arg.Signalexternalids,
		arg.Signalkeys,
		arg.Durableeventlogentrynodeids,
		arg.Durableeventlogentrybranchids,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []*V1Match
	for rows.Next() {
		var i V1Match
		if err := rows.Scan(
			&i.ID,
			&i.TenantID,
			&i.Kind,
			&i.IsSatisfied,
			&i.ExistingData,
			&i.SignalTaskID,
			&i.SignalTaskInsertedAt,
			&i.SignalTaskExternalID,
			&i.SignalExternalID,
			&i.SignalKey,
			&i.TriggerDagID,
			&i.TriggerDagInsertedAt,
			&i.TriggerStepID,
			&i.TriggerStepIndex,
			&i.TriggerExternalID,
			&i.TriggerWorkflowRunID,
			&i.TriggerParentTaskExternalID,
			&i.TriggerParentTaskID,
			&i.TriggerParentTaskInsertedAt,
			&i.TriggerChildIndex,
			&i.TriggerChildKey,
			&i.TriggerExistingTaskID,
			&i.TriggerExistingTaskInsertedAt,
			&i.TriggerPriority,
			&i.DurableEventLogEntryNodeID,
			&i.DurableEventLogEntryBranchID,
		); err != nil {
			return nil, err
		}
		items = append(items, &i)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}
