-- name: LockTaskVersionName :exec
-- Serializes registrations of one definition so that two first registrations of a version cannot
-- both insert it, and so the latest flag moves under one writer at a time.
SELECT pg_advisory_xact_lock(hashtext(@tenant_id::text || '/' || @namespace::text || '/' || @name::text)::bigint);

-- name: GetLatestTaskVersion :one
SELECT
    *
FROM
    v2_task_version
WHERE
    tenant_id = @tenant_id::uuid
    AND namespace = @namespace::text
    AND name = @name::text
    AND is_latest
    AND deleted_at IS NULL;

-- name: GetTaskVersion :one
SELECT
    *
FROM
    v2_task_version
WHERE
    tenant_id = @tenant_id::uuid
    AND namespace = @namespace::text
    AND name = @name::text
    AND version = @version::text
    AND deleted_at IS NULL;

-- name: GetTaskVersionByID :one
SELECT
    *
FROM
    v2_task_version
WHERE
    id = @id::uuid;

-- name: ListDAGSteps :many
-- The steps of a DAG version in registration order, the on-failure step among them.
SELECT
    *
FROM
    v2_dag_step
WHERE
    dag_task_version_id = @dag_task_version_id::uuid
ORDER BY
    position;

-- name: UpsertDAGVersion :exec
INSERT INTO v2_dag_version (
    task_version_id,
    tenant_id,
    namespace
) VALUES (
    @task_version_id::uuid,
    @tenant_id::uuid,
    @namespace::text
) ON CONFLICT (task_version_id) DO UPDATE SET
    updated_at = now();

-- name: DeleteDAGVersion :exec
-- A definition re-registered as a single task is no DAG any more.
DELETE FROM
    v2_dag_version
WHERE
    task_version_id = @task_version_id::uuid;

-- name: TombstoneDAGStepDefinitions :exec
-- Tombstones the definitions of the steps of a DAG version that are not among readable_ids: the
-- steps a re-registration dropped. Never deleted: active tasks reference them.
UPDATE
    v2_task_version
SET
    deleted_at = now()
WHERE
    id IN (
        SELECT task_version_id
        FROM v2_dag_step
        WHERE dag_task_version_id = @dag_task_version_id::uuid
            AND NOT (readable_id = ANY(@readable_ids::text[]))
    )
    AND deleted_at IS NULL;

-- name: DeleteDAGSteps :exec
DELETE FROM
    v2_dag_step
WHERE
    dag_task_version_id = @dag_task_version_id::uuid;

-- name: InsertDAGStep :batchexec
INSERT INTO v2_dag_step (
    dag_task_version_id,
    readable_id,
    task_version_id,
    position,
    parent_readable_ids,
    is_on_failure
) VALUES (
    @dag_task_version_id::uuid,
    @readable_id::text,
    @task_version_id::uuid,
    @position::smallint,
    @parent_readable_ids::text[],
    @is_on_failure::boolean
);

-- name: ClearTaskVersionLatest :exec
-- Run before a new version is inserted: the latest index is checked per row, so the old latest
-- has to be cleared in an earlier statement than the one that sets the new.
UPDATE
    v2_task_version
SET
    is_latest = false
WHERE
    tenant_id = @tenant_id::uuid
    AND namespace = @namespace::text
    AND name = @name::text
    AND is_latest
    AND deleted_at IS NULL;

-- name: InsertTaskVersion :one
INSERT INTO v2_task_version (
    id,
    tenant_id,
    namespace,
    name,
    is_durable,
    version,
    checksum,
    action_id,
    schedule_timeout,
    execution_timeout,
    retries,
    max_reassignments,
    retry_backoff_factor,
    retry_max_backoff,
    default_priority,
    sticky,
    batch_max_size,
    batch_max_interval,
    batch_group_key,
    batch_group_max_runs,
    batch_broadcast_output,
    idempotency_key_expression,
    idempotency_key_ttl,
    idempotency_method,
    event_triggers,
    input_schema,
    paused_at,
    paused_cron_behavior,
    paused_scheduled_behavior,
    paused_queue_ttl
) VALUES (
    @id::uuid,
    @tenant_id::uuid,
    @namespace::text,
    @name::text,
    @is_durable::boolean,
    @version::text,
    @checksum::text,
    @action_id::text,
    @schedule_timeout::interval,
    @execution_timeout::interval,
    @retries::integer,
    sqlc.narg('max_reassignments')::integer,
    sqlc.narg('retry_backoff_factor')::double precision,
    sqlc.narg('retry_max_backoff')::interval,
    @default_priority::integer,
    @sticky::v2_sticky_strategy,
    sqlc.narg('batch_max_size')::integer,
    sqlc.narg('batch_max_interval')::interval,
    sqlc.narg('batch_group_key')::text,
    sqlc.narg('batch_group_max_runs')::integer,
    @batch_broadcast_output::boolean,
    sqlc.narg('idempotency_key_expression')::text,
    sqlc.narg('idempotency_key_ttl')::interval,
    sqlc.narg('idempotency_method')::v2_idempotency_method,
    @event_triggers::text[],
    sqlc.narg('input_schema')::jsonb,
    sqlc.narg('paused_at')::timestamptz,
    sqlc.narg('paused_cron_behavior')::v2_paused_queue_behavior,
    sqlc.narg('paused_scheduled_behavior')::v2_paused_queue_behavior,
    sqlc.narg('paused_queue_ttl')::interval
) RETURNING *;

-- name: UpdateTaskVersion :one
UPDATE
    v2_task_version
SET
    is_durable = @is_durable::boolean,
    checksum = @checksum::text,
    action_id = @action_id::text,
    schedule_timeout = @schedule_timeout::interval,
    execution_timeout = @execution_timeout::interval,
    retries = @retries::integer,
    max_reassignments = sqlc.narg('max_reassignments')::integer,
    retry_backoff_factor = sqlc.narg('retry_backoff_factor')::double precision,
    retry_max_backoff = sqlc.narg('retry_max_backoff')::interval,
    default_priority = @default_priority::integer,
    sticky = @sticky::v2_sticky_strategy,
    batch_max_size = sqlc.narg('batch_max_size')::integer,
    batch_max_interval = sqlc.narg('batch_max_interval')::interval,
    batch_group_key = sqlc.narg('batch_group_key')::text,
    batch_group_max_runs = sqlc.narg('batch_group_max_runs')::integer,
    batch_broadcast_output = @batch_broadcast_output::boolean,
    idempotency_key_expression = sqlc.narg('idempotency_key_expression')::text,
    idempotency_key_ttl = sqlc.narg('idempotency_key_ttl')::interval,
    idempotency_method = sqlc.narg('idempotency_method')::v2_idempotency_method,
    event_triggers = @event_triggers::text[],
    input_schema = sqlc.narg('input_schema')::jsonb,
    updated_at = now()
WHERE
    id = @id::uuid
RETURNING *;

-- name: DeleteTaskVersionConcurrency :exec
DELETE FROM
    v2_task_version_concurrency
WHERE
    task_version_id = @task_version_id::uuid;

-- name: InsertTaskVersionConcurrency :batchexec
INSERT INTO v2_task_version_concurrency (
    task_version_id,
    position,
    strategy,
    expression,
    max_runs,
    max_runs_expression,
    shared_strategy_name
) VALUES (
    @task_version_id::uuid,
    @position::smallint,
    sqlc.narg('strategy')::v2_concurrency_limit_strategy,
    sqlc.narg('expression')::text,
    sqlc.narg('max_runs')::integer,
    sqlc.narg('max_runs_expression')::text,
    sqlc.narg('shared_strategy_name')::text
);

-- name: DeleteTaskVersionRateLimits :exec
DELETE FROM
    v2_task_version_rate_limit
WHERE
    task_version_id = @task_version_id::uuid;

-- name: InsertTaskVersionRateLimit :batchexec
INSERT INTO v2_task_version_rate_limit (
    task_version_id,
    key,
    key_expression,
    units,
    units_expression,
    limit_value,
    limit_expression,
    duration,
    duration_expression
) VALUES (
    @task_version_id::uuid,
    @key::text,
    sqlc.narg('key_expression')::text,
    @units::integer,
    sqlc.narg('units_expression')::text,
    sqlc.narg('limit_value')::integer,
    sqlc.narg('limit_expression')::text,
    sqlc.narg('duration')::text,
    sqlc.narg('duration_expression')::text
);

-- name: DeleteTaskVersionDesiredWorkerLabels :exec
DELETE FROM
    v2_task_version_desired_worker_label
WHERE
    task_version_id = @task_version_id::uuid;

-- name: InsertTaskVersionDesiredWorkerLabel :batchexec
INSERT INTO v2_task_version_desired_worker_label (
    task_version_id,
    key,
    str_value,
    int_value,
    required,
    comparator,
    weight
) VALUES (
    @task_version_id::uuid,
    @key::text,
    sqlc.narg('str_value')::text,
    sqlc.narg('int_value')::integer,
    @required::boolean,
    @comparator::v2_worker_label_comparator,
    @weight::integer
);

-- name: DeleteTaskVersionSlotRequests :exec
DELETE FROM
    v2_task_version_slot_request
WHERE
    task_version_id = @task_version_id::uuid;

-- name: InsertTaskVersionSlotRequest :batchexec
INSERT INTO v2_task_version_slot_request (
    task_version_id,
    slot_type,
    units
) VALUES (
    @task_version_id::uuid,
    @slot_type::text,
    @units::integer
);

-- name: ListTaskVersionSlotRequests :many
-- The slot types a version needs free on its worker, with the units of each. Every registered
-- version has at least one row: the SDKs send {default: 1} or {durable: 1} when the user declares
-- nothing, and registration writes the same when a client sends none.
SELECT
    slot_type,
    units
FROM
    v2_task_version_slot_request
WHERE
    task_version_id = @task_version_id::uuid
ORDER BY
    slot_type;

-- name: DeleteTaskVersionWaitConditions :exec
DELETE FROM
    v2_task_version_wait_condition
WHERE
    task_version_id = @task_version_id::uuid;

-- name: InsertTaskVersionWaitCondition :batchexec
INSERT INTO v2_task_version_wait_condition (
    task_version_id,
    position,
    kind,
    readable_data_key,
    action,
    or_group_id,
    expression,
    sleep_duration,
    event_key,
    parent_readable_id
) VALUES (
    @task_version_id::uuid,
    @position::smallint,
    @kind::v2_task_version_wait_kind,
    @readable_data_key::text,
    @action::v2_wait_action,
    @or_group_id::uuid,
    sqlc.narg('expression')::text,
    sqlc.narg('sleep_duration')::interval,
    sqlc.narg('event_key')::text,
    sqlc.narg('parent_readable_id')::text
);

-- name: ListTaskVersionsForEventKey :many
SELECT
    c.*
FROM
    v2_task_version_event_trigger t
JOIN
    v2_task_version c ON c.id = t.task_version_id
WHERE
    t.tenant_id = @tenant_id::uuid
    AND t.namespace = @namespace::text
    AND t.event_key = @event_key::text
    AND c.deleted_at IS NULL;

-- name: ReplaceEventTriggers :exec
-- Makes the definition's trigger rows exactly (event_keys x task_version_id): rows of other versions
-- and dropped keys go, kept keys stay, new keys are added. Kept rows are not deleted and re-inserted
-- because the primary key is checked against rows deleted in the same statement.
WITH deleted AS (
    DELETE FROM
        v2_task_version_event_trigger t
    USING
        v2_task_version c
    WHERE
        t.task_version_id = c.id
        AND c.tenant_id = @tenant_id::uuid
        AND c.namespace = @namespace::text
        AND c.name = @name::text
        AND NOT (t.task_version_id = @task_version_id::uuid AND t.event_key = ANY(@event_keys::text[]))
)
INSERT INTO v2_task_version_event_trigger (
    tenant_id,
    namespace,
    event_key,
    task_version_id
)
SELECT
    @tenant_id::uuid,
    @namespace::text,
    unnest(@event_keys::text[]),
    @task_version_id::uuid
ON CONFLICT DO NOTHING;

-- name: PauseTaskVersion :many
-- Pause is state of the definition: every version row of the name and the definitions of their steps. Run under
-- LockTaskVersionName in the same transaction, so a registration cannot add rows it misses.
WITH roots AS (
    SELECT
        id
    FROM
        v2_task_version
    WHERE
        tenant_id = @tenant_id::uuid
        AND namespace = @namespace::text
        AND name = @name::text
        AND deleted_at IS NULL
)
UPDATE
    v2_task_version
SET
    paused_at = now(),
    paused_cron_behavior = @paused_cron_behavior::v2_paused_queue_behavior,
    paused_scheduled_behavior = @paused_scheduled_behavior::v2_paused_queue_behavior,
    paused_queue_ttl = @paused_queue_ttl::interval
WHERE
    id IN (SELECT id FROM roots)
    OR id IN (SELECT task_version_id FROM v2_dag_step WHERE dag_task_version_id IN (SELECT id FROM roots))
RETURNING
    id;

-- name: UnpauseTaskVersion :many
-- Run under LockTaskVersionName in the same transaction, as PauseTaskVersion.
WITH roots AS (
    SELECT
        id
    FROM
        v2_task_version
    WHERE
        tenant_id = @tenant_id::uuid
        AND namespace = @namespace::text
        AND name = @name::text
        AND deleted_at IS NULL
)
UPDATE
    v2_task_version
SET
    paused_at = NULL,
    paused_cron_behavior = NULL,
    paused_scheduled_behavior = NULL,
    paused_queue_ttl = NULL
WHERE
    id IN (SELECT id FROM roots)
    OR id IN (SELECT task_version_id FROM v2_dag_step WHERE dag_task_version_id IN (SELECT id FROM roots))
RETURNING
    id;

-- name: ListPausedTaskVersions :many
-- The scheduler's snapshot of a namespace's paused definitions: their tasks stay queued, and are
-- cancelled once queued past the pause's queue TTL.
SELECT
    id,
    paused_at,
    paused_queue_ttl
FROM
    v2_task_version
WHERE
    tenant_id = @tenant_id::uuid
    AND namespace = @namespace::text
    AND paused_at IS NOT NULL
    AND deleted_at IS NULL;

-- name: UpsertConcurrencyStrategy :exec
-- A shared strategy is declared by the registrations that reference it; the latest declaration wins,
-- as v1_tenant_concurrency did.
INSERT INTO v2_concurrency_strategy (
    tenant_id,
    namespace,
    last_event_id,
    chunk_ranges,
    topic_id,
    name,
    strategy,
    expression,
    max_runs,
    max_runs_expression
) VALUES (
    @tenant_id::uuid,
    @namespace::text,
    0,
    '{}',
    @topic_id::uuid,
    @name::text,
    @strategy::v2_concurrency_limit_strategy,
    @expression::text,
    @max_runs::integer,
    sqlc.narg('max_runs_expression')::text
) ON CONFLICT (tenant_id, namespace, name) DO UPDATE SET
    strategy = EXCLUDED.strategy,
    expression = EXCLUDED.expression,
    max_runs = EXCLUDED.max_runs,
    max_runs_expression = EXCLUDED.max_runs_expression,
    updated_at = now();

-- name: ListTaskVersionConcurrency :many
-- A version's concurrency strategies in position order, a shared one resolved to its row; a shared
-- strategy that is not declared (yet) is left out.
SELECT
    c.position,
    c.shared_strategy_name,
    (CASE WHEN c.shared_strategy_name IS NULL THEN c.strategy ELSE s.strategy END)::v2_concurrency_limit_strategy AS strategy,
    (CASE WHEN c.shared_strategy_name IS NULL THEN c.expression ELSE s.expression END)::text AS expression,
    COALESCE(CASE WHEN c.shared_strategy_name IS NULL THEN c.max_runs ELSE s.max_runs END, 0)::integer AS max_runs,
    COALESCE(CASE WHEN c.shared_strategy_name IS NULL THEN c.max_runs_expression ELSE s.max_runs_expression END, '')::text AS max_runs_expression
FROM
    v2_task_version_concurrency c
JOIN
    v2_task_version v ON v.id = c.task_version_id
LEFT JOIN
    v2_concurrency_strategy s ON s.tenant_id = v.tenant_id AND s.namespace = v.namespace AND s.name = c.shared_strategy_name
WHERE
    c.task_version_id = @task_version_id::uuid
    AND (c.shared_strategy_name IS NULL OR s.name IS NOT NULL)
ORDER BY
    c.position;

-- name: ListTaskVersionWaitConditions :many
SELECT
    kind,
    readable_data_key,
    action,
    or_group_id,
    expression,
    sleep_duration,
    event_key,
    parent_readable_id
FROM
    v2_task_version_wait_condition
WHERE
    task_version_id = @task_version_id::uuid
ORDER BY
    position;

-- name: ListTaskVersionDesiredWorkerLabels :many
SELECT
    key,
    str_value,
    int_value,
    required,
    comparator,
    weight
FROM
    v2_task_version_desired_worker_label
WHERE
    task_version_id = @task_version_id::uuid
ORDER BY
    key;

-- name: ListTaskVersionRateLimits :many
SELECT
    key,
    key_expression,
    units,
    units_expression,
    limit_value,
    limit_expression,
    duration,
    duration_expression
FROM
    v2_task_version_rate_limit
WHERE
    task_version_id = @task_version_id::uuid
ORDER BY
    key;

-- name: ListTaskVersionsByIDs :many
-- What the OLAP writer projects of a version: its name, whether it is a DAG, a DAG's step or
-- durable, and how many steps a DAG has.
SELECT
    v.id,
    v.name,
    v.is_durable,
    EXISTS (SELECT 1 FROM v2_dag_version d WHERE d.task_version_id = v.id)::boolean AS is_dag,
    EXISTS (SELECT 1 FROM v2_dag_step s WHERE s.task_version_id = v.id)::boolean AS is_step,
    v.action_id,
    v.schedule_timeout,
    v.execution_timeout,
    (
        SELECT count(*)
        FROM v2_dag_step s
        WHERE s.dag_task_version_id = v.id
    )::integer AS steps
FROM
    v2_task_version v
WHERE
    v.id = ANY(@ids::uuid[]);

-- name: ListLatestTaskVersions :many
-- The API's workflow list (05b-olap-core.md, REST reads): the tenant's definitions other than the
-- steps of a DAG, each as its latest version, newest first. name is v1's substring search (ListWorkflows: iLIKE).
SELECT
    sqlc.embed(v),
    count(*) OVER () AS total
FROM
    v2_task_version v
WHERE
    v.tenant_id = @tenant_id::uuid
    AND v.is_latest
    AND v.deleted_at IS NULL
    AND NOT EXISTS (SELECT 1 FROM v2_dag_step s WHERE s.task_version_id = v.id)
    AND (sqlc.narg('name')::text IS NULL OR v.name ILIKE concat('%', sqlc.narg('name')::text, '%'))
ORDER BY
    v.created_at DESC, v.id
LIMIT
    @row_limit::bigint
OFFSET
    @row_offset::bigint;

-- name: GetDAGVersion :one
SELECT
    *
FROM
    v2_dag_version
WHERE
    task_version_id = @task_version_id::uuid;

-- name: SetDynamicDAGRequest :exec
UPDATE
    v2_dag_version
SET
    dynamic_request = @request::bytea
WHERE
    task_version_id = @task_version_id::uuid;

-- name: GetLatestDAGKind :one
-- Whether the latest version of a name is a DAG, and a dynamic one.
SELECT
    v.id,
    (d.task_version_id IS NOT NULL)::boolean AS is_dag,
    (d.dynamic_request IS NOT NULL)::boolean AS is_dynamic
FROM
    v2_task_version v
LEFT JOIN
    v2_dag_version d ON d.task_version_id = v.id
WHERE
    v.tenant_id = @tenant_id::uuid
    AND v.namespace = @namespace::text
    AND v.name = @name::text
    AND v.is_latest
    AND v.deleted_at IS NULL;
