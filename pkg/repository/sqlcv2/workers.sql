-- name: InsertWorker :exec
INSERT INTO v2_worker (
    id,
    tenant_id,
    namespace,
    name,
    process_id,
    max_runs,
    is_active,
    last_heartbeat_at
) VALUES (
    @id::uuid,
    @tenant_id::uuid,
    @namespace::text,
    @name::text,
    @process_id::uuid,
    @max_runs::integer,
    false,
    now()
);

-- name: InsertWorkerAction :batchexec
INSERT INTO v2_worker_action (
    tenant_id,
    namespace,
    worker_id,
    action_id
) VALUES (
    @tenant_id::uuid,
    @namespace::text,
    @worker_id::uuid,
    @action_id::text
) ON CONFLICT DO NOTHING;

-- name: UpsertWorkerSlotConfig :batchexec
INSERT INTO v2_worker_slot_config (
    tenant_id,
    namespace,
    worker_id,
    slot_type,
    max_units
) VALUES (
    @tenant_id::uuid,
    @namespace::text,
    @worker_id::uuid,
    @slot_type::text,
    @max_units::integer
) ON CONFLICT (tenant_id, namespace, worker_id, slot_type) DO UPDATE SET
    max_units = EXCLUDED.max_units,
    updated_at = now();

-- name: GetWorker :one
SELECT
    id,
    tenant_id,
    namespace,
    name,
    process_id,
    durable_process_id,
    is_active
FROM
    v2_worker
WHERE
    id = @id::uuid
    AND tenant_id = @tenant_id::uuid;

-- name: SetWorkerListener :exec
UPDATE
    v2_worker
SET
    process_id = @process_id::uuid,
    is_active = true,
    last_heartbeat_at = now(),
    updated_at = now()
WHERE
    id = @id::uuid;

-- name: SetWorkerDurableListener :exec
UPDATE
    v2_worker
SET
    durable_process_id = @durable_process_id::uuid,
    updated_at = now()
WHERE
    id = @id::uuid;

-- name: SetWorkerInactive :exec
UPDATE
    v2_worker
SET
    is_active = false,
    updated_at = now()
WHERE
    id = @id::uuid
    AND process_id = @process_id::uuid;

-- name: HeartbeatWorker :exec
UPDATE
    v2_worker
SET
    last_heartbeat_at = now()
WHERE
    id = @id::uuid
    AND (last_heartbeat_at IS NULL OR last_heartbeat_at < now() - INTERVAL '30 seconds');

-- name: ListWorkerActions :many
SELECT
    worker_id,
    action_id
FROM
    v2_worker_action
WHERE
    tenant_id = @tenant_id::uuid
    AND namespace = @namespace::text
    AND worker_id = ANY(@worker_ids::uuid[]);

-- name: ListWorkerSlotConfigs :many
SELECT
    worker_id,
    slot_type,
    max_units
FROM
    v2_worker_slot_config
WHERE
    tenant_id = @tenant_id::uuid
    AND namespace = @namespace::text
    AND worker_id = ANY(@worker_ids::uuid[]);
