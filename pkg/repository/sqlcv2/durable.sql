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

-- name: ReopenDurableTask :batchexec
-- A replayed run's log row, right after its TASK_CREATED: the log goes on from where the run left
-- it, at its last invocation and node, and its satisfied order goes on from the number of
-- DURABLE_ENTRY_SATISFIED events on the topic (the kept entries a replay appends again included), so
-- the next satisfaction is not delivered under an order the topic has already used.
INSERT INTO v2_durable_task (
    task_id,
    tenant_id,
    tenant_namespace_id,
    last_event_id,
    chunk_ranges,
    invocation_count,
    latest_node_id,
    latest_satisfied_order
) VALUES (
    @task_id::uuid,
    @tenant_id::uuid,
    @tenant_namespace_id::bigint,
    currval((@event_sequence::text)::regclass),
    COALESCE((SELECT range_agg(int8range(c, c, '[]')) FROM unnest(@chunk_ids::bigint[]) AS c), '{}'::int8multirange),
    @invocation_count::integer,
    @latest_node_id::bigint,
    @latest_satisfied_order::bigint
) ON CONFLICT (task_id) DO UPDATE SET
    last_event_id = EXCLUDED.last_event_id,
    chunk_ranges = EXCLUDED.chunk_ranges,
    invocation_count = EXCLUDED.invocation_count,
    latest_node_id = EXCLUDED.latest_node_id,
    latest_satisfied_order = EXCLUDED.latest_satisfied_order;

-- name: UpdateDurableTaskEntryCreated :batchexec
-- Projection of DURABLE_ENTRY_CREATED.
UPDATE
    v2_durable_task
SET
    latest_node_id = @node_id::bigint,
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    task_id = @task_id::uuid
    AND last_event_id < currval((@event_sequence::text)::regclass);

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
    AND last_event_id < currval((@event_sequence::text)::regclass)
RETURNING latest_satisfied_order, invocation_count, chunk_ranges;

-- name: UpdateDurableTaskPointer :batchexec
-- The pointer of an event on the task's topic that projects nothing else onto the row (a memo's
-- DURABLE_ENTRY_SATISFIED, which takes no place in the satisfied order), so that chunk_ranges
-- names every chunk the log's entries are in.
UPDATE
    v2_durable_task
SET
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    task_id = @task_id::uuid
    AND last_event_id < currval((@event_sequence::text)::regclass);

-- name: GetDurableTaskChunks :one
-- The chunks a live durable task's log entries were written to: what a replaying invocation reads
-- (ReadDurableLog), tighter than the run's row, which does not track them.
SELECT
    chunk_ranges
FROM
    v2_durable_task
WHERE
    task_id = @task_id::uuid;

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
-- The scheduler's snapshot of a namespace: who waits on which task, and every condition of the waits
-- it holds in memory: those with an event condition, or a sleep due before load_until. A wait whose
-- sleeps are all later is loaded when the scheduler's horizon reaches it (ListWaitsDue).
WITH held AS (
    SELECT DISTINCT
        task_id,
        durable_node_id
    FROM
        v2_wait_condition
    WHERE
        tenant_id = @tenant_id::uuid
        AND tenant_namespace_id = @tenant_namespace_id::bigint
        AND (kind = 'USER_EVENT' OR (kind = 'SLEEP' AND sleep_until < @load_until::timestamptz))
)
SELECT
    w.task_id,
    w.durable_node_id,
    w.kind,
    w.wait_for_task_id,
    COALESCE(EXISTS (SELECT 1 FROM v2_dag_version d WHERE d.task_version_id = v.id), false)::boolean AS waiter_is_dag,
    w.action,
    w.or_group_id,
    w.readable_data_key,
    w.expression,
    w.event_key,
    w.event_scope,
    w.matched_chunk_id,
    w.matched_topic_id,
    w.matched_event_id,
    w.sleep_until,
    w.registered_at,
    w.last_event_id,
    lower(w.chunk_ranges)::bigint AS chunk_id
FROM
    v2_wait_condition w
LEFT JOIN
    v2_active_runs t ON t.id = w.task_id
LEFT JOIN
    v2_task_version v ON v.id = t.task_version_id
LEFT JOIN
    held h ON h.task_id = w.task_id AND h.durable_node_id = w.durable_node_id
WHERE
    w.tenant_id = @tenant_id::uuid
    AND w.tenant_namespace_id = @tenant_namespace_id::bigint
    AND (w.kind = 'TASK_COMPLETION' OR h.task_id IS NOT NULL)
ORDER BY
    w.id;

-- name: ListWaitsDue :many
-- Every condition of the waits with a sleep due in [due_from, due_until): what a scheduler's horizon moving
-- on brings into memory. Waits with an event condition are in memory already.
WITH due AS (
    SELECT DISTINCT
        task_id,
        durable_node_id
    FROM
        v2_wait_condition
    WHERE
        tenant_id = @tenant_id::uuid
        AND tenant_namespace_id = @tenant_namespace_id::bigint
        AND kind = 'SLEEP'
        AND sleep_until >= @due_from::timestamptz
        AND sleep_until < @due_until::timestamptz
)
SELECT
    w.task_id,
    w.durable_node_id,
    w.kind,
    w.wait_for_task_id,
    COALESCE(EXISTS (SELECT 1 FROM v2_dag_version d WHERE d.task_version_id = v.id), false)::boolean AS waiter_is_dag,
    w.action,
    w.or_group_id,
    w.readable_data_key,
    w.expression,
    w.event_key,
    w.event_scope,
    w.matched_chunk_id,
    w.matched_topic_id,
    w.matched_event_id,
    w.sleep_until,
    w.registered_at,
    w.last_event_id,
    lower(w.chunk_ranges)::bigint AS chunk_id
FROM
    v2_wait_condition w
JOIN
    due d ON d.task_id = w.task_id AND d.durable_node_id = w.durable_node_id
LEFT JOIN
    v2_active_runs t ON t.id = w.task_id
LEFT JOIN
    v2_task_version v ON v.id = t.task_version_id
ORDER BY
    w.id;

-- name: InsertWaitConditionOf :batchexec
-- A condition of a durable task's wait (SLEEP or USER_EVENT), created by the batch that appends the
-- DURABLE_ENTRY_CREATED registering it; the pointer is that event.
INSERT INTO v2_wait_condition (
    tenant_id,
    tenant_namespace_id,
    task_id,
    durable_node_id,
    kind,
    action,
    or_group_id,
    readable_data_key,
    expression,
    event_key,
    event_scope,
    matched_chunk_id,
    matched_topic_id,
    matched_event_id,
    sleep_until,
    registered_at,
    last_event_id,
    chunk_ranges
) VALUES (
    @tenant_id::uuid,
    @tenant_namespace_id::bigint,
    @task_id::uuid,
    @durable_node_id::bigint,
    @kind::v2_wait_kind,
    @action::v2_wait_action,
    @or_group_id::uuid,
    @readable_data_key::text,
    sqlc.narg('expression')::text,
    sqlc.narg('event_key')::text,
    sqlc.narg('event_scope')::text,
    sqlc.narg('matched_chunk_id')::bigint,
    sqlc.narg('matched_topic_id')::uuid,
    sqlc.narg('matched_event_id')::bigint,
    sqlc.narg('sleep_until')::timestamptz,
    @registered_at::timestamptz,
    currval((@event_sequence::text)::regclass),
    int8multirange(int8range(@chunk_id::bigint, @chunk_id::bigint, '[]'))
);

-- name: GetDurableInvocation :batchone
-- The current invocation of a durable task, for delivering an entry satisfied by another process.
SELECT
    invocation_count,
    latest_satisfied_order
FROM
    v2_durable_task
WHERE
    task_id = @task_id::uuid;

-- name: ListEventKeysWithExpressionWaits :many
-- The keys among event_keys that a wait has a condition with an expression on: an event of one of
-- them carries its payload to the scheduler, which evaluates the expression over it.
SELECT DISTINCT
    event_key::text AS event_key
FROM
    v2_wait_condition
WHERE
    tenant_id = @tenant_id::uuid
    AND tenant_namespace_id = @tenant_namespace_id::bigint
    AND kind = 'USER_EVENT'
    AND event_key = ANY(@event_keys::text[])
    AND expression IS NOT NULL;

-- name: ListLookbackEvents :many
-- The events of a namespace on a key since an instant (as a UUIDv7 bound), newest first: what a
-- durable wait's lookback can be satisfied by.
SELECT
    id,
    chunk_id,
    last_event_id,
    scope
FROM
    v2_olap_event
WHERE
    tenant_namespace_id = @tenant_namespace_id::bigint
    AND key = @key::text
    AND id >= @since_id::uuid
    AND (sqlc.narg('scope')::text IS NULL OR scope = sqlc.narg('scope')::text)
ORDER BY
    id DESC
LIMIT @lim::int;

-- name: CountWaitConditionsForTask :one
-- The conditions a durable task still waits on, children included: none, and nothing will move its
-- log on.
SELECT
    COUNT(*)::bigint
FROM
    v2_wait_condition
WHERE
    task_id = @task_id::uuid;
