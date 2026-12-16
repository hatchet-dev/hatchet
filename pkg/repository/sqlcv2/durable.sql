-- name: LockDurableTask :batchexec
-- First statement of a batch that extends a durable task's log: locks its log row and fails the
-- batch unless the caller is the current invocation and extends the log at its end.
SELECT
    v2_lock_durable_task(@tenant_id::uuid, @task_id::uuid, @invocation_count::integer, @latest_node_id::bigint);

-- name: LockDurableInvocation :batchexec
-- Like LockDurableTask, for a batch that completes an entry of the log rather than extending it:
-- the caller must be the current invocation, wherever the log ends.
SELECT
    v2_lock_durable_task(@tenant_id::uuid, @task_id::uuid, @invocation_count::integer, NULL::bigint);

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

-- name: ReopenDurableTask :batchexec
-- A replayed run's log row, right after its TASK_CREATED: the log goes on from where the run left
-- it, at its last invocation and node.
INSERT INTO v2_durable_task (
    task_id,
    tenant_id,
    tenant_namespace_id,
    last_event_id,
    chunk_ranges,
    invocation_count,
    latest_node_id
) VALUES (
    @task_id::uuid,
    @tenant_id::uuid,
    @tenant_namespace_id::bigint,
    currval((@event_sequence::text)::regclass),
    COALESCE((SELECT range_agg(int8range(c, c, '[]')) FROM unnest(@chunk_ids::bigint[]) AS c), '{}'::int8multirange),
    @invocation_count::integer,
    @latest_node_id::bigint
) ON CONFLICT (task_id) DO UPDATE SET
    last_event_id = EXCLUDED.last_event_id,
    chunk_ranges = EXCLUDED.chunk_ranges,
    invocation_count = EXCLUDED.invocation_count,
    latest_node_id = EXCLUDED.latest_node_id;

-- name: UpdateDurableTaskEntryCreated :batchexec
-- Projection of DURABLE_ENTRY_CREATED. LockDurableTask has checked the invocation and the node.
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
    w.sleep_until,
    w.registered_at,
    w.last_event_id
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
    w.sleep_until,
    w.registered_at,
    w.last_event_id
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
    sqlc.narg('sleep_until')::timestamptz,
    @registered_at::timestamptz,
    currval((@event_sequence::text)::regclass),
    int8multirange(int8range(@chunk_id::bigint, @chunk_id::bigint, '[]'))
);

-- name: SatisfyWaitGuarded :batchone
-- The scheduler's DURABLE_ENTRY_SATISFIED for a wait as one statement: the task's log row is locked
-- first, then the wait's conditions are deleted, and the event is appended and projected only if
-- they were still there. No row: the task is final or the wait was satisfied already, and nothing
-- is written.
WITH locked AS (
    SELECT
        task_id
    FROM
        v2_durable_task
    WHERE
        task_id = @task_id::uuid
        AND tenant_id = @tenant_id::uuid
    FOR UPDATE
), satisfied AS (
    DELETE FROM
        v2_wait_condition w
    USING
        locked
    WHERE
        w.task_id = locked.task_id
        AND w.durable_node_id = @node_id::bigint
    RETURNING w.task_id
), e AS (
    INSERT INTO v2_stream_event (
        tenant_namespace_id,
        topic_id,
        kind,
        payload
    )
    SELECT
        @tenant_namespace_id::bigint,
        @task_id::uuid,
        @kind::smallint,
        @payload::bytea
    WHERE
        EXISTS (SELECT 1 FROM satisfied)
    RETURNING id, inserted_at
)
UPDATE
    v2_durable_task d
SET
    latest_satisfied_order = d.latest_satisfied_order + 1,
    last_event_id = e.id,
    chunk_ranges = v2_append_chunk(d.chunk_ranges, @chunk_id::bigint)
FROM
    e
WHERE
    d.task_id = @task_id::uuid
RETURNING e.id, e.inserted_at;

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
