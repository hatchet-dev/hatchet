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
    paused_queue_ttl,
    requires_auth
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
    sqlc.narg('paused_queue_ttl')::interval,
    @requires_auth::boolean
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
    requires_auth = @requires_auth::boolean,
    updated_at = now()
WHERE
    id = @id::uuid
RETURNING *;
