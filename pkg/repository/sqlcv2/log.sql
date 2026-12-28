-- The queries in this file are written against the v2_stream_event TEMPLATE table. A chunk-bound
-- DBTX (Pipeline.Chunk, ChunkDB) rewrites the table name to the chunk's own table
-- (v2_stream_event_c{chunk_id}) before the statement is sent.

-- name: InsertEvent :batchone
-- The one write to the log. id comes from the chunk table's default (the partition sequence), so the
-- statements that follow it in the same batch read it back with currval; the writer reads the row
-- back for the wake-up it publishes once the batch has committed.
INSERT INTO v2_stream_event (
    tenant_namespace_id,
    topic_id,
    kind,
    payload
) VALUES (
    @tenant_namespace_id::bigint,
    @topic_id::uuid,
    @kind::smallint,
    @payload::bytea
)
RETURNING id, inserted_at;

-- name: AssignTasksGuarded :batchmany
-- The scheduler's TASK_ASSIGNED for every assignment of a pass, with its guard in SQL, in one
-- statement, so the pass is planned and executed once instead of once per task: each task's event
-- is appended and its rows projected only while it is still QUEUED on the attempt the decision was
-- made for (and, durable, still has its log). The write locks the rows earlier in the same batch,
-- in id order. A task missing from the result was stale and nothing was written for it.
WITH input AS (
    SELECT
        unnest(@ids::uuid[]) AS id,
        unnest(@attempts::integer[]) AS attempt,
        unnest(@is_durables::boolean[]) AS is_durable,
        unnest(@worker_ids::uuid[]) AS worker_id,
        unnest(@timeout_ats::timestamptz[]) AS timeout_at,
        unnest(@payloads::bytea[]) AS payload
), guarded AS (
    SELECT
        t.id,
        input.is_durable,
        input.worker_id,
        input.timeout_at,
        input.payload
    FROM
        v2_active_runs t
    JOIN
        input ON input.id = t.id
    WHERE
        t.tenant_id = @tenant_id::uuid
        AND t.status = 'QUEUED'
        AND t.retry_count + t.internal_retry_count = input.attempt
        AND (
            NOT input.is_durable
            OR EXISTS (
                SELECT 1
                FROM v2_durable_task d
                WHERE d.task_id = t.id AND d.tenant_id = @tenant_id::uuid
            )
        )
), e AS (
    INSERT INTO v2_stream_event (
        tenant_namespace_id,
        topic_id,
        kind,
        payload
    )
    SELECT
        @tenant_namespace_id::bigint,
        guarded.id,
        @kind::smallint,
        guarded.payload
    FROM
        guarded
    ORDER BY
        guarded.id
    RETURNING id, topic_id, inserted_at
), invocation AS (
    UPDATE
        v2_durable_task d
    SET
        invocation_count = d.invocation_count + 1,
        last_event_id = e.id,
        chunk_ranges = v2_append_chunk(d.chunk_ranges, @chunk_id::bigint)
    FROM
        e
    JOIN
        guarded ON guarded.id = e.topic_id
    WHERE
        d.task_id = e.topic_id
        AND guarded.is_durable
), assigned AS (
    UPDATE
        v2_active_runs t
    SET
        status = 'ASSIGNED',
        worker_id = guarded.worker_id,
        assigned_at = now(),
        timeout_at = guarded.timeout_at,
        last_event_id = e.id,
        chunk_ranges = v2_append_chunk(t.chunk_ranges, @chunk_id::bigint)
    FROM
        e
    JOIN
        guarded ON guarded.id = e.topic_id
    WHERE
        t.id = e.topic_id
)
SELECT e.topic_id, e.id, e.inserted_at FROM e;

-- name: AssignmentLostGuarded :batchmany
-- The scheduler's TASK_ASSIGNMENT_LOST with its guard in SQL (AssignTasksGuarded): appended only
-- while the task is still ASSIGNED on the attempt the decision was made for. No row: stale.
WITH guarded AS (
    SELECT
        t.id
    FROM
        v2_active_runs t
    WHERE
        t.id = @id::uuid
        AND t.tenant_id = @tenant_id::uuid
        AND t.status = 'ASSIGNED'
        AND t.retry_count + t.internal_retry_count = @attempt::integer
), e AS (
    INSERT INTO v2_stream_event (
        tenant_namespace_id,
        topic_id,
        kind,
        payload
    )
    SELECT
        @tenant_namespace_id::bigint,
        guarded.id,
        @kind::smallint,
        @payload::bytea
    FROM
        guarded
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

-- name: StartTaskGuarded :batchmany
-- A worker's TASK_STARTED with its guard in SQL (AssignTasksGuarded), so a batch of reports goes in
-- one round trip: appended, and projected on the task's row and its DAG run's, only while the task
-- is ASSIGNED, to the worker named, on the attempt the worker named. The row is the task's status,
-- attempt and worker as the statement found them, with the event when it was written (event_id 0:
-- refused, or already started); no row: the task is not active.
WITH cur AS (
    SELECT
        t.id,
        t.status,
        (t.retry_count + t.internal_retry_count)::integer AS attempt,
        t.worker_id,
        t.parent_task_id,
        t.task_version_id
    FROM
        v2_active_runs t
    WHERE
        t.id = @id::uuid
        AND t.tenant_id = @tenant_id::uuid
), guarded AS (
    SELECT
        cur.*
    FROM
        cur
    WHERE
        cur.status = 'ASSIGNED'
        AND (sqlc.narg('attempt')::integer IS NULL OR cur.attempt = sqlc.narg('attempt')::integer)
        AND (sqlc.narg('worker_id')::uuid IS NULL OR cur.worker_id = sqlc.narg('worker_id')::uuid)
), e AS (
    INSERT INTO v2_stream_event (
        tenant_namespace_id,
        topic_id,
        kind,
        payload
    )
    SELECT
        @tenant_namespace_id::bigint,
        guarded.id,
        @kind::smallint,
        @payload::bytea
    FROM
        guarded
    RETURNING id, inserted_at
), started AS (
    UPDATE
        v2_active_runs t
    SET
        status = 'RUNNING',
        started_at = @started_at::timestamptz,
        last_event_id = e.id,
        chunk_ranges = v2_append_chunk(t.chunk_ranges, @chunk_id::bigint)
    FROM
        e
    WHERE
        t.id = @id::uuid
), dag_run AS (
    -- MarkDAGRunStepStarted: the first step's start sets its DAG run's first_step_started_at
    UPDATE
        v2_active_runs r
    SET
        first_step_started_at = @started_at::timestamptz
    FROM
        guarded
    WHERE
        r.id = guarded.parent_task_id
        AND r.first_step_started_at IS NULL
        AND EXISTS (SELECT 1 FROM v2_dag_step ds WHERE ds.task_version_id = guarded.task_version_id)
)
SELECT
    cur.status,
    cur.attempt,
    cur.worker_id,
    COALESCE(e.id, 0)::bigint AS event_id,
    e.inserted_at
FROM
    cur
LEFT JOIN
    e ON true;

-- name: FinalizeTaskGuarded :batchmany
-- A task's final event with its guard in SQL (AssignTasksGuarded), for a task that is not durable
-- and that nothing waits on: appended only while the task is active, with its worker when
-- from_worker (the worker named, when one is), on the attempt named. The carried start (started_payload) goes ahead of it while
-- the task is still ASSIGNED. The idempotency key is released and the active row moved to the
-- finalized view as ReleaseIdempotencyKey and FinalizeTask do. One row per event written, or one
-- with event_id 0 when the guard refused; no row: the task is not active.
WITH cur AS (
    SELECT
        t.status,
        (t.retry_count + t.internal_retry_count)::integer AS attempt,
        t.worker_id
    FROM
        v2_active_runs t
    WHERE
        t.id = @id::uuid
        AND t.tenant_id = @tenant_id::uuid
), guarded AS (
    SELECT
        cur.status
    FROM
        cur
    WHERE
        (NOT @from_worker::boolean OR cur.status IN ('ASSIGNED', 'RUNNING'))
        AND (sqlc.narg('attempt')::integer IS NULL OR cur.attempt = sqlc.narg('attempt')::integer)
        AND (sqlc.narg('worker_id')::uuid IS NULL OR cur.worker_id = sqlc.narg('worker_id')::uuid)
), input AS (
    SELECT
        1 AS ord,
        @started_kind::smallint AS kind,
        sqlc.narg('started_payload')::bytea AS payload
    FROM
        guarded
    WHERE
        guarded.status = 'ASSIGNED'
        AND sqlc.narg('started_payload')::bytea IS NOT NULL
    UNION ALL
    SELECT
        2,
        @kind::smallint,
        @payload::bytea
    FROM
        guarded
), e AS (
    INSERT INTO v2_stream_event (
        tenant_namespace_id,
        topic_id,
        kind,
        payload
    )
    SELECT
        @tenant_namespace_id::bigint,
        @id::uuid,
        input.kind,
        input.payload
    FROM
        input
    ORDER BY
        input.ord
    RETURNING id, kind, inserted_at
), final_event AS (
    SELECT
        e.id
    FROM
        e
    WHERE
        e.kind = @kind::smallint
), released AS (
    DELETE FROM
        v2_idempotency_key k
    USING
        v2_active_runs t
    JOIN
        v2_task_version v ON v.id = t.task_version_id
    JOIN
        v2_tenant_namespace ns ON ns.id = t.tenant_namespace_id
    CROSS JOIN
        final_event
    WHERE
        t.id = @id::uuid
        AND t.idempotency_key IS NOT NULL
        AND v.idempotency_method = 'STATUS'
        AND k.tenant_id = t.tenant_id
        AND k.namespace = ns.namespace
        AND k.key = t.idempotency_key
        AND k.claimed_by_task_id = t.id
), active AS (
    DELETE FROM
        v2_active_runs t
    USING
        final_event
    WHERE
        t.id = @id::uuid
    RETURNING t.*
), finalized AS (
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
        COALESCE(a.first_step_started_at, a.started_at, CASE WHEN a.status = 'ASSIGNED' THEN sqlc.narg('started_at')::timestamptz END),
        now(),
        sqlc.narg('error_message')::text,
        a.created_event_id,
        f.id,
        a.triggering_event_id,
        a.additional_metadata,
        f.id,
        v2_append_chunk(a.chunk_ranges, @chunk_id::bigint)
    FROM
        active a
    CROSS JOIN
        final_event f
)
SELECT
    cur.status,
    cur.attempt,
    cur.worker_id,
    COALESCE(e.id, 0)::bigint AS event_id,
    COALESCE(e.kind, 0)::smallint AS event_kind,
    e.inserted_at
FROM
    cur
LEFT JOIN
    e ON true;

-- name: GetEvent :one
-- One event by its primary key: the row is keyed by namespace, never by tenant.
SELECT
    id,
    tenant_namespace_id,
    topic_id,
    kind,
    inserted_at,
    payload
FROM
    v2_stream_event
WHERE
    tenant_namespace_id = @tenant_namespace_id::bigint
    AND topic_id = @topic_id::uuid
    AND id = @id::bigint;

-- name: GetEventPayload :batchone
-- A body reference (chunk_id, tenant_namespace_id, topic_id, event_id) resolved in the same batch as a write.
SELECT
    kind,
    payload
FROM
    v2_stream_event
WHERE
    tenant_namespace_id = @tenant_namespace_id::bigint
    AND topic_id = @topic_id::uuid
    AND id = @id::bigint;

-- name: ListTopicEvents :many
-- A topic's events in one chunk, in order: the primary key's range for (tenant_namespace_id, topic_id).
SELECT
    id,
    kind,
    payload,
    inserted_at
FROM
    v2_stream_event
WHERE
    tenant_namespace_id = @tenant_namespace_id::bigint
    AND topic_id = @topic_id::uuid
ORDER BY
    id;

-- name: InsertOlapEvent :batchexec
-- A user event's list row, written in the batch that appends its USER_EVENT_RECEIVED: the pointer is
-- that event.
INSERT INTO v2_olap_event (
    tenant_id,
    tenant_namespace_id,
    last_event_id,
    chunk_id,
    id,
    key,
    scope,
    additional_metadata
) VALUES (
    @tenant_id::uuid,
    @tenant_namespace_id::bigint,
    currval((@event_sequence::text)::regclass),
    @chunk_id::bigint,
    @id::uuid,
    @key::text,
    sqlc.narg('scope')::text,
    sqlc.narg('additional_metadata')::jsonb
);
