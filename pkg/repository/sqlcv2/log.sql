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
