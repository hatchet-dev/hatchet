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

-- name: InsertEventWhileWaiting :batchone
-- DURABLE_ENTRY_SATISFIED on a waiting task's topic, written only while that task's durable log row
-- still exists (LockDurableTaskRow holds it, earlier in the batch). A child that ends after its
-- parent inserts nothing: the parent's final event stays the last event of its topic, and the
-- batch goes on with no row to read back.
INSERT INTO v2_stream_event (
    tenant_namespace_id,
    topic_id,
    kind,
    payload
)
SELECT
    @tenant_namespace_id::bigint,
    @topic_id::uuid,
    @kind::smallint,
    @payload::bytea
WHERE EXISTS (
    SELECT 1
    FROM v2_durable_task
    WHERE
        task_id = @topic_id::uuid
        AND tenant_id = @tenant_id::uuid
)
RETURNING id, inserted_at;

-- name: InsertEventWhileAssigned :batchone
-- TASK_STARTED on a task's topic, written only while the task's active row is ASSIGNED (LockTask
-- holds it, earlier in the batch). A task has one start: a second report of it, or one that a later
-- request of the worker carries, inserts nothing, and the batch goes on with no row to read back.
INSERT INTO v2_stream_event (
    tenant_namespace_id,
    topic_id,
    kind,
    payload
)
SELECT
    @tenant_namespace_id::bigint,
    @topic_id::uuid,
    @kind::smallint,
    @payload::bytea
WHERE EXISTS (
    SELECT 1
    FROM v2_active_runs
    WHERE
        id = @topic_id::uuid
        AND tenant_id = @tenant_id::uuid
        AND status = 'ASSIGNED'
)
RETURNING id, inserted_at;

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
