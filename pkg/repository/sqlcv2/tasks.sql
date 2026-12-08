-- name: LockTask :batchexec
-- First statement of a batch that writes a lifecycle event of an existing task: locks the task's
-- active row and fails the batch when the task is not active or not in one of the statuses.
SELECT
    v2_lock_task(@tenant_id::uuid, @task_id::uuid, (sqlc.narg('statuses')::text[])::v2_task_status[], sqlc.narg('attempt')::integer);

-- name: InsertActiveTask :batchexec
-- Projection of TASK_CREATED. Runs right after the InsertEvent for the same topic in the same batch.
INSERT INTO v2_active_tasks_view (
    id,
    tenant_id,
    namespace,
    config_id,
    status,
    root_task_id,
    parent_task_id,
    child_index,
    child_key,
    display_name,
    action_id,
    queue,
    priority,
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
    @config_id::uuid,
    'QUEUED',
    @root_task_id::uuid,
    sqlc.narg('parent_task_id')::uuid,
    sqlc.narg('child_index')::integer,
    sqlc.narg('child_key')::text,
    @display_name::text,
    @action_id::text,
    @queue::text,
    @priority::integer,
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
    v2_active_tasks_view
SET
    status = 'RUNNING',
    started_at = now(),
    last_event_id = GREATEST(last_event_id, currval((@event_sequence::text)::regclass)),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    id = @id::uuid;

-- name: FinalizeTask :batchexec
-- Projection of the final lifecycle event: the active row moves to the finalized view.
WITH active AS (
    DELETE FROM
        v2_active_tasks_view t
    WHERE
        t.id = @id::uuid
    RETURNING t.*
)
INSERT INTO v2_finalized_tasks_view (
    id,
    tenant_id,
    namespace,
    config_id,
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
    additional_metadata,
    last_event_id,
    chunk_ranges
)
SELECT
    a.id,
    a.tenant_id,
    a.namespace,
    a.config_id,
    @status::v2_task_final_status,
    a.root_task_id,
    a.parent_task_id,
    a.child_index,
    a.child_key,
    a.display_name,
    a.retry_count,
    a.worker_id,
    COALESCE(a.started_at, sqlc.narg('started_at')::timestamptz),
    now(),
    sqlc.narg('error_message')::text,
    a.created_event_id,
    currval((@event_sequence::text)::regclass),
    a.additional_metadata,
    currval((@event_sequence::text)::regclass),
    v2_append_chunk(a.chunk_ranges, @chunk_id::bigint)
FROM
    active a;

-- name: GetActiveTaskInfo :one
-- What the ingestion layer needs to route a worker's event for a task it did not assign itself.
SELECT
    t.namespace,
    (c.kind = 'DURABLE_TASK')::boolean AS is_durable,
    c.name AS config_name,
    d.invocation_count,
    d.latest_node_id
FROM
    v2_active_tasks_view t
JOIN
    v2_task_config c ON c.id = t.config_id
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
