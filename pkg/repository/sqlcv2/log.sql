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

-- name: AssignTaskGuarded :batchmany
-- The scheduler's TASK_ASSIGNED with its guard in SQL, for a write that is sent in one round trip:
-- the event is appended and the rows projected only while the task is still QUEUED on the attempt
-- the decision was made for (and, durable, still has its log). The write locks the rows earlier in
-- the same batch, so the guard reads them as this transaction holds them. No row: the decision was
-- stale and nothing was written.
WITH guarded AS (
    SELECT
        t.id
    FROM
        v2_active_runs t
    WHERE
        t.id = @id::uuid
        AND t.tenant_id = @tenant_id::uuid
        AND t.status = 'QUEUED'
        AND t.retry_count + t.internal_retry_count = @attempt::integer
        AND (
            NOT @is_durable::boolean
            OR EXISTS (
                SELECT 1
                FROM v2_durable_task d
                WHERE d.task_id = @id::uuid AND d.tenant_id = @tenant_id::uuid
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
        @payload::bytea
    FROM
        guarded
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
    assigned_at = now(),
    timeout_at = sqlc.narg('timeout_at')::timestamptz,
    last_event_id = e.id,
    chunk_ranges = v2_append_chunk(t.chunk_ranges, @chunk_id::bigint)
FROM
    e
WHERE
    t.id = @id::uuid
RETURNING e.id, e.inserted_at;

-- name: AssignmentLostGuarded :batchmany
-- The scheduler's TASK_ASSIGNMENT_LOST with its guard in SQL (AssignTaskGuarded): appended only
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
