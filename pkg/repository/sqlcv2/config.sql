-- name: LockTaskConfigName :exec
-- Serializes registrations of one definition so that two first registrations of a version cannot
-- both insert it, and so the latest flag moves under one writer at a time.
SELECT pg_advisory_xact_lock(hashtext(@tenant_id::text || '/' || @namespace::text || '/' || @name::text)::bigint);

-- name: GetLatestTaskConfig :one
SELECT
    *
FROM
    v2_task_config
WHERE
    tenant_id = @tenant_id::uuid
    AND namespace = @namespace::text
    AND name = @name::text
    AND is_latest
    AND parent_config_id IS NULL
    AND deleted_at IS NULL;

-- name: GetTaskConfigVersion :one
SELECT
    *
FROM
    v2_task_config
WHERE
    tenant_id = @tenant_id::uuid
    AND namespace = @namespace::text
    AND name = @name::text
    AND version = @version::text
    AND parent_config_id IS NULL
    AND deleted_at IS NULL;

-- name: GetTaskConfig :one
SELECT
    *
FROM
    v2_task_config
WHERE
    id = @id::uuid;

-- name: ClearTaskConfigLatest :exec
-- Run before a new version is inserted: the latest index is checked per row, so the old latest
-- has to be cleared in an earlier statement than the one that sets the new.
UPDATE
    v2_task_config
SET
    is_latest = false
WHERE
    tenant_id = @tenant_id::uuid
    AND namespace = @namespace::text
    AND name = @name::text
    AND is_latest
    AND parent_config_id IS NULL
    AND deleted_at IS NULL;

-- name: InsertTaskConfig :one
INSERT INTO v2_task_config (
    id,
    tenant_id,
    namespace,
    name,
    kind,
    version,
    checksum,
    action_id,
    schedule_timeout,
    execution_timeout,
    retries,
    retry_backoff_factor,
    retry_max_backoff,
    default_priority,
    sticky,
    concurrency,
    rate_limits,
    desired_worker_labels,
    slot_requests,
    batch,
    wait_conditions,
    dag_shape,
    event_triggers,
    input_schema,
    idempotency,
    paused_at,
    paused_cron_behavior,
    paused_scheduled_behavior,
    paused_queue_ttl
) VALUES (
    @id::uuid,
    @tenant_id::uuid,
    @namespace::text,
    @name::text,
    @kind::v2_task_config_kind,
    @version::text,
    @checksum::text,
    sqlc.narg('action_id')::text,
    @schedule_timeout::interval,
    @execution_timeout::interval,
    @retries::integer,
    sqlc.narg('retry_backoff_factor')::double precision,
    sqlc.narg('retry_max_backoff')::interval,
    @default_priority::integer,
    @sticky::v2_sticky_strategy,
    sqlc.narg('concurrency')::jsonb,
    sqlc.narg('rate_limits')::jsonb,
    sqlc.narg('desired_worker_labels')::jsonb,
    sqlc.narg('slot_requests')::jsonb,
    sqlc.narg('batch')::jsonb,
    sqlc.narg('wait_conditions')::jsonb,
    sqlc.narg('dag_shape')::jsonb,
    @event_triggers::text[],
    sqlc.narg('input_schema')::jsonb,
    sqlc.narg('idempotency')::jsonb,
    sqlc.narg('paused_at')::timestamptz,
    sqlc.narg('paused_cron_behavior')::v2_paused_queue_behavior,
    sqlc.narg('paused_scheduled_behavior')::v2_paused_queue_behavior,
    sqlc.narg('paused_queue_ttl')::interval
) RETURNING *;

-- name: UpdateTaskConfig :one
UPDATE
    v2_task_config
SET
    kind = @kind::v2_task_config_kind,
    checksum = @checksum::text,
    action_id = sqlc.narg('action_id')::text,
    schedule_timeout = @schedule_timeout::interval,
    execution_timeout = @execution_timeout::interval,
    retries = @retries::integer,
    retry_backoff_factor = sqlc.narg('retry_backoff_factor')::double precision,
    retry_max_backoff = sqlc.narg('retry_max_backoff')::interval,
    default_priority = @default_priority::integer,
    sticky = @sticky::v2_sticky_strategy,
    concurrency = sqlc.narg('concurrency')::jsonb,
    rate_limits = sqlc.narg('rate_limits')::jsonb,
    desired_worker_labels = sqlc.narg('desired_worker_labels')::jsonb,
    slot_requests = sqlc.narg('slot_requests')::jsonb,
    batch = sqlc.narg('batch')::jsonb,
    wait_conditions = sqlc.narg('wait_conditions')::jsonb,
    dag_shape = sqlc.narg('dag_shape')::jsonb,
    event_triggers = @event_triggers::text[],
    input_schema = sqlc.narg('input_schema')::jsonb,
    idempotency = sqlc.narg('idempotency')::jsonb,
    revision = revision + 1,
    updated_at = now()
WHERE
    id = @id::uuid
RETURNING *;

-- name: UpsertStepConfig :one
-- A new step takes the pause state passed in, the definition's; an existing step keeps its own,
-- which PauseTaskConfig set together with every other row of the definition.
INSERT INTO v2_task_config (
    id,
    tenant_id,
    namespace,
    name,
    kind,
    parent_config_id,
    step_readable_id,
    version,
    checksum,
    action_id,
    schedule_timeout,
    execution_timeout,
    retries,
    retry_backoff_factor,
    retry_max_backoff,
    default_priority,
    sticky,
    concurrency,
    rate_limits,
    desired_worker_labels,
    slot_requests,
    batch,
    wait_conditions,
    paused_at,
    paused_cron_behavior,
    paused_scheduled_behavior,
    paused_queue_ttl
) VALUES (
    @id::uuid,
    @tenant_id::uuid,
    @namespace::text,
    @name::text,
    @kind::v2_task_config_kind,
    @parent_config_id::uuid,
    @step_readable_id::text,
    @version::text,
    @checksum::text,
    @action_id::text,
    @schedule_timeout::interval,
    @execution_timeout::interval,
    @retries::integer,
    sqlc.narg('retry_backoff_factor')::double precision,
    sqlc.narg('retry_max_backoff')::interval,
    @default_priority::integer,
    @sticky::v2_sticky_strategy,
    sqlc.narg('concurrency')::jsonb,
    sqlc.narg('rate_limits')::jsonb,
    sqlc.narg('desired_worker_labels')::jsonb,
    sqlc.narg('slot_requests')::jsonb,
    sqlc.narg('batch')::jsonb,
    sqlc.narg('wait_conditions')::jsonb,
    sqlc.narg('paused_at')::timestamptz,
    sqlc.narg('paused_cron_behavior')::v2_paused_queue_behavior,
    sqlc.narg('paused_scheduled_behavior')::v2_paused_queue_behavior,
    sqlc.narg('paused_queue_ttl')::interval
)
ON CONFLICT (parent_config_id, step_readable_id) WHERE parent_config_id IS NOT NULL AND deleted_at IS NULL
DO UPDATE SET
    kind = EXCLUDED.kind,
    checksum = EXCLUDED.checksum,
    action_id = EXCLUDED.action_id,
    schedule_timeout = EXCLUDED.schedule_timeout,
    execution_timeout = EXCLUDED.execution_timeout,
    retries = EXCLUDED.retries,
    retry_backoff_factor = EXCLUDED.retry_backoff_factor,
    retry_max_backoff = EXCLUDED.retry_max_backoff,
    default_priority = EXCLUDED.default_priority,
    sticky = EXCLUDED.sticky,
    concurrency = EXCLUDED.concurrency,
    rate_limits = EXCLUDED.rate_limits,
    desired_worker_labels = EXCLUDED.desired_worker_labels,
    slot_requests = EXCLUDED.slot_requests,
    batch = EXCLUDED.batch,
    wait_conditions = EXCLUDED.wait_conditions,
    revision = v2_task_config.revision + 1,
    updated_at = now()
RETURNING id;

-- name: TombstoneMissingSteps :exec
UPDATE
    v2_task_config
SET
    deleted_at = now()
WHERE
    parent_config_id = @parent_config_id::uuid
    AND deleted_at IS NULL
    AND NOT (step_readable_id = ANY(@step_readable_ids::text[]));

-- name: ListTaskConfigsForEventKey :many
SELECT
    c.*
FROM
    v2_task_config_event_trigger t
JOIN
    v2_task_config c ON c.id = t.config_id
WHERE
    t.tenant_id = @tenant_id::uuid
    AND t.namespace = @namespace::text
    AND t.event_key = @event_key::text
    AND c.deleted_at IS NULL;

-- name: ReplaceEventTriggers :exec
-- Makes the definition's trigger rows exactly (event_keys x config_id): rows of other versions and
-- dropped keys go, kept keys stay, new keys are added. Kept rows are not deleted and re-inserted
-- because the primary key is checked against rows deleted in the same statement.
WITH deleted AS (
    DELETE FROM
        v2_task_config_event_trigger t
    USING
        v2_task_config c
    WHERE
        t.config_id = c.id
        AND c.tenant_id = @tenant_id::uuid
        AND c.namespace = @namespace::text
        AND c.name = @name::text
        AND c.parent_config_id IS NULL
        AND NOT (t.config_id = @config_id::uuid AND t.event_key = ANY(@event_keys::text[]))
)
INSERT INTO v2_task_config_event_trigger (
    tenant_id,
    namespace,
    event_key,
    config_id
)
SELECT
    @tenant_id::uuid,
    @namespace::text,
    unnest(@event_keys::text[]),
    @config_id::uuid
ON CONFLICT DO NOTHING;

-- name: PauseTaskConfig :exec
-- Pause is state of the definition: every version row of the name and their step rows. Run under
-- LockTaskConfigName in the same transaction, so a registration cannot add rows it misses.
WITH roots AS (
    SELECT
        id
    FROM
        v2_task_config
    WHERE
        tenant_id = @tenant_id::uuid
        AND namespace = @namespace::text
        AND name = @name::text
        AND parent_config_id IS NULL
        AND deleted_at IS NULL
)
UPDATE
    v2_task_config
SET
    paused_at = now(),
    paused_cron_behavior = @paused_cron_behavior::v2_paused_queue_behavior,
    paused_scheduled_behavior = @paused_scheduled_behavior::v2_paused_queue_behavior,
    paused_queue_ttl = @paused_queue_ttl::interval
WHERE
    id IN (SELECT id FROM roots)
    OR parent_config_id IN (SELECT id FROM roots);

-- name: UnpauseTaskConfig :exec
-- Run under LockTaskConfigName in the same transaction, as PauseTaskConfig.
WITH roots AS (
    SELECT
        id
    FROM
        v2_task_config
    WHERE
        tenant_id = @tenant_id::uuid
        AND namespace = @namespace::text
        AND name = @name::text
        AND parent_config_id IS NULL
        AND deleted_at IS NULL
)
UPDATE
    v2_task_config
SET
    paused_at = NULL,
    paused_cron_behavior = NULL,
    paused_scheduled_behavior = NULL,
    paused_queue_ttl = NULL
WHERE
    id IN (SELECT id FROM roots)
    OR parent_config_id IN (SELECT id FROM roots);
