-- name: LockTask :batchexec
-- First statement of a batch that writes a lifecycle event of an existing task: locks the task's
-- active row and fails the batch when the task is not active or not in one of the statuses.
SELECT
    v2_lock_task(@tenant_id::uuid, @task_id::uuid, (sqlc.narg('statuses')::text[])::v2_run_status[], sqlc.narg('attempt')::integer);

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
    @schedule_timeout_at::timestamptz,
    sqlc.narg('triggering_event_id')::uuid,
    sqlc.narg('additional_metadata')::jsonb,
    currval((@event_sequence::text)::regclass),
    currval((@event_sequence::text)::regclass),
    ARRAY[int8range(@chunk_id::bigint, @chunk_id::bigint, '[]')]
);

-- name: AssignTaskGuarded :batchone
-- The scheduler's TASK_ASSIGNED as one statement: the task's row is locked first (the topic's ids are
-- handed out in commit order), then the event is appended and the row projected, and for a durable
-- task its invocation is started, all of it only while the task is still QUEUED on the attempt the
-- decision was made for. No row: the decision is stale and nothing is written; the scheduler learns
-- the task's real state from the log. bump is one for the first assignment of a task a scheduler
-- found QUEUED when it loaded its snapshot: an earlier assignment of it may have committed
-- asynchronously and been lost after its worker received it, and that worker's attempt number must
-- not be handed out again.
WITH locked AS (
    SELECT
        id
    FROM
        v2_active_runs
    WHERE
        id = @id::uuid
        AND tenant_id = @tenant_id::uuid
        AND status = 'QUEUED'
        AND retry_count + internal_retry_count = @attempt::integer
    FOR UPDATE
), e AS (
    INSERT INTO v2_stream_event (
        tenant_namespace_id,
        topic_id,
        kind,
        payload
    )
    SELECT
        @tenant_namespace_id::bigint,
        locked.id,
        @kind::smallint,
        @payload::bytea
    FROM
        locked
    RETURNING id, inserted_at
), invocation AS (
    UPDATE
        v2_durable_log_view d
    SET
        invocation_count = d.invocation_count + 1,
        last_event_id = e.id,
        chunk_ranges = v2_append_chunk(d.chunk_ranges, @chunk_id::bigint)
    FROM
        e
    WHERE
        d.task_id = @id::uuid
        AND @is_durable::boolean
)
UPDATE
    v2_active_runs t
SET
    status = 'ASSIGNED',
    worker_id = @worker_id::uuid,
    assigned_at = e.inserted_at,
    internal_retry_count = t.internal_retry_count + @bump::integer,
    last_event_id = e.id,
    chunk_ranges = v2_append_chunk(t.chunk_ranges, @chunk_id::bigint)
FROM
    e
WHERE
    t.id = @id::uuid
RETURNING e.id, e.inserted_at;

-- name: RequeueTaskGuarded :batchone
-- The scheduler's TASK_REQUEUED as one statement, written only while the task is still ASSIGNED on
-- the attempt it gives up on; otherwise nothing is written. The attempt number moves on, so a late
-- report from the abandoned attempt is refused by LockTask.
WITH locked AS (
    SELECT
        id
    FROM
        v2_active_runs
    WHERE
        id = @id::uuid
        AND tenant_id = @tenant_id::uuid
        AND status = 'ASSIGNED'
        AND retry_count + internal_retry_count = @attempt::integer
    FOR UPDATE
), e AS (
    INSERT INTO v2_stream_event (
        tenant_namespace_id,
        topic_id,
        kind,
        payload
    )
    SELECT
        @tenant_namespace_id::bigint,
        locked.id,
        @kind::smallint,
        @payload::bytea
    FROM
        locked
    RETURNING id, inserted_at
)
UPDATE
    v2_active_runs t
SET
    status = 'QUEUED',
    worker_id = NULL,
    assigned_at = NULL,
    internal_retry_count = t.internal_retry_count + 1,
    last_event_id = e.id,
    chunk_ranges = v2_append_chunk(t.chunk_ranges, @chunk_id::bigint)
FROM
    e
WHERE
    t.id = @id::uuid
RETURNING e.id, e.inserted_at;

-- name: MarkAssignmentLostGuarded :batchone
-- The scheduler's TASK_ASSIGNMENT_LOST as one statement, written only while the task is still
-- ASSIGNED on the attempt; otherwise nothing is written. The projection moves the pointer only.
WITH locked AS (
    SELECT
        id
    FROM
        v2_active_runs
    WHERE
        id = @id::uuid
        AND tenant_id = @tenant_id::uuid
        AND status = 'ASSIGNED'
        AND retry_count + internal_retry_count = @attempt::integer
    FOR UPDATE
), e AS (
    INSERT INTO v2_stream_event (
        tenant_namespace_id,
        topic_id,
        kind,
        payload
    )
    SELECT
        @tenant_namespace_id::bigint,
        locked.id,
        @kind::smallint,
        @payload::bytea
    FROM
        locked
    RETURNING id, inserted_at
)
UPDATE
    v2_active_runs t
SET
    last_event_id = e.id,
    chunk_ranges = v2_append_chunk(t.chunk_ranges, @chunk_id::bigint)
FROM
    e
WHERE
    t.id = @id::uuid
RETURNING e.id, e.inserted_at;

-- name: BuildDispatchMessage :batchone
-- What the scheduler pushes to the dispatcher for an assignment it has just written (TASK_ASSIGNED
-- is earlier in the same batch): the run row as the batch left it, the task's input when it is small
-- enough to ride along (the TASK_CREATED event, read by its key from the chunk that holds it) and, for
-- a durable task, its invocation and log position. The prototype's InsertAssignment as a read.
SELECT
    jsonb_strip_nulls(to_jsonb(t) - 'chunk_ranges') AS task,
    e.payload AS input,
    d.invocation_count,
    d.latest_node_id
FROM
    v2_active_runs t
LEFT JOIN
    v2_durable_log_view d ON d.task_id = t.id
LEFT JOIN
    v2_stream_event e ON e.tenant_namespace_id = @tenant_namespace_id::bigint
        AND e.topic_id = t.id
        AND e.id = t.created_event_id
        AND octet_length(e.payload) <= @max_inline_input::integer
WHERE
    t.id = @task_id::uuid;

-- name: UpdateActiveTaskStarted :batchexec
-- Projection of TASK_STARTED.
UPDATE
    v2_active_runs
SET
    status = 'RUNNING',
    started_at = now(),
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
    now(),
    sqlc.narg('error_message')::text,
    a.created_event_id,
    currval((@event_sequence::text)::regclass),
    currval((@event_sequence::text)::regclass),
    v2_append_chunk(a.chunk_ranges, @chunk_id::bigint)
FROM
    active a;

-- name: ListActiveRunsByNamespace :many
-- The scheduler's snapshot of a namespace: every live run, in creation order.
SELECT
    t.id,
    t.status,
    t.action_id,
    t.priority,
    t.worker_id,
    t.created_event_id,
    t.last_event_id,
    lower(t.chunk_ranges[1])::bigint AS created_chunk_id,
    (t.retry_count + t.internal_retry_count)::integer AS attempt,
    (v.kind = 'DURABLE_TASK')::boolean AS is_durable,
    d.invocation_count
FROM
    v2_active_runs t
JOIN
    v2_task_version v ON v.id = t.task_version_id
LEFT JOIN
    v2_durable_log_view d ON d.task_id = t.id
WHERE
    t.tenant_id = @tenant_id::uuid
    AND t.namespace = @namespace::text
ORDER BY
    t.id;

-- name: GetActiveTaskInfo :one
-- What the ingestion layer needs to route a worker's event for a task it did not assign itself.
SELECT
    t.namespace,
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
