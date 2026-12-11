-- name: LockDurableLog :batchone
-- Locks a durable task's log row for a command's transaction and reads what the command decides on.
-- Every writer of the task's topic takes this lock (the task's own lifecycle events, after its active
-- row; a child's DURABLE_ENTRY_SATISFIED), and takes it before its first event id, so the topic's ids
-- are handed out in commit order. No row: not a durable task, or already final.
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
-- Projection of DURABLE_ENTRY_CREATED.
UPDATE
    v2_durable_log_view
SET
    latest_node_id = @node_id::bigint,
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    task_id = @task_id::uuid
    AND COALESCE(last_event_id, 0) < currval((@event_sequence::text)::regclass);

-- name: UpdateDurableLogViewEntrySatisfied :batchexec
-- Projection of DURABLE_ENTRY_SATISFIED; the new latest_satisfied_order is the release order for the
-- worker.
UPDATE
    v2_durable_log_view
SET
    latest_satisfied_order = latest_satisfied_order + 1,
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    task_id = @task_id::uuid
    AND COALESCE(last_event_id, 0) < currval((@event_sequence::text)::regclass);

-- name: DeleteDurableLogView :batchexec
DELETE FROM
    v2_durable_log_view
WHERE
    task_id = @task_id::uuid;

-- name: InsertWaitCondition :batchexec
-- Created by the batch that appends the event registering the wait (DURABLE_ENTRY_CREATED on the
-- waiting task's topic); the pointer is that event. The row is never updated.
INSERT INTO v2_wait_condition (
    tenant_id,
    namespace,
    task_id,
    durable_node_id,
    kind,
    or_group_id,
    readable_data_key,
    wait_for_task_id,
    last_event_id,
    chunk_ranges
) VALUES (
    @tenant_id::uuid,
    @namespace::text,
    @task_id::uuid,
    @durable_node_id::bigint,
    'TASK_COMPLETION',
    @or_group_id::uuid,
    @readable_data_key::text,
    @wait_for_task_id::uuid,
    currval((@event_sequence::text)::regclass),
    ARRAY[int8range(@chunk_id::bigint, @chunk_id::bigint, '[]')]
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
