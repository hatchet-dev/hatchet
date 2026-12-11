-- name: LockActiveRun :batchone
-- Locks a task's active row for a command's transaction and reads what the command decides on. No
-- row: the task is final, or not the tenant's.
SELECT
    (retry_count + internal_retry_count)::integer AS attempt
FROM
    v2_active_runs
WHERE
    id = @task_id::uuid
    AND tenant_id = @tenant_id::uuid
FOR UPDATE;

-- name: InsertActiveTask :batchexec
-- Projection of TASK_CREATED. Runs right after the InsertEvent for the same topic in the same batch.
INSERT INTO v2_active_runs (
    id,
    tenant_id,
    namespace,
    task_version_id,
    status,
    root_task_id,
    parent_task_id,
    child_index,
    child_key,
    display_name,
    action_id,
    queue,
    priority,
    sticky,
    desired_worker_id,
    desired_worker_labels,
    schedule_timeout_at,
    triggering_event_id,
    additional_metadata,
    created_event_id,
    last_event_id,
    chunk_ranges
) VALUES (
    @id::uuid,
    @tenant_id::uuid,
    @namespace::text,
    @task_version_id::uuid,
    'QUEUED',
    @root_task_id::uuid,
    sqlc.narg('parent_task_id')::uuid,
    sqlc.narg('child_index')::integer,
    sqlc.narg('child_key')::text,
    @display_name::text,
    @action_id::text,
    @queue::text,
    @priority::integer,
    @sticky::v2_sticky_strategy,
    sqlc.narg('desired_worker_id')::uuid,
    sqlc.narg('desired_worker_labels')::jsonb,
    @schedule_timeout_at::timestamptz,
    sqlc.narg('triggering_event_id')::uuid,
    sqlc.narg('additional_metadata')::jsonb,
    currval((@event_sequence::text)::regclass),
    currval((@event_sequence::text)::regclass),
    ARRAY[int8range(@chunk_id::bigint, @chunk_id::bigint, '[]')]
);

-- name: UpdateActiveTaskStarted :batchexec
-- Projection of TASK_STARTED.
UPDATE
    v2_active_runs
SET
    status = 'RUNNING',
    started_at = @started_at::timestamptz,
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    id = @id::uuid
    AND COALESCE(last_event_id, 0) < currval((@event_sequence::text)::regclass);

-- name: FinalizeTask :batchexec
-- Projection of the final lifecycle event: the active row moves to the finalized view.
WITH active AS (
    DELETE FROM
        v2_active_runs t
    WHERE
        t.id = @id::uuid
        AND COALESCE(t.last_event_id, 0) < currval((@event_sequence::text)::regclass)
    RETURNING t.*
)
INSERT INTO v2_finalized_runs (
    id,
    tenant_id,
    namespace,
    task_version_id,
    status,
    root_task_id,
    parent_task_id,
    child_index,
    child_key,
    display_name,
    retry_count,
    worker_id,
    started_at,
    finalized_at,
    error_message,
    created_event_id,
    finalized_event_id,
    last_event_id,
    chunk_ranges
)
SELECT
    a.id,
    a.tenant_id,
    a.namespace,
    a.task_version_id,
    @status::v2_run_final_status,
    a.root_task_id,
    a.parent_task_id,
    a.child_index,
    a.child_key,
    a.display_name,
    a.retry_count,
    a.worker_id,
    COALESCE(a.started_at, sqlc.narg('started_at')::timestamptz),
    @finalized_at::timestamptz,
    sqlc.narg('error_message')::text,
    a.created_event_id,
    currval((@event_sequence::text)::regclass),
    currval((@event_sequence::text)::regclass),
    v2_append_chunk(a.chunk_ranges, @chunk_id::bigint)
FROM
    active a;

-- name: GetActiveTaskInfo :one
-- What the ingestion layer needs to route a worker's event for a task it did not assign itself, and
-- what a child spawned through the trigger RPCs takes from its parent (its run, its metadata, the
-- durable log).
SELECT
    t.namespace,
    t.root_task_id,
    t.additional_metadata,
    (t.retry_count + t.internal_retry_count)::integer AS attempt,
    (v.kind = 'DURABLE_TASK')::boolean AS is_durable,
    v.name AS version_name,
    d.invocation_count,
    d.latest_node_id
FROM
    v2_active_runs t
JOIN
    v2_task_version v ON v.id = t.task_version_id
LEFT JOIN
    v2_durable_log_view d ON d.task_id = t.id
WHERE
    t.id = @id::uuid
    AND t.tenant_id = @tenant_id::uuid;

-- name: GetTaskWaiter :one
-- The durable log entry waiting on a task, if any: read when a task is finalized by a process that
-- did not assign it and so does not hold this in memory.
SELECT
    task_id,
    durable_node_id
FROM
    v2_wait_condition
WHERE
    wait_for_task_id = @wait_for_task_id::uuid
    AND tenant_id = @tenant_id::uuid
    AND kind = 'TASK_COMPLETION'
LIMIT 1;

-- name: GetChildTask :one
-- The child a parent already spawned under a spawn key: the child's key, or its index in decimal
-- when the spawn named no key, exactly v1's identity (pkg/repository/ids.go, childSpawnKey); a spawn
-- that named no index reserved no identity. The trigger RPCs return it instead of creating a second
-- child. Live or finalized: a parent that runs again re-spawns children that have long finished.
-- The finalized view is read from id_from on, a UUIDv7 an hour before the parent's, which prunes the
-- earlier day partitions and tolerates clock skew between the engines that minted the two ids; it
-- has no index on the parent, which a tenant with many finalized runs a day will feel.
SELECT
    id
FROM
    v2_active_runs
WHERE
    tenant_id = @tenant_id::uuid
    AND parent_task_id = @parent_task_id::uuid
    AND child_index IS NOT NULL
    AND COALESCE(child_key, child_index::text) = @spawn_key::text
UNION ALL
SELECT
    id
FROM
    v2_finalized_runs
WHERE
    tenant_id = @tenant_id::uuid
    AND id >= @id_from::uuid
    AND parent_task_id = @parent_task_id::uuid
    AND child_index IS NOT NULL
    AND COALESCE(child_key, child_index::text) = @spawn_key::text
LIMIT 1;
