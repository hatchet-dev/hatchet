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

-- name: GetEventHeader :batchone
-- The header of one event by primary key (the events list's probe when no payload is asked for).
SELECT
    substring(payload FROM 5 FOR (get_byte(payload, 0) << 24) | (get_byte(payload, 1) << 16) | (get_byte(payload, 2) << 8) | get_byte(payload, 3))::bytea AS header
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
-- that event. The row's minute goes to the event aggregate's deltas here, with the row (5c of
-- sql/schema/v2.sql): the OLAP writer's InsertOLAPEvent finds the row and writes none.
WITH inserted AS (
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
    )
    RETURNING tenant_id, tenant_namespace_id, id
)
INSERT INTO v2_olap_event_minute_delta (tenant_id, tenant_namespace_id, bucket, event_count)
SELECT
    tenant_id,
    tenant_namespace_id,
    date_bin('1 minute', v2_uuid7_timestamp(id), TIMESTAMPTZ '1970-01-01 00:00:00+00'),
    1
FROM
    inserted;
