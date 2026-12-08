-- name: LockDurableLog :batchone
-- Locks a durable task's log row, right after its active row, before an entry of its log is
-- created or satisfied.
SELECT
    invocation_count,
    latest_node_id,
    latest_satisfied_order
FROM
    v2_durable_log_view
WHERE
    task_id = @task_id::uuid
    AND tenant_id = @tenant_id::uuid
FOR UPDATE;

-- name: InsertDurableLogView :batchexec
-- Projection of a durable task's TASK_CREATED.
INSERT INTO v2_durable_log_view (
    task_id,
    tenant_id,
    namespace,
    last_event_id,
    chunk_ranges
) VALUES (
    @task_id::uuid,
    @tenant_id::uuid,
    @namespace::text,
    @event_id::bigint,
    ARRAY[int8range(@chunk_id::bigint, @chunk_id::bigint, '[]')]
);

-- name: UpdateDurableLogViewEntryCreated :batchexec
-- Projection of DURABLE_ENTRY_CREATED.
UPDATE
    v2_durable_log_view
SET
    latest_node_id = @node_id::bigint,
    invocation_count = @invocation_count::integer,
    last_event_id = @event_id::bigint,
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    task_id = @task_id::uuid;

-- name: UpdateDurableLogViewEntrySatisfied :batchexec
-- Projection of DURABLE_ENTRY_SATISFIED.
UPDATE
    v2_durable_log_view
SET
    latest_satisfied_order = @satisfied_order::bigint,
    last_event_id = @event_id::bigint,
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    task_id = @task_id::uuid;

-- name: DeleteDurableLogView :batchexec
DELETE FROM
    v2_durable_log_view
WHERE
    task_id = @task_id::uuid;

-- name: InsertWaitCondition :batchexec
INSERT INTO v2_wait_condition (
    tenant_id,
    namespace,
    task_id,
    durable_node_id,
    kind,
    or_group_id,
    readable_data_key,
    wait_for_task_id
) VALUES (
    @tenant_id::uuid,
    @namespace::text,
    @task_id::uuid,
    @durable_node_id::bigint,
    'TASK_COMPLETION',
    @or_group_id::uuid,
    @readable_data_key::text,
    @wait_for_task_id::uuid
);

-- name: DeleteWaitCondition :batchexec
DELETE FROM
    v2_wait_condition
WHERE
    task_id = @task_id::uuid
    AND durable_node_id = @durable_node_id::bigint
    AND wait_for_task_id = @wait_for_task_id::uuid;

-- name: DeleteWaitConditionsForTask :batchexec
DELETE FROM
    v2_wait_condition
WHERE
    task_id = @task_id::uuid;

-- name: GetDurableInvocation :batchone
-- The current invocation of a durable task, for delivering an entry satisfied by another process.
SELECT
    invocation_count,
    latest_satisfied_order
FROM
    v2_durable_log_view
WHERE
    task_id = @task_id::uuid;
