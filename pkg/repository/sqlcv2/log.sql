-- The queries in this file are written against the v2_stream_event TEMPLATE table. A chunk-bound
-- DBTX (Pipeline.Chunk, ChunkDB) rewrites the table name to the chunk's own table
-- (v2_stream_event_c{chunk_id}) before the statement is sent.

-- name: InsertEvent :batchone
-- The one write to the log. id comes from the chunk table's default (the partition sequence); the
-- writer holds the lock of the topic's view row by now, so a topic's ids follow its commit order.
INSERT INTO v2_stream_event (
    tenant_id,
    topic_id,
    kind,
    payload
) VALUES (
    @tenant_id::uuid,
    @topic_id::uuid,
    @kind::smallint,
    @payload::bytea
)
RETURNING id;

-- name: GetEvent :one
SELECT
    id,
    tenant_id,
    topic_id,
    kind,
    inserted_at,
    payload
FROM
    v2_stream_event
WHERE
    tenant_id = @tenant_id::uuid
    AND topic_id = @topic_id::uuid
    AND id = @id::bigint;

-- name: GetEventPayload :batchone
-- A body reference (chunk_id, tenant_id, topic_id, event_id) resolved in the same batch as a write.
SELECT
    kind,
    payload
FROM
    v2_stream_event
WHERE
    tenant_id = @tenant_id::uuid
    AND topic_id = @topic_id::uuid
    AND id = @id::bigint;
