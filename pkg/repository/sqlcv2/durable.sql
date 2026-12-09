-- name: LockDurableTask :batchexec
-- First statement of a batch that extends a durable task's log: locks its log row and fails the
-- batch unless the caller is the current invocation and extends the log at its end.
SELECT
    v2_lock_durable_task(@tenant_id::uuid, @task_id::uuid, @invocation_count::integer, @latest_node_id::bigint);

-- name: LockDurableTaskRow :batchexec
-- Locks a durable task's log row ahead of an event on its topic, after v2_lock_task when the batch
-- locks the active row too: every writer of the topic takes this lock (the task's own lifecycle
-- events, a child's DURABLE_ENTRY_SATISFIED), so the topic's ids are handed out in commit order. No
-- row (not a durable task, or already final) locks nothing and the batch goes on.
SELECT
    task_id
FROM
    v2_durable_task
WHERE
    task_id = @task_id::uuid
    AND tenant_id = @tenant_id::uuid
FOR UPDATE;

-- name: InsertDurableTask :batchexec
-- Created with the durable task, right after its TASK_CREATED event.
INSERT INTO v2_durable_task (
    task_id,
    tenant_id,
    tenant_namespace_id,
    last_event_id,
    chunk_ranges
) VALUES (
    @task_id::uuid,
    @tenant_id::uuid,
    @tenant_namespace_id::bigint,
    currval((@event_sequence::text)::regclass),
    int8multirange(int8range(@chunk_id::bigint, @chunk_id::bigint, '[]'))
);

-- name: StartDurableInvocation :batchexec
-- Every assignment of a durable task is a new invocation; TASK_ASSIGNED carries the count.
UPDATE
    v2_durable_log_view
SET
    invocation_count = invocation_count + 1,
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    task_id = @task_id::uuid
    AND COALESCE(last_event_id, 0) < currval((@event_sequence::text)::regclass);

-- name: UpdateDurableLogViewEntryCreated :batchexec
-- Projection of DURABLE_ENTRY_CREATED. LockDurableTask has checked the invocation and the node.
UPDATE
    v2_durable_task
SET
    latest_node_id = @node_id::bigint,
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    task_id = @task_id::uuid
    AND COALESCE(last_event_id, 0) < currval((@event_sequence::text)::regclass);

-- name: UpdateDurableTaskEntrySatisfied :batchone
-- Projection of DURABLE_ENTRY_SATISFIED; the returned order is the release order for the worker.
UPDATE
    v2_durable_task
SET
    latest_satisfied_order = latest_satisfied_order + 1,
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    task_id = @task_id::uuid
    AND COALESCE(last_event_id, 0) < currval((@event_sequence::text)::regclass)
RETURNING latest_satisfied_order, invocation_count;

-- name: DeleteDurableTask :batchexec
DELETE FROM
    v2_durable_task
WHERE
    task_id = @task_id::uuid;

-- name: InsertWaitCondition :batchexec
-- Created by the batch that appends the event registering the wait (DURABLE_ENTRY_CREATED on the
-- waiting task's topic); the pointer is that event. The row is never updated.
INSERT INTO v2_wait_condition (
    tenant_id,
    tenant_namespace_id,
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
    @tenant_namespace_id::bigint,
    @task_id::uuid,
    @durable_node_id::bigint,
    'TASK_COMPLETION',
    @or_group_id::uuid,
    @readable_data_key::text,
    @wait_for_task_id::uuid,
    currval((@event_sequence::text)::regclass),
    int8multirange(int8range(@chunk_id::bigint, @chunk_id::bigint, '[]'))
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

-- name: ListWaitConditionsByNamespace :many
-- The scheduler's snapshot of a namespace: who waits on which task.
SELECT
    task_id,
    durable_node_id,
    kind,
    wait_for_task_id
FROM
    v2_wait_condition
WHERE
    tenant_id = @tenant_id::uuid
    AND namespace = @namespace::text
ORDER BY
    id;

-- name: GetDurableInvocation :batchone
-- The current invocation of a durable task, for delivering an entry satisfied by another process.
SELECT
    invocation_count,
    latest_satisfied_order
FROM
    v2_durable_task
WHERE
    task_id = @task_id::uuid;
