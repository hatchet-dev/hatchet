-- name: LockTask :batchexec
-- First statement of a batch that writes a lifecycle event of an existing task: locks the task's
-- active row and fails the batch when the task is not active or not in one of the statuses.
SELECT
    v2_lock_task(@tenant_id::uuid, @task_id::uuid, (sqlc.narg('statuses')::text[])::v2_run_active_status[], sqlc.narg('attempt')::integer);

-- name: InsertActiveTask :batchexec
-- Projection of TASK_CREATED. Runs right after the InsertEvent for the same topic in the same batch.
INSERT INTO v2_active_runs (
    id,
    tenant_id,
    tenant_namespace_id,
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
    concurrency_keys,
    concurrency_max_runs,
    rate_limit_keys,
    rate_limit_units,
    schedule_timeout_at,
    triggering_event_id,
    additional_metadata,
    idempotency_key,
    retry_count,
    created_event_id,
    last_event_id,
    chunk_ranges
) VALUES (
    @id::uuid,
    @tenant_id::uuid,
    @tenant_namespace_id::bigint,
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
    sqlc.narg('concurrency_keys')::text[],
    sqlc.narg('concurrency_max_runs')::integer[],
    sqlc.narg('rate_limit_keys')::text[],
    sqlc.narg('rate_limit_units')::integer[],
    @schedule_timeout_at::timestamptz,
    sqlc.narg('triggering_event_id')::uuid,
    sqlc.narg('additional_metadata')::jsonb,
    sqlc.narg('idempotency_key')::text,
    @retry_count::integer,
    currval((@event_sequence::text)::regclass),
    currval((@event_sequence::text)::regclass),
    int8multirange(int8range(@chunk_id::bigint, @chunk_id::bigint, '[]'))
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
        v2_durable_task d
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
    timeout_at = sqlc.narg('timeout_at')::timestamptz,
    internal_retry_count = t.internal_retry_count + @bump::integer,
    last_event_id = e.id,
    chunk_ranges = v2_append_chunk(t.chunk_ranges, @chunk_id::bigint)
FROM
    e
WHERE
    t.id = @id::uuid
RETURNING e.id, e.inserted_at;

-- name: RequeueTaskGuarded :batchone
-- The scheduler's TASK_REQUEUED as one statement, written only while the task is still in one of
-- the statuses on the attempt it gives up on; otherwise nothing is written. The attempt number
-- moves on, so a late report from the abandoned attempt is refused by LockTask.
WITH locked AS (
    SELECT
        id
    FROM
        v2_active_runs
    WHERE
        id = @id::uuid
        AND tenant_id = @tenant_id::uuid
        AND status::text = ANY(@statuses::text[])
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
    v2_durable_task d ON d.task_id = t.id
LEFT JOIN
    v2_stream_event e ON e.tenant_namespace_id = @tenant_namespace_id::bigint
        AND e.topic_id = t.id
        AND e.id = t.created_event_id
        AND octet_length(e.payload) <= @max_inline_input::integer
WHERE
    t.id = @task_id::uuid;

-- name: BuildDispatchMessageWithoutInput :batchone
-- BuildDispatchMessage for a task whose TASK_CREATED chunk has lost its Postgres copy (06-offload.md):
-- the row and the durable position only, no chunk table in the batch. The dispatcher reads the
-- input from the log as it does for a large one, which falls back to the object store.
SELECT
    jsonb_strip_nulls(to_jsonb(t) - 'chunk_ranges') AS task,
    d.invocation_count,
    d.latest_node_id
FROM
    v2_active_runs t
LEFT JOIN
    v2_durable_log_view d ON d.task_id = t.id
WHERE
    t.id = @task_id::uuid;

-- name: UpdateActiveTaskStarted :batchexec
-- Projection of TASK_STARTED, right after InsertEventWhileAssigned in the same batch: it applies
-- exactly when that insert did, to the row that is still ASSIGNED. started_at is the time in the
-- event's header. The CASE keeps currval from being evaluated when nothing was inserted: the
-- session may not have taken an id from the sequence yet.
UPDATE
    v2_active_runs
SET
    status = 'RUNNING',
    started_at = @started_at::timestamptz,
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    id = @id::uuid
    AND CASE
        WHEN status = 'ASSIGNED' THEN last_event_id < currval((@event_sequence::text)::regclass)
        ELSE false
    END;

-- name: UpdateActiveDAGRunStarted :batchexec
-- Projection of a DAG run's TASK_STARTED, which the scheduler appends (plainly, after LockTask on
-- the run) when it creates the run's first steps: a DAG run is held by no worker and is QUEUED
-- until then, so the worker's ASSIGNED guard above does not apply to it.
UPDATE
    v2_active_runs
SET
    status = 'RUNNING',
    started_at = @started_at::timestamptz,
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    id = @id::uuid
    AND status = 'QUEUED'
    AND COALESCE(last_event_id, 0) < currval((@event_sequence::text)::regclass);

-- name: UpdateActiveTaskTimeoutRefreshed :batchone
-- Projection of TASK_TIMEOUT_REFRESHED: the attempt's deadline moves by the increment. Runs after
-- LockTask, which holds the task to the attempt.
UPDATE
    v2_active_runs
SET
    timeout_at = timeout_at + make_interval(secs => @increment_seconds::float8),
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    id = @id::uuid
    AND timeout_at IS NOT NULL
RETURNING timeout_at;

-- name: GetTaskRetryState :one
-- What a failed attempt's retry is decided from: the retries the task has had, and its version.
SELECT
    retry_count,
    task_version_id
FROM
    v2_active_runs
WHERE
    id = @id::uuid
    AND tenant_id = @tenant_id::uuid;

-- name: UpdateActiveTaskRetried :batchexec
-- Projection of a retry's TASK_REQUEUED: the task is queued again on its next attempt, held back
-- until retry_after when it has one.
UPDATE
    v2_active_runs
SET
    status = 'QUEUED',
    worker_id = NULL,
    assigned_at = NULL,
    started_at = NULL,
    retry_count = retry_count + 1,
    retry_after = sqlc.narg('retry_after')::timestamptz,
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    id = @id::uuid
    AND last_event_id < currval((@event_sequence::text)::regclass);

-- name: FinalizeTask :batchexec
-- Projection of the final lifecycle event: the active row moves to the finalized view.
WITH active AS (
    DELETE FROM
        v2_active_runs t
    WHERE
        t.id = @id::uuid
        AND t.last_event_id < currval((@event_sequence::text)::regclass)
    RETURNING t.*
)
INSERT INTO v2_finalized_runs (
    id,
    tenant_id,
    tenant_namespace_id,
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
    triggering_event_id,
    additional_metadata,
    last_event_id,
    chunk_ranges
)
SELECT
    a.id,
    a.tenant_id,
    a.tenant_namespace_id,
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
    a.triggering_event_id,
    a.additional_metadata,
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
    lower(t.chunk_ranges)::bigint AS created_chunk_id,
    (t.retry_count + t.internal_retry_count)::integer AS attempt,
    t.internal_retry_count,
    v.max_reassignments,
    v.is_durable,
    d.invocation_count,
    t.rate_limit_keys,
    t.rate_limit_units,
    t.retry_after,
    t.timeout_at,
    v.execution_timeout,
    t.sticky,
    t.desired_worker_id,
    t.desired_worker_labels
FROM
    v2_active_runs t
JOIN
    v2_task_version v ON v.id = t.task_version_id
LEFT JOIN
    v2_durable_task d ON d.task_id = t.id
WHERE
    t.tenant_id = @tenant_id::uuid
    AND t.tenant_namespace_id = @tenant_namespace_id::bigint
ORDER BY
    t.id;

-- name: ListActiveRunConcurrency :many
-- The concurrency keys of the namespace's live runs, one row per position, with the strategy each
-- is a group of. The shared strategies are keyed by the namespace's name, which the caller has.
WITH keys AS (
    SELECT
        t.id,
        t.tenant_id,
        t.task_version_id,
        unnest(t.concurrency_keys) AS key,
        unnest(t.concurrency_max_runs) AS max_runs,
        generate_subscripts(t.concurrency_keys, 1) - 1 AS position
    FROM
        v2_active_runs t
    WHERE
        t.tenant_id = @tenant_id::uuid
        AND t.tenant_namespace_id = @tenant_namespace_id::bigint
        AND t.concurrency_keys IS NOT NULL
)
SELECT
    k.id AS task_id,
    k.task_version_id,
    k.position::smallint AS position,
    k.key::text AS key,
    COALESCE(k.max_runs, 0)::integer AS max_runs,
    c.shared_strategy_name,
    (CASE WHEN c.shared_strategy_name IS NULL THEN c.strategy ELSE s.strategy END)::v2_concurrency_limit_strategy AS strategy
FROM
    keys k
JOIN
    v2_task_version_concurrency c ON c.task_version_id = k.task_version_id AND c.position = k.position
LEFT JOIN
    v2_concurrency_strategy s ON s.tenant_id = k.tenant_id AND s.namespace = @namespace::text AND s.name = c.shared_strategy_name
WHERE
    c.shared_strategy_name IS NULL OR s.name IS NOT NULL
ORDER BY
    k.id,
    k.position;

-- name: GetActiveTaskInfo :one
-- What the ingestion layer needs to route a worker's event for a task it did not assign itself, and
-- what a child spawned through the trigger RPCs takes from its parent (its run, its metadata, the
-- durable log). The row carries the namespace's surrogate; the name comes from v2_tenant_namespace.
SELECT
    ns.namespace,
    t.root_task_id,
    t.additional_metadata,
    (t.retry_count + t.internal_retry_count)::integer AS attempt,
    v.is_durable,
    EXISTS (SELECT 1 FROM v2_dag_version d WHERE d.task_version_id = v.id)::boolean AS is_dag,
    v.name AS version_name,
    t.action_id,
    d.invocation_count,
    d.latest_node_id,
    t.worker_id,
    w.process_id AS worker_process_id
FROM
    v2_active_runs t
JOIN
    v2_task_version v ON v.id = t.task_version_id
JOIN
    v2_tenant_namespace ns ON ns.id = t.tenant_namespace_id AND ns.tenant_id = t.tenant_id
LEFT JOIN
    v2_durable_task d ON d.task_id = t.id
LEFT JOIN
    v2_worker w ON w.id = t.worker_id
WHERE
    t.id = @id::uuid
    AND t.tenant_id = @tenant_id::uuid;

-- name: GetTaskWaiter :one
-- The durable log entry waiting on a task, if any: read when a task is finalized by a process that
-- did not assign it and so does not hold this in memory.
SELECT
    w.task_id,
    w.durable_node_id,
    COALESCE(EXISTS (SELECT 1 FROM v2_dag_version d WHERE d.task_version_id = v.id), false)::boolean AS waiter_is_dag
FROM
    v2_wait_condition w
LEFT JOIN
    v2_active_runs t ON t.id = w.task_id
LEFT JOIN
    v2_task_version v ON v.id = t.task_version_id
WHERE
    w.wait_for_task_id = @wait_for_task_id::uuid
    AND w.tenant_id = @tenant_id::uuid
    AND w.kind = 'TASK_COMPLETION'
LIMIT 1;

-- name: ClaimIdempotencyKeys :many
-- v1's ClaimIdempotencyKeys (sqlcv1/idempotency-keys.sql) on the v2 row: the first round trip of a
-- CreateTasks transaction whose tasks carry a key, ahead of the batch that appends TASK_CREATED. A
-- task may carry two: its version's idempotency key, and the spawn key of a child the trigger RPCs
-- dedupe under its parent ("<parent id>/<spawn key>", v1's childSpawnKey: the child's key, else its
-- index in decimal). A key with no row, or whose row has expired, goes to the task that asks for it; a held key stays
-- with its holder. Every key comes back with its holder, so a task that lost learns the run that
-- holds it. Unlike v1, expiry is read off the conflicting row itself (the version the conflict
-- waited for, which a snapshot CTE could not see), so an expired row committed after this
-- statement's snapshot is reclaimed too; the caller passes distinct keys in sorted order, so two
-- batches asking for the same keys lock them in one order. The pointer columns are placeholders
-- until UpdateIdempotencyKeyClaimed sets them from the claiming task's TASK_CREATED, in the same
-- transaction; a row is never visible without them.
WITH inputs AS (
    SELECT
        UNNEST(@keys::text[]) AS key,
        UNNEST(@expires_ats::timestamptz[]) AS expires_at,
        UNNEST(@task_ids::uuid[]) AS task_id
), claims AS (
    INSERT INTO v2_idempotency_key (
        tenant_id,
        namespace,
        last_event_id,
        chunk_ranges,
        key,
        expires_at,
        claimed_by_task_id
    )
    SELECT
        @tenant_id::uuid,
        @namespace::text,
        0,
        '{}'::int8multirange,
        key,
        expires_at,
        task_id
    FROM
        inputs
    ON CONFLICT (tenant_id, namespace, key) DO UPDATE
    SET
        expires_at = CASE
            WHEN v2_idempotency_key.expires_at <= NOW() THEN EXCLUDED.expires_at
            ELSE v2_idempotency_key.expires_at
        END,
        claimed_by_task_id = CASE
            WHEN v2_idempotency_key.expires_at <= NOW() THEN EXCLUDED.claimed_by_task_id
            ELSE v2_idempotency_key.claimed_by_task_id
        END,
        created_at = CASE
            WHEN v2_idempotency_key.expires_at <= NOW() THEN NOW()
            ELSE v2_idempotency_key.created_at
        END
    RETURNING key, claimed_by_task_id
)
SELECT
    i.key::text AS key,
    c.claimed_by_task_id
FROM
    inputs i
LEFT JOIN
    claims c USING (key);

-- name: UpdateIdempotencyKeyClaimed :batchexec
-- The pointer of a key ClaimIdempotencyKeys gave this task: the TASK_CREATED just appended on its
-- topic, in the same transaction as the claim (the key row's comment in v2.sql).
UPDATE
    v2_idempotency_key
SET
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    tenant_id = @tenant_id::uuid
    AND namespace = @namespace::text
    AND key = @key::text
    AND claimed_by_task_id = @task_id::uuid
    AND last_event_id < currval((@event_sequence::text)::regclass);

-- name: ReleaseIdempotencyKeyClaims :exec
-- The claims ClaimIdempotencyKeys gave tasks of this transaction that are not created after all: a
-- child spawn that won its spawn key but lost its version's idempotency key. Its spawn key must
-- not name a run that does not exist, so the claim goes before the batch commits. Same
-- transaction as the claim; only this transaction's own claims match.
DELETE FROM
    v2_idempotency_key
WHERE
    tenant_id = @tenant_id::uuid
    AND namespace = @namespace::text
    AND key = ANY(@keys::text[])
    AND claimed_by_task_id = ANY(@task_ids::uuid[]);

-- name: GetIdempotencyKeyHolder :one
-- The run that holds a key: the child a parent spawned under a spawn key, for a trigger that
-- repeats the spawn after the parent ended (FindChild). An expired key holds nothing.
SELECT
    claimed_by_task_id
FROM
    v2_idempotency_key
WHERE
    tenant_id = @tenant_id::uuid
    AND namespace = @namespace::text
    AND key = @key::text
    AND expires_at > NOW();

-- name: ReleaseIdempotencyKey :batchexec
-- v1's ReleaseIdempotencyKeys for one task, in the batch that finalizes it, before FinalizeTask
-- moves its active row: a key claimed under the STATUS method is released by the task's final
-- status. A key the task claimed but no longer holds (expired and reclaimed) is left to its holder.
DELETE FROM
    v2_idempotency_key k
USING
    v2_active_runs t
JOIN
    v2_task_version v ON v.id = t.task_version_id
JOIN
    v2_tenant_namespace ns ON ns.id = t.tenant_namespace_id
WHERE
    t.id = @id::uuid
    AND t.idempotency_key IS NOT NULL
    AND v.idempotency_method = 'STATUS'
    AND k.tenant_id = t.tenant_id
    AND k.namespace = ns.namespace
    AND k.key = t.idempotency_key
    AND k.claimed_by_task_id = t.id;

-- name: EvictExpiredIdempotencyKeys :exec
-- v1's CleanUpExpiredIdempotencyKeys, for the (tenant, namespace) pairs placed on the partitions a
-- roller tick owns, through v2_idempotency_key_expires_at_idx (tenant_id, namespace, expires_at): a
-- roller touches only the namespaces it owns, so a tenant with namespaces on two partitions is swept
-- once per namespace.
DELETE FROM
    v2_idempotency_key k
USING
    v2_tenant_namespace n
WHERE
    n.partition_id = ANY(@partition_ids::smallint[])
    AND k.tenant_id = n.tenant_id
    AND k.namespace = n.namespace
    AND k.expires_at < NOW();

-- name: ListRuns :many
-- The runs a run subscription (SubscribeToWorkflowRuns, SubscribeToWorkflowEvents) or GetRunDetails
-- looks up, live or finalized, by id within the tenant. A live run names the namespace whose
-- partition's wake-ups carry its events; a finalized run is answered from its row. Its events are
-- read by primary key from the chunks of chunk_ranges: TASK_CREATED (created_event_id) is in the
-- first, the final event (finalized_event_id) in the last, or the one before it when its writer
-- still held the previous chunk across a roll. A run is in exactly one of the two views
-- (FinalizeTask moves it in one statement), so one snapshot returns it once. The finalized view is
-- read by id alone, which prunes to one day partition. action_id, which names the task as the SDKs
-- know it (TaskName), is the active row's snapshot; the finalized row does not copy it and the
-- version row is rewritten in place by a registration, so a finalized run's reader takes it from
-- the TASK_CREATED header.
SELECT
    t.id,
    ns.namespace,
    t.display_name,
    t.action_id,
    t.status::text AS status,
    false AS is_final,
    NULL::text AS error_message,
    t.created_event_id,
    NULL::bigint AS finalized_event_id,
    t.chunk_ranges,
    t.retry_count,
    t.started_at,
    NULL::timestamptz AS finished_at
FROM
    v2_active_runs t
JOIN
    v2_tenant_namespace ns ON ns.id = t.tenant_namespace_id AND ns.tenant_id = t.tenant_id
WHERE
    t.tenant_id = @tenant_id::uuid
    AND t.id = ANY(@ids::uuid[])
UNION ALL
SELECT
    f.id,
    ns.namespace,
    f.display_name,
    NULL::text AS action_id,
    f.status::text AS status,
    true AS is_final,
    f.error_message,
    f.created_event_id,
    f.finalized_event_id,
    f.chunk_ranges,
    f.retry_count,
    f.started_at,
    f.finalized_at AS finished_at
FROM
    v2_finalized_runs f
JOIN
    v2_tenant_namespace ns ON ns.id = f.tenant_namespace_id AND ns.tenant_id = f.tenant_id
WHERE
    f.tenant_id = @tenant_id::uuid
    AND f.id = ANY(@ids::uuid[]);

-- name: GetRunTenant :one
-- The tenant of a run, live or finalized, for a caller that knows the run's id alone.
SELECT tenant_id FROM v2_active_runs WHERE id = @id::uuid
UNION ALL
SELECT tenant_id FROM v2_finalized_runs WHERE id = @id::uuid
LIMIT 1;

-- name: ListRunIDs :many
-- The API's run list: the ids of a tenant's runs created in [id_from, id_until), live or finalized,
-- newest first. Runs are DAG runs and standalone tasks, or with only_tasks every task but a DAG
-- run. statuses are v1's (QUEUED, RUNNING, COMPLETED, FAILED, CANCELLED); additional_metadata
-- must be contained in the run's. task_version_ids are workflow ids: a run matches when its
-- version, or its DAG's, has the name of one of them, whatever its version.
WITH candidates AS (
    SELECT
        a.id,
        a.task_version_id,
        a.root_task_id,
        CASE WHEN a.status IN ('ASSIGNED', 'RUNNING') THEN 'RUNNING' ELSE 'QUEUED' END AS status,
        a.parent_task_id,
        a.triggering_event_id,
        a.additional_metadata,
        a.worker_id
    FROM
        v2_active_runs a
    WHERE
        a.tenant_id = @tenant_id::uuid
        AND a.id >= @id_from::uuid
        AND a.id < @id_until::uuid
    UNION ALL
    SELECT
        f.id,
        f.task_version_id,
        f.root_task_id,
        CASE WHEN f.status = 'SKIPPED' THEN 'COMPLETED' ELSE f.status::text END,
        f.parent_task_id,
        f.triggering_event_id,
        f.additional_metadata,
        f.worker_id
    FROM
        v2_finalized_runs f
    WHERE
        f.tenant_id = @tenant_id::uuid
        AND f.id >= @id_from::uuid
        AND f.id < @id_until::uuid
)
SELECT
    c.id
FROM
    candidates c
JOIN
    v2_task_version v ON v.id = c.task_version_id
LEFT JOIN
    v2_dag_step ds ON ds.task_version_id = v.id
LEFT JOIN
    v2_task_version pv ON pv.id = ds.dag_task_version_id
WHERE
    (CASE WHEN @only_tasks::boolean THEN NOT EXISTS (SELECT 1 FROM v2_dag_version d WHERE d.task_version_id = v.id) ELSE c.root_task_id = c.id END)
    AND (sqlc.narg('statuses')::text[] IS NULL OR c.status = ANY(sqlc.narg('statuses')::text[]))
    AND (sqlc.narg('additional_metadata')::jsonb IS NULL OR c.additional_metadata @> sqlc.narg('additional_metadata')::jsonb)
    AND (sqlc.narg('parent_task_id')::uuid IS NULL OR c.parent_task_id = sqlc.narg('parent_task_id')::uuid)
    AND (sqlc.narg('triggering_event_id')::uuid IS NULL OR c.triggering_event_id = sqlc.narg('triggering_event_id')::uuid)
    AND (sqlc.narg('worker_id')::uuid IS NULL OR c.worker_id = sqlc.narg('worker_id')::uuid)
    AND (
        sqlc.narg('task_version_ids')::uuid[] IS NULL
        OR COALESCE(pv.name, v.name) IN (SELECT name FROM v2_task_version WHERE id = ANY(sqlc.narg('task_version_ids')::uuid[]))
    )
ORDER BY
    c.id DESC
LIMIT @lim::bigint
OFFSET @off::bigint;

-- name: ListLiveChildren :many
-- The live tasks a run spawned: a DAG run's steps, a durable task's children.
SELECT
    id
FROM
    v2_active_runs
WHERE
    tenant_id = @tenant_id::uuid
    AND parent_task_id = @parent_task_id::uuid
ORDER BY
    id;

-- name: LockFinalRun :batchexec
-- First statement of a batch that replays a run: locks its finalized row and fails the batch when
-- the run is not final.
SELECT
    v2_lock_final_run(@tenant_id::uuid, @task_id::uuid);

-- name: MoveFinalRun :batchexec
-- Runs right after the InsertActiveTask of a replayed run's TASK_CREATED: the finalized row goes,
-- and the active row takes its chunks (the run's earlier events stay readable) and the attempt
-- its TASK_CREATED starts it on, past every earlier one.
WITH f AS (
    DELETE FROM
        v2_finalized_runs
    WHERE
        id = @task_id::uuid
        AND tenant_id = @tenant_id::uuid
    RETURNING chunk_ranges
)
UPDATE
    v2_active_runs a
SET
    retry_count = @retry_count::integer,
    chunk_ranges = v2_append_chunk(f.chunk_ranges, @chunk_id::bigint)
FROM
    f
WHERE
    a.id = @task_id::uuid;
