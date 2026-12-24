package sqlcv1

import (
	"context"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const createTasks = `-- name: CreateTasks :many
WITH input AS (
    SELECT
        unnest($1::uuid[]) AS tenant_id,
        unnest($2::text[]) AS queue,
        unnest($3::text[]) AS action_id,
        unnest($4::uuid[]) AS step_id,
        unnest($5::text[]) AS step_readable_id,
        unnest($6::uuid[]) AS workflow_id,
        unnest($7::text[]) AS schedule_timeout,
        unnest($8::text[]) AS step_timeout,
        unnest($9::integer[]) AS priority,
        unnest(cast($10::text[] as v1_sticky_strategy[])) AS sticky,
        unnest($11::uuid[]) AS desired_worker_id,
        unnest($12::uuid[]) AS external_id,
        unnest($13::text[]) AS display_name,
        unnest($14::integer[]) AS retry_count,
        unnest($15::jsonb[]) AS additional_metadata,
        unnest(cast($16::text[] as v1_task_initial_state[])) AS initial_state,
        -- NOTE: these are nullable, so sqlc doesn't support casting to a type
        unnest($17::bigint[]) AS dag_id,
        unnest($18::timestamptz[]) AS dag_inserted_at,
        unnest_nd_1d($19::bigint[][]) AS concurrency_parent_strategy_ids,
        unnest_nd_1d($20::bigint[][]) AS concurrency_strategy_ids,
        unnest_nd_1d($21::text[][]) AS concurrency_keys,
        unnest($22::text[]) AS initial_state_reason,
        unnest($23::uuid[]) AS parent_task_external_id,
        unnest($24::bigint[]) AS parent_task_id,
        unnest($25::timestamptz[]) AS parent_task_inserted_at,
        unnest($26::integer[]) AS child_index,
        unnest($27::text[]) AS child_key,
        unnest($28::bigint[]) AS step_index,
        unnest($29::double precision[]) AS retry_backoff_factor,
        unnest($30::integer[]) AS retry_max_backoff,
        unnest($31::uuid[]) AS workflow_version_id,
        unnest($32::uuid[]) AS workflow_run_id,
        unnest($33::boolean[]) AS is_durable,
		unnest($34::jsonb[]) AS desired_worker_label,
		unnest($35::uuid[]) AS triggering_event_external_id,
		unnest($36::text[]) AS triggering_event_key,
		unnest($37::text[]) AS idempotency_key,
		unnest($38::text[]) AS batch_key,
		unnest($39::boolean[]) AS is_dag_orchestrator,
		unnest_nd_1d($40::integer[][]) AS concurrency_max_runs,
		unnest($41::uuid[]) AS payload_reference_id,
		unnest($42::jsonb[]) AS triggers,
		unnest($43::jsonb[]) AS dag_parent_task_run_ids,
		unnest($44::jsonb[]) AS child_task_desired_worker_labels,
		unnest($45::smallint[]) AS task_input_payload_version,
		unnest($46::integer[]) AS max_reassignments_allowed,
		unnest($47::jsonb[]) AS auth_context
)
INSERT INTO v1_task (
    tenant_id,
    queue,
    action_id,
    step_id,
    step_readable_id,
    workflow_id,
    schedule_timeout,
    step_timeout,
    priority,
    sticky,
    desired_worker_id,
    external_id,
    display_name,
    input,
    retry_count,
    additional_metadata,
	initial_state,
    dag_id,
    dag_inserted_at,
	concurrency_parent_strategy_ids,
	concurrency_strategy_ids,
	concurrency_keys,
	initial_state_reason,
	parent_task_external_id,
	parent_task_id,
	parent_task_inserted_at,
	child_index,
	child_key,
	step_index,
	retry_backoff_factor,
	retry_max_backoff,
	workflow_version_id,
	workflow_run_id,
	is_durable,
	desired_worker_label,
	triggering_event_external_id,
	triggering_event_key,
	idempotency_key,
	batch_key,
	is_dag_orchestrator,
	concurrency_max_runs,
	payload_reference_id,
	triggers,
	dag_parent_task_run_ids,
	child_task_desired_worker_labels,
	task_input_payload_version,
	max_reassignments_allowed,
	auth_context
)
SELECT
    i.tenant_id,
    i.queue,
    i.action_id,
    i.step_id,
    i.step_readable_id,
    i.workflow_id,
    i.schedule_timeout,
    i.step_timeout,
    i.priority,
    i.sticky,
    i.desired_worker_id,
    i.external_id,
    i.display_name,
    '{}'::JSONB AS input,
    i.retry_count,
    i.additional_metadata,
	i.initial_state,
    i.dag_id,
    i.dag_inserted_at,
	i.concurrency_parent_strategy_ids,
	i.concurrency_strategy_ids,
	i.concurrency_keys,
	i.initial_state_reason,
	i.parent_task_external_id,
	i.parent_task_id,
	i.parent_task_inserted_at,
	i.child_index,
	i.child_key,
	i.step_index,
	i.retry_backoff_factor,
	i.retry_max_backoff,
	i.workflow_version_id,
	i.workflow_run_id,
	i.is_durable,
	i.desired_worker_label,
	i.triggering_event_external_id,
	i.triggering_event_key,
	i.idempotency_key,
	CASE
		WHEN sbc.batch_max_size IS NOT NULL AND sbc.batch_max_size >= 1 THEN COALESCE(NULLIF(BTRIM(i.batch_key), ''), 'default')
		ELSE NULLIF(BTRIM(i.batch_key), '')
	END,
	i.is_dag_orchestrator,
	i.concurrency_max_runs,
	i.payload_reference_id,
	i.triggers,
	CASE
		WHEN i.dag_parent_task_run_ids IS NULL THEN NULL
		ELSE ARRAY(SELECT jsonb_array_elements_text(i.dag_parent_task_run_ids)::uuid)
	END,
	i.child_task_desired_worker_labels,
	i.task_input_payload_version,
	i.max_reassignments_allowed,
	i.auth_context
FROM
    input i
LEFT JOIN
	v1_step_batch_config sbc ON sbc.step_id = i.step_id
RETURNING
    id, inserted_at, tenant_id, queue, action_id, step_id, step_readable_id, workflow_id, schedule_timeout, step_timeout, priority, sticky, desired_worker_id, external_id, display_name, input, retry_count, internal_retry_count, app_retry_count, additional_metadata, initial_state, dag_id, dag_inserted_at, concurrency_parent_strategy_ids, concurrency_strategy_ids, concurrency_keys, initial_state_reason, parent_task_external_id, parent_task_id, parent_task_inserted_at, child_index, child_key, step_index, retry_backoff_factor, retry_max_backoff, workflow_version_id, workflow_run_id, is_durable, desired_worker_label, triggering_event_external_id, triggering_event_key, idempotency_key, batch_key, is_dag_orchestrator, concurrency_max_runs, payload_reference_id, task_input_payload_version, max_reassignments_allowed, auth_context
`

type CreateTasksParams struct {
	Tenantids           []uuid.UUID          `json:"tenantids"`
	Queues              []string             `json:"queues"`
	Actionids           []string             `json:"actionids"`
	Stepids             []uuid.UUID          `json:"stepids"`
	Stepreadableids     []string             `json:"stepreadableids"`
	Workflowids         []uuid.UUID          `json:"workflowids"`
	Scheduletimeouts    []string             `json:"scheduletimeouts"`
	Steptimeouts        []string             `json:"steptimeouts"`
	Priorities          []int32              `json:"priorities"`
	Stickies            []string             `json:"stickies"`
	Desiredworkerids    []*uuid.UUID         `json:"desiredworkerids"`
	Externalids         []uuid.UUID          `json:"externalids"`
	Displaynames        []string             `json:"displaynames"`
	Retrycounts         []int32              `json:"retrycounts"`
	Additionalmetadatas [][]byte             `json:"additionalmetadatas"`
	InitialStates       []string             `json:"initialstates"`
	InitialStateReasons []pgtype.Text        `json:"initialStateReasons"`
	Dagids              []pgtype.Int8        `json:"dagids"`
	Daginsertedats      []pgtype.Timestamptz `json:"daginsertedats"`
	// FIXME: pgx doesn't like multi-dimensional arrays with different lengths, these types
	// probably need to change. Current hack is to group tasks by their step id where these
	// multi-dimensional arrays are the same length.
	Concurrencyparentstrategyids [][]pgtype.Int8      `json:"concurrencyparentstrategyids"`
	ConcurrencyStrategyIds       [][]int64            `json:"concurrencyStrategyIds"`
	ConcurrencyKeys              [][]string           `json:"concurrencyKeys"`
	ConcurrencyMaxRuns           [][]pgtype.Int4      `json:"concurrencyMaxRuns"`
	ParentTaskExternalIds        []*uuid.UUID         `json:"parentTaskExternalIds"`
	ParentTaskIds                []pgtype.Int8        `json:"parentTaskIds"`
	ParentTaskInsertedAts        []pgtype.Timestamptz `json:"parentTaskInsertedAts"`
	ChildIndex                   []pgtype.Int8        `json:"childIndex"`
	ChildKey                     []pgtype.Text        `json:"childKey"`
	StepIndex                    []int64              `json:"stepIndex"`
	RetryBackoffFactor           []pgtype.Float8      `json:"retryBackoffFactor"`
	RetryMaxBackoff              []pgtype.Int4        `json:"retryMaxBackoff"`
	WorkflowVersionIds           []uuid.UUID          `json:"workflowVersionIds"`
	WorkflowRunIds               []uuid.UUID          `json:"workflowRunIds"`
	IsDurables                   []bool               `json:"isDurables"`
	DesiredWorkerLabels          [][]byte             `json:"desiredWorkerLabels"`
	TriggeringEventExternalIds   []*uuid.UUID         `json:"triggeringEventExternalIds"`
	TriggeringEventKeys          []pgtype.Text        `json:"triggeringEventKeys"`
	IsDagOrchestrators           []bool               `json:"isDagOrchestrators"`
	IdempotencyKeys              []pgtype.Text        `json:"idempotencyKeys"`
	BatchKeys                    []string             `json:"batchKeys"`
	PayloadReferenceIds          []*uuid.UUID         `json:"payloadReferenceIds"`
	Triggers                     [][]byte             `json:"triggers"`
	DagParentTaskRunIds          [][]byte             `json:"dagParentTaskRunIds"`
	ChildTaskDesiredWorkerLabels [][]byte             `json:"childTaskDesiredWorkerLabels"`
	TaskInputPayloadVersions     []int16              `json:"taskInputPayloadVersions"`
	MaxReassignmentsAlloweds     []pgtype.Int4        `json:"maxReassignmentsAlloweds"`
	AuthContexts                 [][]byte             `json:"authContexts"`
}

func (q *Queries) CreateTasks(ctx context.Context, db DBTX, arg CreateTasksParams) ([]*V1Task, error) {
	// panic-recover
	// defer func() {
	// 	if r := recover(); r != nil {
	// 		// log the arg
	// 		argBytes, _ := json.Marshal(arg)
	// 		fmt.Println("ARG BYTES ARE", string(argBytes))

	// 		// also print the panic
	// 		fmt.Println("PANIC", r)
	// 		panic(r)
	// 	}
	// }()

	rows, err := db.Query(ctx, createTasks,
		arg.Tenantids,
		arg.Queues,
		arg.Actionids,
		arg.Stepids,
		arg.Stepreadableids,
		arg.Workflowids,
		arg.Scheduletimeouts,
		arg.Steptimeouts,
		arg.Priorities,
		arg.Stickies,
		arg.Desiredworkerids,
		arg.Externalids,
		arg.Displaynames,
		arg.Retrycounts,
		arg.Additionalmetadatas,
		arg.InitialStates,
		arg.Dagids,
		arg.Daginsertedats,
		arg.Concurrencyparentstrategyids,
		arg.ConcurrencyStrategyIds,
		arg.ConcurrencyKeys,
		arg.InitialStateReasons,
		arg.ParentTaskExternalIds,
		arg.ParentTaskIds,
		arg.ParentTaskInsertedAts,
		arg.ChildIndex,
		arg.ChildKey,
		arg.StepIndex,
		arg.RetryBackoffFactor,
		arg.RetryMaxBackoff,
		arg.WorkflowVersionIds,
		arg.WorkflowRunIds,
		arg.IsDurables,
		arg.DesiredWorkerLabels,
		arg.TriggeringEventExternalIds,
		arg.TriggeringEventKeys,
		arg.IdempotencyKeys,
		arg.BatchKeys,
		arg.IsDagOrchestrators,
		arg.ConcurrencyMaxRuns,
		arg.PayloadReferenceIds,
		arg.Triggers,
		arg.DagParentTaskRunIds,
		arg.ChildTaskDesiredWorkerLabels,
		arg.TaskInputPayloadVersions,
		arg.MaxReassignmentsAlloweds,
		arg.AuthContexts,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []*V1Task
	for rows.Next() {
		var i V1Task
		if err := rows.Scan(
			&i.ID,
			&i.InsertedAt,
			&i.TenantID,
			&i.Queue,
			&i.ActionID,
			&i.StepID,
			&i.StepReadableID,
			&i.WorkflowID,
			&i.ScheduleTimeout,
			&i.StepTimeout,
			&i.Priority,
			&i.Sticky,
			&i.DesiredWorkerID,
			&i.ExternalID,
			&i.DisplayName,
			&i.Input,
			&i.RetryCount,
			&i.InternalRetryCount,
			&i.AppRetryCount,
			&i.AdditionalMetadata,
			&i.InitialState,
			&i.DagID,
			&i.DagInsertedAt,
			&i.ConcurrencyParentStrategyIds,
			&i.ConcurrencyStrategyIds,
			&i.ConcurrencyKeys,
			&i.InitialStateReason,
			&i.ParentTaskExternalID,
			&i.ParentTaskID,
			&i.ParentTaskInsertedAt,
			&i.ChildIndex,
			&i.ChildKey,
			&i.StepIndex,
			&i.RetryBackoffFactor,
			&i.RetryMaxBackoff,
			&i.WorkflowVersionID,
			&i.WorkflowRunID,
			&i.IsDurable,
			&i.DesiredWorkerLabel,
			&i.TriggeringEventExternalID,
			&i.TriggeringEventKey,
			&i.IdempotencyKey,
			&i.BatchKey,
			&i.IsDagOrchestrator,
			&i.ConcurrencyMaxRuns,
			&i.PayloadReferenceID,
			&i.TaskInputPayloadVersion,
			&i.MaxReassignmentsAllowed,
			&i.AuthContext,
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

const createTaskEvents = `-- name: CreateTaskEvents :exec
-- We get a FOR UPDATE lock on tasks to prevent concurrent writes to the task events
-- tables for each task
WITH locked_tasks AS (
    SELECT
        id
    FROM
        v1_task
    WHERE
        id = ANY($2::bigint[])
        AND tenant_id = $1::uuid
        AND inserted_at >= $12::timestamptz
    -- order by the task id to get a stable lock order
    ORDER BY
        id
    FOR UPDATE
), input AS (
    SELECT
		UNNEST($2::BIGINT[]) AS task_id,
		UNNEST($3::TIMESTAMPTZ[]) AS task_inserted_at,
		UNNEST($4::INTEGER[]) AS retry_count,
		UNNEST(CAST($5::TEXT[] as v1_task_event_type[])) AS event_type,
		UNNEST($6::TEXT[]) AS event_key,
		UNNEST($7::JSONB[]) AS data,
		UNNEST($8::UUID[]) as external_id,
		UNNEST($9::UUID[]) as child_external_id,
		UNNEST($10::UUID[]) as payload_reference_id,
		UNNEST($11::JSONB[]) AS payload_inline_content
), inserted_events AS (
    INSERT INTO v1_task_event (
        tenant_id,
        task_id,
        task_inserted_at,
        retry_count,
        event_type,
        event_key,
        data,
        external_id,
        child_external_id,
        payload_reference_id
    )
    SELECT
        $1::uuid,
        i.task_id,
        i.task_inserted_at,
        i.retry_count,
        i.event_type,
        i.event_key,
        i.data,
        i.external_id,
        NULLIF(i.child_external_id, '00000000-0000-0000-0000-000000000000'::UUID) AS child_external_id,
        NULLIF(i.payload_reference_id, '00000000-0000-0000-0000-000000000000'::UUID) AS payload_reference_id
    FROM
        input i
    ON CONFLICT (tenant_id, task_id, task_inserted_at, event_type, event_key) WHERE event_key IS NOT NULL DO NOTHING
    RETURNING
        v1_task_event.id,
        v1_task_event.inserted_at,
        v1_task_event.tenant_id,
		v1_task_event.task_id,
		v1_task_event.task_inserted_at,
		v1_task_event.retry_count,
		v1_task_event.event_type,
		v1_task_event.event_key,
		v1_task_event.created_at,
		v1_task_event.data,
		v1_task_event.external_id,
		v1_task_event.child_external_id,
		v1_task_event.payload_reference_id
)
SELECT write_payloads(
    ARRAY_AGG(e.tenant_id),
    ARRAY_AGG(e.id),
    ARRAY_AGG(e.inserted_at),
    ARRAY_AGG(e.external_id),
    ARRAY_AGG('TASK_EVENT_DATA'::v1_payload_type),
    ARRAY_AGG(i.payload_inline_content),
    ARRAY_AGG(i.payload_reference_id),
    FALSE
)
FROM
    inserted_events e
JOIN
    input i ON i.external_id = e.external_id
WHERE
    i.payload_inline_content IS NOT NULL
`

type CreateTaskEventsParams struct {
	Tenantid              uuid.UUID            `json:"tenantid"`
	Taskids               []int64              `json:"taskids"`
	Taskinsertedats       []pgtype.Timestamptz `json:"taskinsertedats"`
	Retrycounts           []int32              `json:"retrycounts"`
	Eventtypes            []string             `json:"eventtypes"`
	Eventkeys             []pgtype.Text        `json:"eventkeys"`
	Datas                 [][]byte             `json:"datas"`
	Externalids           []uuid.UUID          `json:"externalids"`
	Childexternalids      []uuid.UUID          `json:"childexternalids"`
	Payloadreferenceids   []uuid.UUID          `json:"payloadreferenceids"`
	Payloadinlinecontents [][]byte             `json:"payloadinlinecontents"`
	Mininsertedat         pgtype.Timestamptz   `json:"mininsertedat"`
}

func (q *Queries) CreateTaskEvents(ctx context.Context, db DBTX, arg CreateTaskEventsParams) error {
	_, err := db.Exec(
		ctx,
		createTaskEvents,
		arg.Tenantid,
		arg.Taskids,
		arg.Taskinsertedats,
		arg.Retrycounts,
		arg.Eventtypes,
		arg.Eventkeys,
		arg.Datas,
		arg.Externalids,
		arg.Childexternalids,
		arg.Payloadreferenceids,
		arg.Payloadinlinecontents,
		arg.Mininsertedat,
	)

	return err
}

const replayTasks = `-- name: ReplayTasks :many
WITH input AS (
    SELECT
        unnest($1::bigint[]) AS task_id,
        unnest($2::timestamptz[]) AS task_inserted_at,
        unnest($3::jsonb[]) AS input,
        unnest(cast($4::text[] as v1_task_initial_state[])) AS initial_state,
        unnest_nd_1d($5::text[][]) AS concurrency_keys,
        unnest($6::text[]) AS initial_state_reason,
        unnest($7::jsonb[]) AS desired_worker_label,
        unnest($8::uuid[]) AS triggering_event_external_id,
        unnest($9::text[]) AS triggering_event_key,
		unnest($10::text[]) AS batch_key,
		unnest_nd_1d($11::integer[][]) AS concurrency_max_runs,
		unnest($12::jsonb[]) AS triggers,
		unnest($13::jsonb[]) AS dag_parent_task_run_ids,
		unnest($14::jsonb[]) AS child_task_desired_worker_labels
)

UPDATE
    v1_task
SET
    retry_count = retry_count + 1,
    app_retry_count = 0,
    internal_retry_count = 0,
    input = '{}'::jsonb,
    initial_state = i.initial_state,
    concurrency_keys = i.concurrency_keys,
    concurrency_max_runs = i.concurrency_max_runs,
    initial_state_reason = i.initial_state_reason,
    desired_worker_label = COALESCE(i.desired_worker_label, v1_task.desired_worker_label),
    triggering_event_external_id = COALESCE(i.triggering_event_external_id, v1_task.triggering_event_external_id),
    triggering_event_key = COALESCE(i.triggering_event_key, v1_task.triggering_event_key),
    batch_key = COALESCE(NULLIF(BTRIM(i.batch_key), ''), v1_task.batch_key),
    triggers = COALESCE(i.triggers, v1_task.triggers),
    dag_parent_task_run_ids = COALESCE(
        CASE
            WHEN i.dag_parent_task_run_ids IS NULL THEN NULL
            ELSE ARRAY(SELECT jsonb_array_elements_text(i.dag_parent_task_run_ids)::uuid)
        END,
        v1_task.dag_parent_task_run_ids
    ),
    child_task_desired_worker_labels = COALESCE(i.child_task_desired_worker_labels, v1_task.child_task_desired_worker_labels)
FROM
    input i
WHERE
	(v1_task.id, v1_task.inserted_at) = (i.task_id, i.task_inserted_at)
RETURNING
    v1_task.id, v1_task.inserted_at, v1_task.tenant_id, v1_task.queue, v1_task.action_id, v1_task.step_id, v1_task.step_readable_id, v1_task.workflow_id, v1_task.schedule_timeout, v1_task.step_timeout, v1_task.priority, v1_task.sticky, v1_task.desired_worker_id, v1_task.external_id, v1_task.display_name, v1_task.input, v1_task.retry_count, v1_task.internal_retry_count, v1_task.app_retry_count, v1_task.additional_metadata, v1_task.dag_id, v1_task.dag_inserted_at, v1_task.parent_task_id, v1_task.child_index, v1_task.child_key, v1_task.initial_state, v1_task.initial_state_reason, v1_task.concurrency_parent_strategy_ids, v1_task.concurrency_strategy_ids, v1_task.concurrency_keys, v1_task.retry_backoff_factor, v1_task.retry_max_backoff, v1_task.desired_worker_label, v1_task.triggering_event_external_id, v1_task.triggering_event_key, v1_task.batch_key, v1_task.concurrency_max_runs, v1_task.payload_reference_id, v1_task.task_input_payload_version
`

type ReplayTasksParams struct {
	Taskids         []int64              `json:"taskids"`
	Taskinsertedats []pgtype.Timestamptz `json:"taskinsertedats"`
	Inputs          [][]byte             `json:"inputs"`
	InitialStates   []string             `json:"initialstates"`
	// FIXME: pgx doesn't like multi-dimensional arrays with different lengths, these types
	// probably need to change. Current hack is to group tasks by their step id where these
	// multi-dimensional arrays are the same length.
	Concurrencykeys              [][]string      `json:"concurrencykeys"`
	ConcurrencyMaxRuns           [][]pgtype.Int4 `json:"concurrencyMaxRuns"`
	InitialStateReasons          []pgtype.Text   `json:"initialStateReasons"`
	DesiredWorkerLabels          [][]byte        `json:"desiredWorkerLabels"`
	TriggeringEventExternalIds   []*uuid.UUID    `json:"triggeringEventExternalIds"`
	TriggeringEventKeys          []pgtype.Text   `json:"triggeringEventKeys"`
	BatchKeys                    []string        `json:"batchKeys"`
	Triggers                     [][]byte        `json:"triggers"`
	DagParentTaskRunIds          [][]byte        `json:"dagParentTaskRunIds"`
	ChildTaskDesiredWorkerLabels [][]byte        `json:"childTaskDesiredWorkerLabels"`
}

// NOTE: at this point, we assume we have a lock on tasks and therefor we can update the tasks
func (q *Queries) ReplayTasks(ctx context.Context, db DBTX, arg ReplayTasksParams) ([]*V1Task, error) {
	rows, err := db.Query(ctx, replayTasks,
		arg.Taskids,
		arg.Taskinsertedats,
		arg.Inputs,
		arg.InitialStates,
		arg.Concurrencykeys,
		arg.InitialStateReasons,
		arg.DesiredWorkerLabels,
		arg.TriggeringEventExternalIds,
		arg.TriggeringEventKeys,
		arg.BatchKeys,
		arg.ConcurrencyMaxRuns,
		arg.Triggers,
		arg.DagParentTaskRunIds,
		arg.ChildTaskDesiredWorkerLabels,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []*V1Task
	for rows.Next() {
		var i V1Task
		if err := rows.Scan(
			&i.ID,
			&i.InsertedAt,
			&i.TenantID,
			&i.Queue,
			&i.ActionID,
			&i.StepID,
			&i.StepReadableID,
			&i.WorkflowID,
			&i.ScheduleTimeout,
			&i.StepTimeout,
			&i.Priority,
			&i.Sticky,
			&i.DesiredWorkerID,
			&i.ExternalID,
			&i.DisplayName,
			&i.Input,
			&i.RetryCount,
			&i.InternalRetryCount,
			&i.AppRetryCount,
			&i.AdditionalMetadata,
			&i.DagID,
			&i.DagInsertedAt,
			&i.ParentTaskID,
			&i.ChildIndex,
			&i.ChildKey,
			&i.InitialState,
			&i.InitialStateReason,
			&i.ConcurrencyParentStrategyIds,
			&i.ConcurrencyStrategyIds,
			&i.ConcurrencyKeys,
			&i.RetryBackoffFactor,
			&i.RetryMaxBackoff,
			&i.DesiredWorkerLabel,
			&i.TriggeringEventExternalID,
			&i.TriggeringEventKey,
			&i.BatchKey,
			&i.ConcurrencyMaxRuns,
			&i.PayloadReferenceID,
			&i.TaskInputPayloadVersion,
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

const createTaskExpressionEvals = `-- name: CreateTaskExpressionEvals :exec
WITH input AS (
    SELECT
        unnest($1::bigint[]) AS task_id,
        unnest($2::timestamptz[]) AS task_inserted_at,
        unnest($3::text[]) AS key,
        unnest($4::text[]) AS value_str,
        unnest($5::integer[]) AS value_int,
        unnest(cast($6::text[] as "StepExpressionKind"[])) AS kind
)
INSERT INTO v1_task_expression_eval (
    key,
    task_id,
    task_inserted_at,
    value_str,
	value_int,
    kind
)
SELECT
    i.key,
    i.task_id,
    i.task_inserted_at,
    i.value_str,
	i.value_int,
    i.kind
FROM
    input i
ON CONFLICT (task_id, task_inserted_at, kind, key) DO UPDATE
SET
    value_str = EXCLUDED.value_str,
    value_int = EXCLUDED.value_int
`

type CreateTaskExpressionEvalsParams struct {
	Taskids         []int64              `json:"taskids"`
	Taskinsertedats []pgtype.Timestamptz `json:"taskinsertedats"`
	Keys            []string             `json:"keys"`
	Valuesstr       []pgtype.Text        `json:"valuesstr"`
	Valuesint       []pgtype.Int4        `json:"valuesint"`
	Kinds           []string             `json:"kinds"`
}

func (q *Queries) CreateTaskExpressionEvals(ctx context.Context, db DBTX, arg CreateTaskExpressionEvalsParams) error {
	_, err := db.Exec(ctx, createTaskExpressionEvals,
		arg.Taskids,
		arg.Taskinsertedats,
		arg.Keys,
		arg.Valuesstr,
		arg.Valuesint,
		arg.Kinds,
	)
	return err
}

const lockParentConcurrencySlots = `-- name: LockParentConcurrencySlots :batchexec
WITH input AS (
    SELECT
        unnest($1::bigint[]) AS task_id,
        unnest($2::timestamptz[]) AS task_inserted_at,
        unnest($3::integer[]) AS retry_count
), concurrency_slots_to_delete AS (
    SELECT
        task_id, task_inserted_at, task_retry_count, parent_strategy_id, workflow_version_id, workflow_run_id
    FROM
        v1_concurrency_slot
    WHERE
        (task_id, task_inserted_at, task_retry_count) IN (SELECT task_id, task_inserted_at, retry_count FROM input)
)
SELECT
    sort_id, tenant_id, workflow_id, workflow_version_id, workflow_run_id, strategy_id, completed_child_strategy_ids, child_strategy_ids, priority, key, is_filled
FROM
    v1_workflow_concurrency_slot wcs
WHERE
    (wcs.strategy_id, wcs.workflow_version_id, wcs.workflow_run_id) IN (
        SELECT parent_strategy_id, workflow_version_id, workflow_run_id FROM concurrency_slots_to_delete
    )
ORDER BY
    wcs.strategy_id, wcs.workflow_version_id, wcs.workflow_run_id
FOR UPDATE
`

const releaseConcurrencySlots = `-- name: ReleaseConcurrencySlots :batchexec
WITH input AS (
    SELECT
        unnest($1::bigint[]) AS task_id,
        unnest($2::timestamptz[]) AS task_inserted_at,
        unnest($3::integer[]) AS retry_count
), concurrency_slots_to_delete AS (
    SELECT
        task_id, task_inserted_at, task_retry_count
    FROM
        v1_concurrency_slot
    WHERE
        (task_id, task_inserted_at, task_retry_count) IN (SELECT task_id, task_inserted_at, retry_count FROM input)
    ORDER BY
        task_id, task_inserted_at, task_retry_count
    FOR UPDATE
)
DELETE FROM
    v1_concurrency_slot
WHERE
    (task_id, task_inserted_at, task_retry_count) IN (SELECT task_id, task_inserted_at, task_retry_count FROM concurrency_slots_to_delete)
`

const releaseQueueItems = `-- name: ReleaseQueueItems :batchexec
WITH input AS (
    SELECT
        unnest($1::bigint[]) AS task_id,
        unnest($2::timestamptz[]) AS task_inserted_at,
        unnest($3::integer[]) AS retry_count
), queue_items_to_delete AS (
    SELECT
        task_id, task_inserted_at, retry_count
    FROM
        v1_queue_item
    WHERE
        (task_id, task_inserted_at, retry_count) IN (SELECT task_id, task_inserted_at, retry_count FROM input)
    ORDER BY
        task_id, task_inserted_at, retry_count
    FOR UPDATE
)
DELETE FROM
    v1_queue_item
WHERE
    (task_id, task_inserted_at, retry_count) IN (SELECT task_id, task_inserted_at, retry_count FROM queue_items_to_delete)
`

const releaseBatchedQueueItems = `-- name: ReleaseBatchedQueueItems :batchexec
WITH input AS (
	SELECT
		unnest($1::bigint[]) AS task_id,
		unnest($2::timestamptz[]) AS task_inserted_at,
		unnest($3::integer[]) AS retry_count
), batched_queue_items_to_delete AS (
	SELECT
		task_id, task_inserted_at, retry_count
	FROM
		v1_batched_queue_item
	WHERE
		(task_id, task_inserted_at, retry_count) IN (SELECT task_id, task_inserted_at, retry_count FROM input)
	ORDER BY
		task_id, task_inserted_at, retry_count
	FOR UPDATE
)

DELETE FROM
    v1_batched_queue_item
WHERE
    (task_id, task_inserted_at, retry_count) IN (SELECT task_id, task_inserted_at, retry_count FROM batched_queue_items_to_delete)
`

const releaseRateLimitedQueueItems = `-- name: ReleaseRateLimitedQueueItems :batchexec
WITH input AS (
    SELECT
        unnest($1::bigint[]) AS task_id,
        unnest($2::timestamptz[]) AS task_inserted_at,
        unnest($3::integer[]) AS retry_count
), rate_limited_items_to_delete AS (
    SELECT
        task_id, task_inserted_at, retry_count
    FROM
        v1_rate_limited_queue_items
    WHERE
        (task_id, task_inserted_at, retry_count) IN (SELECT task_id, task_inserted_at, retry_count FROM input)
    ORDER BY
        task_id, task_inserted_at, retry_count
    FOR UPDATE
)
DELETE FROM
    v1_rate_limited_queue_items
WHERE
    (task_id, task_inserted_at, retry_count) IN (SELECT task_id, task_inserted_at, retry_count FROM rate_limited_items_to_delete)
`

const releaseRetryQueueItems = `-- name: ReleaseRetryQueueItems :batchexec
WITH input AS (
    SELECT
        unnest($1::bigint[]) AS task_id,
        unnest($2::timestamptz[]) AS task_inserted_at,
        unnest($3::integer[]) AS retry_count
), retry_queue_items_to_delete AS (
    SELECT
        task_id, task_inserted_at, task_retry_count
    FROM
        v1_retry_queue_item
    WHERE
        (task_id, task_inserted_at, task_retry_count) IN (SELECT task_id, task_inserted_at, retry_count FROM input)
    ORDER BY
        task_id, task_inserted_at, task_retry_count
    FOR UPDATE
)
DELETE FROM
    v1_retry_queue_item r
WHERE
    (task_id, task_inserted_at, task_retry_count) IN (
        SELECT
            task_id, task_inserted_at, task_retry_count
        FROM
            retry_queue_items_to_delete
    )
`

const releasePausedWorkflowQueueItems = `-- name: ReleasePausedWorkflowQueueItems :batchexec
WITH input AS (
    SELECT
        unnest($1::bigint[]) AS task_id,
        unnest($2::timestamptz[]) AS task_inserted_at,
        unnest($3::integer[]) AS retry_count
), paused_items_to_delete AS (
    SELECT
        task_id, task_inserted_at, retry_count
    FROM
        v1_paused_workflow_queue_item
    WHERE
        (task_inserted_at, task_id, retry_count) IN (SELECT task_inserted_at, task_id, retry_count FROM input)
    ORDER BY
        task_inserted_at, task_id, retry_count
    FOR UPDATE
)

DELETE FROM
    v1_paused_workflow_queue_item
WHERE
    (task_inserted_at, task_id, retry_count) IN (SELECT task_inserted_at, task_id, retry_count FROM paused_items_to_delete)
`

const releaseTasks = `-- name: ReleaseTasks :batchmany
WITH input AS (
    SELECT
        unnest($1::bigint[]) AS task_id,
        unnest($2::timestamptz[]) AS task_inserted_at,
        unnest($3::integer[]) AS retry_count
), runtimes_to_delete AS (
    SELECT
        task_id,
        task_inserted_at,
        retry_count,
        worker_id,
        batch_id,
        batch_key
    FROM
        v1_task_runtime
    WHERE
        (task_id, task_inserted_at, retry_count) IN (SELECT task_id, task_inserted_at, retry_count FROM input)
    ORDER BY
        task_id, task_inserted_at, retry_count
    FOR UPDATE
), deleted_slots AS (
    DELETE FROM
        v1_task_runtime_slot
    WHERE
        (task_id, task_inserted_at, retry_count) IN (SELECT task_id, task_inserted_at, retry_count FROM input)
), deleted_runtimes AS (
    DELETE FROM
        v1_task_runtime
    WHERE
        (task_id, task_inserted_at, retry_count) IN (SELECT task_id, task_inserted_at, retry_count FROM runtimes_to_delete)
)
SELECT
    t.queue,
    t.id,
    t.inserted_at,
    t.external_id,
    t.step_readable_id,
    t.workflow_run_id,
    r.worker_id,
    r.batch_id,
    r.batch_key,
    i.retry_count::int AS retry_count,
    t.retry_count = i.retry_count AS is_current_retry,
    t.concurrency_strategy_ids,
	t.idempotency_key,
    t.is_dag_orchestrator,
    t.parent_task_external_id,
    t.parent_task_id,
    t.parent_task_inserted_at,
    t.workflow_id,
    t.step_id,
    t.action_id
FROM
    v1_task t
JOIN
    input i ON i.task_id = t.id AND i.task_inserted_at = t.inserted_at
LEFT JOIN
    runtimes_to_delete r ON r.task_id = t.id AND r.retry_count = i.retry_count
WHERE
    t.inserted_at >= $4::timestamptz
    AND t.inserted_at <= $5::timestamptz
`

type ReleaseTasksParams struct {
	Taskids           []int64              `json:"taskids"`
	Taskinsertedats   []pgtype.Timestamptz `json:"taskinsertedats"`
	Retrycounts       []int32              `json:"retrycounts"`
	Mintaskinsertedat pgtype.Timestamptz   `json:"mintaskinsertedat"`
	Maxtaskinsertedat pgtype.Timestamptz   `json:"maxtaskinsertedat"`
}

type ReleaseTasksRow struct {
	Queue                  string             `json:"queue"`
	ID                     int64              `json:"id"`
	InsertedAt             pgtype.Timestamptz `json:"inserted_at"`
	ExternalID             uuid.UUID          `json:"external_id"`
	StepReadableID         string             `json:"step_readable_id"`
	WorkflowRunID          uuid.UUID          `json:"workflow_run_id"`
	WorkerID               uuid.UUID          `json:"worker_id"`
	BatchID                pgtype.UUID        `json:"batch_id"`
	BatchKey               pgtype.Text        `json:"batch_key"`
	RetryCount             int32              `json:"retry_count"`
	IsCurrentRetry         bool               `json:"is_current_retry"`
	ConcurrencyStrategyIds []int64            `json:"concurrency_strategy_ids"`
	IdempotencyKey         pgtype.Text        `json:"idempotency_key"`
	IsDagOrchestrator      bool               `json:"is_dag_orchestrator"`
	ParentTaskExternalID   *uuid.UUID         `json:"parent_task_external_id"`
	ParentTaskID           pgtype.Int8        `json:"parent_task_id"`
	ParentTaskInsertedAt   pgtype.Timestamptz `json:"parent_task_inserted_at"`
	WorkflowID             uuid.UUID          `json:"workflow_id"`
	StepID                 uuid.UUID          `json:"step_id"`
	ActionID               string             `json:"action_id"`
}

func (q *Queries) ReleaseTasks(ctx context.Context, db DBTX, arg ReleaseTasksParams) ([]*ReleaseTasksRow, error) {
	batch := &pgx.Batch{}

	releasedTasks := queueReleaseTasksFirstStatements(batch, arg)

	for _, statement := range releaseTasksRemainingStatements(true) {
		batch.Queue(statement, releaseTasksStatementArgs(arg)...)
	}

	if err := db.SendBatch(ctx, batch).Close(); err != nil {
		return nil, err
	}

	return *releasedTasks, nil
}

func (q *Queries) BeginAndReleaseTasksFirstStatements(ctx context.Context, db DBTX, arg ReleaseTasksParams) ([]*ReleaseTasksRow, error) {
	batch := &pgx.Batch{}

	batch.Queue("begin")

	releasedTasks := queueReleaseTasksFirstStatements(batch, arg)

	if err := db.SendBatch(ctx, batch).Close(); err != nil {
		return nil, err
	}

	return *releasedTasks, nil
}

func (q *Queries) ReleaseTasksRemainingStatements(ctx context.Context, db DBTX, arg ReleaseTasksParams, releasedTasks []*ReleaseTasksRow) error {
	anyTaskHasConcurrencyStrategy := slices.ContainsFunc(releasedTasks, func(task *ReleaseTasksRow) bool {
		return len(task.ConcurrencyStrategyIds) > 0
	})

	for _, statement := range releaseTasksRemainingStatements(anyTaskHasConcurrencyStrategy) {
		if _, err := db.Exec(ctx, statement, releaseTasksStatementArgs(arg)...); err != nil {
			return err
		}
	}

	return nil
}

func releaseTasksRemainingStatements(includeConcurrencyStatements bool) []string {
	if !includeConcurrencyStatements {
		return []string{releaseRateLimitedQueueItems, releasePausedWorkflowQueueItems}
	}

	return []string{lockParentConcurrencySlots, releaseConcurrencySlots, releaseRateLimitedQueueItems, releasePausedWorkflowQueueItems}
}

func releaseTasksStatementArgs(arg ReleaseTasksParams) []interface{} {
	return []interface{}{
		arg.Taskids,
		arg.Taskinsertedats,
		arg.Retrycounts,
	}
}

// The returned slice is filled once the batch results are closed.
func queueReleaseTasksFirstStatements(batch *pgx.Batch, arg ReleaseTasksParams) *[]*ReleaseTasksRow {
	releasedTasks := make([]*ReleaseTasksRow, 0, len(arg.Taskids))

	batch.Queue(releaseTasks, arg.Taskids, arg.Taskinsertedats, arg.Retrycounts, arg.Mintaskinsertedat, arg.Maxtaskinsertedat).Query(func(rows pgx.Rows) error {
		for rows.Next() {
			var i ReleaseTasksRow
			if err := rows.Scan(
				&i.Queue,
				&i.ID,
				&i.InsertedAt,
				&i.ExternalID,
				&i.StepReadableID,
				&i.WorkflowRunID,
				&i.WorkerID,
				&i.BatchID,
				&i.BatchKey,
				&i.RetryCount,
				&i.IsCurrentRetry,
				&i.ConcurrencyStrategyIds,
				&i.IdempotencyKey,
				&i.IsDagOrchestrator,
				&i.ParentTaskExternalID,
				&i.ParentTaskID,
				&i.ParentTaskInsertedAt,
				&i.WorkflowID,
				&i.StepID,
				&i.ActionID,
			); err != nil {
				return err
			}
			releasedTasks = append(releasedTasks, &i)
		}

		return rows.Err()
	})

	anyAttemptIsARetry := slices.ContainsFunc(arg.Retrycounts, func(retryCount int32) bool { return retryCount != 0 })

	if anyAttemptIsARetry {
		batch.Queue(releaseRetryQueueItems, releaseTasksStatementArgs(arg)...)
	}

	batch.Queue(releaseQueueItems, releaseTasksStatementArgs(arg)...)
	batch.Queue(releaseBatchedQueueItems, releaseTasksStatementArgs(arg)...)

	return &releasedTasks
}

const restoreEvictedTasks = `-- name: RestoreEvictedTasks :many
WITH input AS (
    SELECT
        unnest($1::bigint[]) AS task_id,
        unnest($2::timestamptz[]) AS task_inserted_at,
        unnest($3::integer[]) AS retry_count
), evicted_runtimes AS (
    SELECT
        r.task_id,
        r.task_inserted_at,
        r.retry_count
    FROM
        v1_task_runtime r
    JOIN
        input i ON r.task_id = i.task_id
            AND r.task_inserted_at = i.task_inserted_at
            AND r.retry_count = i.retry_count
    WHERE
        r.tenant_id = $4::uuid
        AND r.evicted_at IS NOT NULL
    ORDER BY r.task_id, r.task_inserted_at, r.retry_count
    FOR UPDATE
), selected_tasks AS (
    SELECT
        t.*
    FROM
        v1_task t
    JOIN
        evicted_runtimes er ON t.id = er.task_id AND t.inserted_at = er.task_inserted_at
), inserted_qi AS (
    INSERT INTO v1_queue_item (
        tenant_id, queue, task_id, task_inserted_at, external_id, action_id, step_id,
        workflow_id, workflow_run_id, schedule_timeout_at, step_timeout, priority,
        sticky, desired_worker_id, retry_count, desired_worker_label
    )
    SELECT
        t.tenant_id, t.queue, t.id, t.inserted_at, t.external_id, t.action_id, t.step_id,
        t.workflow_id, t.workflow_run_id,
        -- a resumed orchestrator's run has already started, so its schedule timeout no longer applies
        CURRENT_TIMESTAMP + convert_duration_to_interval(
            CASE WHEN t.is_dag_orchestrator THEN t.step_timeout ELSE t.schedule_timeout END
        ),
        t.step_timeout, 4, t.sticky, t.desired_worker_id, t.retry_count, t.desired_worker_label
    FROM
        selected_tasks t
	ON CONFLICT DO NOTHING
    RETURNING task_id, task_inserted_at
)
SELECT
    st.id AS task_id,
    st.inserted_at AS task_inserted_at,
    st.retry_count,
    (iq.task_id IS NOT NULL) AS queued,
    st.queue
FROM
    selected_tasks st
LEFT JOIN
    inserted_qi iq ON st.id = iq.task_id AND st.inserted_at = iq.task_inserted_at
`

type RestoreEvictedTasksParams struct {
	Taskids         []int64              `json:"taskids"`
	Taskinsertedats []pgtype.Timestamptz `json:"taskinsertedats"`
	Retrycounts     []int32              `json:"retrycounts"`
	Tenantid        uuid.UUID            `json:"tenantid"`
}

type RestoreEvictedTasksRow struct {
	TaskInsertedAt pgtype.Timestamptz `json:"task_inserted_at"`
	Queue          string             `json:"queue"`
	TaskID         int64              `json:"task_id"`
	RetryCount     int32              `json:"retry_count"`
	Queued         bool               `json:"queued"`
}

func (q *Queries) RestoreEvictedTasks(ctx context.Context, db DBTX, arg RestoreEvictedTasksParams) ([]*RestoreEvictedTasksRow, error) {
	rows, err := db.Query(ctx, restoreEvictedTasks,
		arg.Taskids,
		arg.Taskinsertedats,
		arg.Retrycounts,
		arg.Tenantid,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []*RestoreEvictedTasksRow
	for rows.Next() {
		var i RestoreEvictedTasksRow
		if err := rows.Scan(
			&i.TaskID,
			&i.TaskInsertedAt,
			&i.RetryCount,
			&i.Queued,
			&i.Queue,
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

const bulkCreateEvents = `-- name: BulkCreateEvents :many
WITH to_insert AS (
    SELECT
        UNNEST($1::UUID[]) AS tenant_id,
        UNNEST($2::UUID[]) AS external_id,
        UNNEST($3::TIMESTAMPTZ[]) AS seen_at,
        UNNEST($4::TEXT[]) AS key,
        UNNEST($5::JSONB[]) AS additional_metadata,
        -- Scopes are nullable
        UNNEST($6::TEXT[]) AS scope,
        -- Webhook names are nullable
        UNNEST($7::TEXT[]) AS triggering_webhook_name,
		UNNEST($8::UUID[]) AS payload_reference_id
)

INSERT INTO v1_event (
    tenant_id,
    external_id,
    seen_at,
    key,
    additional_metadata,
    scope,
	triggering_webhook_name,
    payload_reference_id
)

SELECT tenant_id, external_id, seen_at, key, additional_metadata, scope, triggering_webhook_name, payload_reference_id
FROM to_insert
ON CONFLICT (external_id, seen_at) DO NOTHING
RETURNING tenant_id, id, external_id, seen_at, key, additional_metadata, scope, triggering_webhook_name, payload_reference_id
`

type BulkCreateEventsParams struct {
	Tenantids              []uuid.UUID          `json:"tenantids"`
	Externalids            []uuid.UUID          `json:"externalids"`
	Seenats                []pgtype.Timestamptz `json:"seenats"`
	Keys                   []string             `json:"keys"`
	Additionalmetadatas    [][]byte             `json:"additionalmetadatas"`
	Scopes                 []pgtype.Text        `json:"scopes"`
	TriggeringWebhookNames []pgtype.Text        `json:"triggeringWebhookName"`
	PayloadReferenceIDs    []*uuid.UUID         `json:"payloadReferenceIds"`
}

func (q *Queries) BulkCreateEvents(ctx context.Context, db DBTX, arg BulkCreateEventsParams) ([]*V1Event, error) {
	rows, err := db.Query(ctx, bulkCreateEvents,
		arg.Tenantids,
		arg.Externalids,
		arg.Seenats,
		arg.Keys,
		arg.Additionalmetadatas,
		arg.Scopes,
		arg.TriggeringWebhookNames,
		arg.PayloadReferenceIDs,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []*V1Event
	for rows.Next() {
		var i V1Event
		if err := rows.Scan(
			&i.TenantID,
			&i.ID,
			&i.ExternalID,
			&i.SeenAt,
			&i.Key,
			&i.AdditionalMetadata,
			&i.Scope,
			&i.TriggeringWebhookName,
			&i.PayloadReferenceID,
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

// note: this is an overwrite because sqlc can't seem to figure out that the return type is `[]uuid.UUID` and not `[]*uuid.UUID` even though
// we filter out null ids in the query
const listDurableOrchestratorChildTaskExternalIds = `-- name: ListDurableOrchestratorChildTaskExternalIds :many
SELECT DISTINCT e.child_task_external_id
FROM v1_lookup_table l
JOIN v1_task orch ON (orch.id, orch.inserted_at, orch.is_dag_orchestrator) = (l.task_id, l.inserted_at, TRUE)
JOIN v1_durable_event_log_entry e ON (e.durable_task_id, e.durable_task_inserted_at) = (orch.id, orch.inserted_at)
WHERE
    l.external_id = ANY($1::uuid[])
    AND e.kind = 'RUN'
    AND e.child_task_external_id IS NOT NULL
`

func (q *Queries) ListDurableOrchestratorChildTaskExternalIds(ctx context.Context, db DBTX, externalids []uuid.UUID) ([]uuid.UUID, error) {
	rows, err := db.Query(ctx, listDurableOrchestratorChildTaskExternalIds, externalids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []uuid.UUID
	for rows.Next() {
		var child_task_external_id uuid.UUID
		if err := rows.Scan(&child_task_external_id); err != nil {
			return nil, err
		}
		items = append(items, child_task_external_id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

const listTasksForDispatch = `-- name: ListTasksForDispatch :many
SELECT
    v1_task.id, v1_task.inserted_at, v1_task.tenant_id, v1_task.queue, v1_task.action_id, v1_task.step_id, v1_task.step_readable_id, v1_task.workflow_id, v1_task.workflow_version_id, v1_task.workflow_run_id, v1_task.schedule_timeout, v1_task.step_timeout, v1_task.priority, v1_task.sticky, v1_task.desired_worker_id, v1_task.external_id, v1_task.display_name, v1_task.input, v1_task.retry_count, v1_task.internal_retry_count, v1_task.app_retry_count, v1_task.step_index, v1_task.additional_metadata, v1_task.dag_id, v1_task.dag_inserted_at, v1_task.parent_task_external_id, v1_task.parent_task_id, v1_task.parent_task_inserted_at, v1_task.child_index, v1_task.child_key, v1_task.initial_state, v1_task.initial_state_reason, v1_task.concurrency_parent_strategy_ids, v1_task.concurrency_strategy_ids, v1_task.concurrency_keys, v1_task.batch_key, v1_task.retry_backoff_factor, v1_task.retry_max_backoff, v1_task.is_durable, v1_task.desired_worker_label, v1_task.triggering_event_external_id, v1_task.triggering_event_key, v1_task.idempotency_key, v1_task.is_dag_orchestrator, v1_task.concurrency_max_runs, v1_task.payload_reference_id, v1_task.triggers, v1_task.dag_parent_task_run_ids, v1_task.child_task_desired_worker_labels, v1_task.task_input_payload_version, v1_task.auth_context,
    tr.task_id, tr.task_inserted_at, tr.retry_count, tr.worker_id, tr.batch_id, tr.batch_size, tr.batch_index, tr.batch_key, tr.tenant_id, tr.timeout_at, tr.evicted_at, tr.assigned_at, tr.acked_at,
    p.id AS payload_id,
    p.inserted_at AS payload_inserted_at,
    p.external_id AS payload_external_id,
    p.type AS payload_type,
    p.location AS payload_location,
    p.external_location_key AS payload_external_location_key,
    p.inline_content AS payload_inline_content,
    p.updated_at AS payload_updated_at
FROM unnest((SELECT $2::bigint[])) AS ids(id)
JOIN v1_task ON v1_task.tenant_id = $1::uuid
    AND v1_task.id = ids.id
JOIN v1_task_runtime tr ON tr.task_id = v1_task.id
    AND tr.task_inserted_at = v1_task.inserted_at
    AND tr.retry_count = v1_task.retry_count
    AND tr.tenant_id = v1_task.tenant_id
LEFT JOIN LATERAL read_payloads(
    ARRAY[v1_task.tenant_id],
    ARRAY[v1_task.id],
    ARRAY[v1_task.inserted_at],
    ARRAY['TASK_INPUT'::v1_payload_type],
    ARRAY[COALESCE(v1_task.payload_reference_id, '00000000-0000-0000-0000-000000000000'::uuid)]
) p ON true
`

// ListTasksForDispatchRow is hand-written because sqlc types the columns of a LEFT JOIN LATERAL
// function as NOT NULL.
type ListTasksForDispatchRow struct {
	V1Task        V1Task        `json:"v1_task"`
	V1TaskRuntime V1TaskRuntime `json:"v1_task_runtime"`
	V1Payload     *V1Payload    `json:"v1_payload"`
}

// The ids go through unnest of a scalar subquery so the custom and generic plans are costed the same
// (an initplan output is estimated at ten rows either way). With the array as a direct parameter, the
// custom plan knows the real length and wins for short arrays, so every execution is planned again.
//
// A task appears once per payload row read_payloads returns for it, and once with a nil V1Payload
// when it has none. A zero uuid stands in for a missing payload_reference_id.
func (q *Queries) ListTasksForDispatch(ctx context.Context, db DBTX, tenantId uuid.UUID, ids []int64) ([]*ListTasksForDispatchRow, error) {
	rows, err := db.Query(ctx, listTasksForDispatch, tenantId, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]*ListTasksForDispatchRow, 0, len(ids))
	for rows.Next() {
		var (
			i                          ListTasksForDispatchRow
			payloadID                  pgtype.Int8
			payloadInsertedAt          pgtype.Timestamptz
			payloadExternalID          *uuid.UUID
			payloadType                NullV1PayloadType
			payloadLocation            NullV1PayloadLocation
			payloadExternalLocationKey pgtype.Text
			payloadInlineContent       []byte
			payloadUpdatedAt           pgtype.Timestamptz
		)
		if err := rows.Scan(
			&i.V1Task.ID,
			&i.V1Task.InsertedAt,
			&i.V1Task.TenantID,
			&i.V1Task.Queue,
			&i.V1Task.ActionID,
			&i.V1Task.StepID,
			&i.V1Task.StepReadableID,
			&i.V1Task.WorkflowID,
			&i.V1Task.WorkflowVersionID,
			&i.V1Task.WorkflowRunID,
			&i.V1Task.ScheduleTimeout,
			&i.V1Task.StepTimeout,
			&i.V1Task.Priority,
			&i.V1Task.Sticky,
			&i.V1Task.DesiredWorkerID,
			&i.V1Task.ExternalID,
			&i.V1Task.DisplayName,
			&i.V1Task.Input,
			&i.V1Task.RetryCount,
			&i.V1Task.InternalRetryCount,
			&i.V1Task.AppRetryCount,
			&i.V1Task.StepIndex,
			&i.V1Task.AdditionalMetadata,
			&i.V1Task.DagID,
			&i.V1Task.DagInsertedAt,
			&i.V1Task.ParentTaskExternalID,
			&i.V1Task.ParentTaskID,
			&i.V1Task.ParentTaskInsertedAt,
			&i.V1Task.ChildIndex,
			&i.V1Task.ChildKey,
			&i.V1Task.InitialState,
			&i.V1Task.InitialStateReason,
			&i.V1Task.ConcurrencyParentStrategyIds,
			&i.V1Task.ConcurrencyStrategyIds,
			&i.V1Task.ConcurrencyKeys,
			&i.V1Task.BatchKey,
			&i.V1Task.RetryBackoffFactor,
			&i.V1Task.RetryMaxBackoff,
			&i.V1Task.IsDurable,
			&i.V1Task.DesiredWorkerLabel,
			&i.V1Task.TriggeringEventExternalID,
			&i.V1Task.TriggeringEventKey,
			&i.V1Task.IdempotencyKey,
			&i.V1Task.IsDagOrchestrator,
			&i.V1Task.ConcurrencyMaxRuns,
			&i.V1Task.PayloadReferenceID,
			&i.V1Task.Triggers,
			&i.V1Task.DagParentTaskRunIds,
			&i.V1Task.ChildTaskDesiredWorkerLabels,
			&i.V1Task.TaskInputPayloadVersion,
			&i.V1Task.AuthContext,
			&i.V1TaskRuntime.TaskID,
			&i.V1TaskRuntime.TaskInsertedAt,
			&i.V1TaskRuntime.RetryCount,
			&i.V1TaskRuntime.WorkerID,
			&i.V1TaskRuntime.BatchID,
			&i.V1TaskRuntime.BatchSize,
			&i.V1TaskRuntime.BatchIndex,
			&i.V1TaskRuntime.BatchKey,
			&i.V1TaskRuntime.TenantID,
			&i.V1TaskRuntime.TimeoutAt,
			&i.V1TaskRuntime.EvictedAt,
			&i.V1TaskRuntime.AssignedAt,
			&i.V1TaskRuntime.AckedAt,
			&payloadID,
			&payloadInsertedAt,
			&payloadExternalID,
			&payloadType,
			&payloadLocation,
			&payloadExternalLocationKey,
			&payloadInlineContent,
			&payloadUpdatedAt,
		); err != nil {
			return nil, err
		}
		if payloadID.Valid {
			i.V1Payload = &V1Payload{
				TenantID:            i.V1Task.TenantID,
				ID:                  payloadID.Int64,
				InsertedAt:          payloadInsertedAt,
				ExternalID:          *payloadExternalID,
				Type:                payloadType.V1PayloadType,
				Location:            payloadLocation.V1PayloadLocation,
				ExternalLocationKey: payloadExternalLocationKey,
				InlineContent:       payloadInlineContent,
				UpdatedAt:           payloadUpdatedAt,
			}
		}
		items = append(items, &i)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

const listFlattenedTasks = `-- name: ListFlattenedTasks :many
SELECT
    t.id,
    t.inserted_at,
    t.retry_count,
    t.external_id,
    t.workflow_run_id,
    t.additional_metadata,
    t.dag_id,
    t.dag_inserted_at,
    t.parent_task_id,
    t.child_index,
    t.child_key,
    t.step_readable_id,
    t.external_id AS workflow_run_external_id,
    t.workflow_id,
    t.step_id,
    t.is_dag_orchestrator,
    t.workflow_version_id,
    t.parent_task_external_id,
    t.is_durable,
    t.task_input_payload_version,
    t.payload_reference_id,
    NULL::uuid AS dag_payload_reference_id,
    t.priority,
    t.desired_worker_id,
    t.triggering_event_external_id,
    t.triggering_event_key,
    t.auth_context,
    t.action_id
FROM
    unnest($1::bigint[], $2::timestamptz[]) AS i(id, inserted_at)
JOIN
    v1_task t ON t.id = i.id AND t.inserted_at = i.inserted_at
WHERE
    t.inserted_at >= $3::timestamptz
    AND t.inserted_at <= $4::timestamptz
`

const listFlattenedDagTasks = `-- name: ListFlattenedDagTasks :many
SELECT
    t.id,
    t.inserted_at,
    t.retry_count,
    t.external_id,
    t.workflow_run_id,
    t.additional_metadata,
    t.dag_id,
    t.dag_inserted_at,
    t.parent_task_id,
    t.child_index,
    t.child_key,
    t.step_readable_id,
    i.external_id AS workflow_run_external_id,
    t.workflow_id,
    t.step_id,
    t.is_dag_orchestrator,
    t.workflow_version_id,
    t.parent_task_external_id,
    t.is_durable,
    t.task_input_payload_version,
    t.payload_reference_id,
    d.payload_reference_id AS dag_payload_reference_id,
    t.priority,
    t.desired_worker_id,
    t.triggering_event_external_id,
    t.triggering_event_key,
    t.auth_context,
    t.action_id
FROM
    unnest($1::bigint[], $2::timestamptz[], $3::uuid[]) AS i(id, inserted_at, external_id)
JOIN
    v1_dag d ON d.id = i.id AND d.inserted_at = i.inserted_at
JOIN
    v1_dag_to_task dt ON dt.dag_id = d.id AND dt.dag_inserted_at = d.inserted_at
JOIN
    v1_task t ON t.id = dt.task_id AND t.inserted_at = dt.task_inserted_at
WHERE
    d.inserted_at >= $4::timestamptz
    AND d.inserted_at <= $5::timestamptz
    AND dt.dag_inserted_at >= $4::timestamptz
    AND dt.dag_inserted_at <= $5::timestamptz
    -- a DAG's tasks are never inserted before the DAG itself
    AND t.inserted_at >= $4::timestamptz
`

type FlattenExternalIdsParams struct {
	Externalids []uuid.UUID `json:"externalids"`
	Tenantid    uuid.UUID   `json:"tenantid"`
}

type FlattenExternalIdsRow struct {
	ID                        int64              `json:"id"`
	InsertedAt                pgtype.Timestamptz `json:"inserted_at"`
	RetryCount                int32              `json:"retry_count"`
	ExternalID                uuid.UUID          `json:"external_id"`
	WorkflowRunID             uuid.UUID          `json:"workflow_run_id"`
	AdditionalMetadata        []byte             `json:"additional_metadata"`
	DagID                     pgtype.Int8        `json:"dag_id"`
	DagInsertedAt             pgtype.Timestamptz `json:"dag_inserted_at"`
	ParentTaskID              pgtype.Int8        `json:"parent_task_id"`
	ChildIndex                pgtype.Int8        `json:"child_index"`
	ChildKey                  pgtype.Text        `json:"child_key"`
	StepReadableID            string             `json:"step_readable_id"`
	WorkflowRunExternalID     uuid.UUID          `json:"workflow_run_external_id"`
	WorkflowID                uuid.UUID          `json:"workflow_id"`
	StepID                    uuid.UUID          `json:"step_id"`
	IsDagOrchestrator         bool               `json:"is_dag_orchestrator"`
	WorkflowVersionID         uuid.UUID          `json:"workflow_version_id"`
	ParentTaskExternalID      *uuid.UUID         `json:"parent_task_external_id"`
	IsDurable                 bool               `json:"is_durable"`
	TaskInputPayloadVersion   int16              `json:"task_input_payload_version"`
	PayloadReferenceID        *uuid.UUID         `json:"payload_reference_id"`
	DagPayloadReferenceID     *uuid.UUID         `json:"dag_payload_reference_id"`
	Priority                  pgtype.Int4        `json:"priority"`
	DesiredWorkerID           *uuid.UUID         `json:"desired_worker_id"`
	TriggeringEventExternalID *uuid.UUID         `json:"triggering_event_external_id"`
	TriggeringEventKey        pgtype.Text        `json:"triggering_event_key"`
	AuthContext               []byte             `json:"auth_context"`
	ActionID                  string             `json:"action_id"`
}

// flattenKeys collects the primary keys that one kind of v1_lookup_table row (task or DAG) points
// at, along with the inserted_at range they span.
type flattenKeys struct {
	minInsertedAt pgtype.Timestamptz
	maxInsertedAt pgtype.Timestamptz
	ids           []int64
	insertedAts   []pgtype.Timestamptz
	externalIds   []uuid.UUID
}

func (k *flattenKeys) add(id int64, insertedAt pgtype.Timestamptz, externalId uuid.UUID) {
	if len(k.ids) == 0 || insertedAt.Time.Before(k.minInsertedAt.Time) {
		k.minInsertedAt = insertedAt
	}

	if len(k.ids) == 0 || insertedAt.Time.After(k.maxInsertedAt.Time) {
		k.maxInsertedAt = insertedAt
	}

	k.ids = append(k.ids, id)
	k.insertedAts = append(k.insertedAts, insertedAt)
	k.externalIds = append(k.externalIds, externalId)
}

// FlattenExternalIds returns the tasks behind a set of external ids: the task itself for a task's
// external id, and every task in the DAG for a DAG's external id.
//
// The ids are resolved through v1_lookup_table in a statement of their own, and the inserted_at
// range of the rows they point at is then passed to the v1_task and v1_dag statements as plain
// parameters under forceCustomPlan. That is what lets the planner prune those tables to the
// partitions inside the range. A range computed within the statement that reads v1_task is only
// known once it is executing, by which point every partition has been locked and initialized, and
// on a cached generic plan the partitions are locked before the parameters are looked at.
//
// The statements do not share a snapshot unless db is a transaction. Lookup rows are written in the
// same statement as the row they point at and are never updated, so a later snapshot still finds it.
func (q *Queries) FlattenExternalIds(ctx context.Context, db DBTX, arg FlattenExternalIdsParams) ([]*FlattenExternalIdsRow, error) {
	if len(arg.Externalids) == 0 {
		return nil, nil
	}

	lookups, err := q.LookupExternalIds(ctx, db, LookupExternalIdsParams(arg))
	if err != nil {
		return nil, err
	}

	var tasks, dags flattenKeys

	for _, l := range lookups {
		if l.TaskID.Valid {
			tasks.add(l.TaskID.Int64, l.InsertedAt, l.ExternalID)
		}

		if l.DagID.Valid {
			dags.add(l.DagID.Int64, l.InsertedAt, l.ExternalID)
		}
	}

	var items []*FlattenExternalIdsRow

	if len(tasks.ids) > 0 {
		rows, err := db.Query(ctx, listFlattenedTasks, forceCustomPlan,
			tasks.ids,
			tasks.insertedAts,
			tasks.minInsertedAt,
			tasks.maxInsertedAt,
		)
		if err != nil {
			return nil, err
		}

		items, err = appendFlattenExternalIdsRows(items, rows)
		if err != nil {
			return nil, err
		}
	}

	if len(dags.ids) > 0 {
		rows, err := db.Query(ctx, listFlattenedDagTasks, forceCustomPlan,
			dags.ids,
			dags.insertedAts,
			dags.externalIds,
			dags.minInsertedAt,
			dags.maxInsertedAt,
		)
		if err != nil {
			return nil, err
		}

		items, err = appendFlattenExternalIdsRows(items, rows)
		if err != nil {
			return nil, err
		}
	}

	return items, nil
}

func (q *Queries) GetTaskByIdInsertedAt(ctx context.Context, db DBTX, id int64, insertedAt pgtype.Timestamptz) (*FlattenExternalIdsRow, error) {
	rows, err := db.Query(ctx, listFlattenedTasks, forceCustomPlan, []int64{id}, []pgtype.Timestamptz{insertedAt}, insertedAt, insertedAt)
	if err != nil {
		return nil, err
	}

	tasks, err := appendFlattenExternalIdsRows(nil, rows)
	if err != nil {
		return nil, err
	}

	if len(tasks) == 0 {
		return nil, pgx.ErrNoRows
	}

	return tasks[0], nil
}

func appendFlattenExternalIdsRows(items []*FlattenExternalIdsRow, rows pgx.Rows) ([]*FlattenExternalIdsRow, error) {
	defer rows.Close()
	for rows.Next() {
		var i FlattenExternalIdsRow
		if err := rows.Scan(
			&i.ID,
			&i.InsertedAt,
			&i.RetryCount,
			&i.ExternalID,
			&i.WorkflowRunID,
			&i.AdditionalMetadata,
			&i.DagID,
			&i.DagInsertedAt,
			&i.ParentTaskID,
			&i.ChildIndex,
			&i.ChildKey,
			&i.StepReadableID,
			&i.WorkflowRunExternalID,
			&i.WorkflowID,
			&i.StepID,
			&i.IsDagOrchestrator,
			&i.WorkflowVersionID,
			&i.ParentTaskExternalID,
			&i.IsDurable,
			&i.TaskInputPayloadVersion,
			&i.PayloadReferenceID,
			&i.DagPayloadReferenceID,
			&i.Priority,
			&i.DesiredWorkerID,
			&i.TriggeringEventExternalID,
			&i.TriggeringEventKey,
			&i.AuthContext,
			&i.ActionID,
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

const listTaskMetas = `-- name: ListTaskMetas :many
SELECT
    id,
    inserted_at,
    external_id,
    retry_count,
    workflow_id,
    workflow_run_id,
    additional_metadata,
    step_readable_id,
    action_id,
    display_name,
    workflow_version_id,
    step_id,
    is_dag_orchestrator,
    EXISTS (
        SELECT 1
        FROM "Job" j
        JOIN "Step" s ON s."jobId" = j."id"
        WHERE
            j."workflowVersionId" = v1_task.workflow_version_id
            AND s."isDagOrchestrator"
    ) AS was_triggered_by_dag_orchestrator
FROM
    v1_task
WHERE
    tenant_id = $1
    AND id = ANY($2::bigint[])
    AND inserted_at >= $3::timestamptz
    AND inserted_at <= $4::timestamptz
`

type ListTaskMetasParams struct {
	TenantID      uuid.UUID          `json:"tenant_id"`
	Ids           []int64            `json:"ids"`
	MinInsertedAt pgtype.Timestamptz `json:"minInsertedAt"`
	MaxInsertedAt pgtype.Timestamptz `json:"maxInsertedAt"`
}

type ListTaskMetasRow struct {
	ID                            int64              `json:"id"`
	InsertedAt                    pgtype.Timestamptz `json:"inserted_at"`
	ExternalID                    uuid.UUID          `json:"external_id"`
	RetryCount                    int32              `json:"retry_count"`
	WorkflowID                    uuid.UUID          `json:"workflow_id"`
	WorkflowRunID                 uuid.UUID          `json:"workflow_run_id"`
	AdditionalMetadata            []byte             `json:"additional_metadata"`
	StepReadableID                string             `json:"step_readable_id"`
	ActionID                      string             `json:"action_id"`
	DisplayName                   string             `json:"display_name"`
	WorkflowVersionID             uuid.UUID          `json:"workflow_version_id"`
	StepID                        uuid.UUID          `json:"step_id"`
	IsDagOrchestrator             bool               `json:"is_dag_orchestrator"`
	WasTriggeredByDagOrchestrator bool               `json:"was_triggered_by_dag_orchestrator"`
}

// ListTaskMetas is hand-written so that it can use forceCustomPlan, which lets Postgres lock only the v1_task
// partitions between MinInsertedAt and MaxInsertedAt.
func (q *Queries) ListTaskMetas(ctx context.Context, db DBTX, arg ListTaskMetasParams) ([]*ListTaskMetasRow, error) {
	rows, err := db.Query(ctx, listTaskMetas, forceCustomPlan, arg.TenantID, arg.Ids, arg.MinInsertedAt, arg.MaxInsertedAt)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []*ListTaskMetasRow
	for rows.Next() {
		var i ListTaskMetasRow
		if err := rows.Scan(
			&i.ID,
			&i.InsertedAt,
			&i.ExternalID,
			&i.RetryCount,
			&i.WorkflowID,
			&i.WorkflowRunID,
			&i.AdditionalMetadata,
			&i.StepReadableID,
			&i.ActionID,
			&i.DisplayName,
			&i.WorkflowVersionID,
			&i.StepID,
			&i.IsDagOrchestrator,
			&i.WasTriggeredByDagOrchestrator,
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
