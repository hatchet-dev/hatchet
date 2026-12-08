-- name: LockDurableTask :batchexec
-- First statement of a batch that extends a durable task's log: locks its log row and fails the
-- batch unless the caller is the current invocation and extends the log at its end.
SELECT
    v2_lock_durable_task(@tenant_id::uuid, @task_id::uuid, @invocation_count::integer, @latest_node_id::bigint);

-- name: InsertDurableLogView :batchexec
-- Created with the durable task, right after its TASK_CREATED event.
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
    currval((@event_sequence::text)::regclass),
    ARRAY[int8range(@chunk_id::bigint, @chunk_id::bigint, '[]')]
);

-- name: UpdateDurableLogViewEntryCreated :batchexec
-- Projection of DURABLE_ENTRY_CREATED. LockDurableTask has checked the invocation and the node.
UPDATE
    v2_durable_log_view
SET
    latest_node_id = @node_id::bigint,
    last_event_id = GREATEST(last_event_id, currval((@event_sequence::text)::regclass)),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    task_id = @task_id::uuid;

-- name: UpdateDurableLogViewEntrySatisfied :batchone
-- Projection of DURABLE_ENTRY_SATISFIED; the returned order is the release order for the worker.
UPDATE
    v2_durable_log_view
SET
    latest_satisfied_order = latest_satisfied_order + 1,
    last_event_id = GREATEST(last_event_id, currval((@event_sequence::text)::regclass)),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    task_id = @task_id::uuid
RETURNING latest_satisfied_order, invocation_count;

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
