-- The chunk exporter's and the cold reader's view of v2_stream_chunk (06-offload.md): the chunks to
-- export, drop, expire and age, and the object behind a chunk whose Postgres copy is gone. The
-- lifecycle transitions are the schema's functions; nothing here updates a chunk row directly.

-- name: ListSealedChunks :many
-- The chunks of the given partitions that are immutable and not yet in the object store, oldest first.
SELECT
    id,
    partition_id
FROM
    v2_stream_chunk
WHERE
    partition_id = ANY(@partition_ids::smallint[])
    AND state = 'SEALED'
ORDER BY
    id;

-- name: MarkChunkUploaded :exec
-- Records the object the exporter wrote; idempotent (SEALED or UPLOADED, same key).
SELECT
    v2_mark_chunk_uploaded(
        @chunk_id::bigint,
        @object_key::text,
        @object_bytes::bigint,
        @block_size::integer,
        @block_index::bytea,
        @min_event_id::bigint,
        @max_event_id::bigint,
        @event_count::integer,
        @topic_count::integer,
        @raw_bytes::bigint
    );

-- name: ListDroppableChunks :many
-- Uploaded chunks of the partitions past the hot retention: their Postgres copy goes whether or not
-- a live run still points at them (Alexander, 2026-12-14). A read that lands on a dropped chunk is
-- served from the object store: the OLAP readers and the dispatcher's event reads through their
-- chunk readers, the scheduler's assignment batch by retrying without the inline input read
-- (WriteDecisions), the durable deliveries by reading the output through ReadEvent.
SELECT
    c.id
FROM
    v2_stream_chunk c
WHERE
    c.partition_id = ANY(@partition_ids::smallint[])
    AND c.state = 'UPLOADED'
    AND c.uploaded_at <= now() - @retention::interval
ORDER BY
    c.id;

-- name: DropChunkTable :one
SELECT
    v2_drop_chunk_table(@chunk_id::bigint)::integer AS dropped;

-- name: ListExpirableChunks :many
-- Cold-storage chunks past the total retention: their object is deleted, then the row becomes a tombstone.
SELECT
    id,
    object_key
FROM
    v2_stream_chunk
WHERE
    partition_id = ANY(@partition_ids::smallint[])
    AND state = 'COLD_STORAGE'
    AND uploaded_at <= now() - @retention::interval
ORDER BY
    id
LIMIT @row_limit::integer;

-- name: ExpireChunks :one
SELECT
    v2_expire_chunks(@chunk_ids::bigint[])::integer AS expired;

-- name: AgeChunkBlockIndexes :one
SELECT
    v2_age_chunk_block_indexes(@uploaded_before::timestamptz, @row_limit::integer)::integer AS aged;

-- name: ListChunkStates :many
-- The state of each of the given chunks: which still have a Postgres copy.
SELECT
    id,
    state
FROM
    v2_stream_chunk
WHERE
    id = ANY(@ids::bigint[])
ORDER BY
    id;

-- name: GetChunkObjects :many
-- What a cold read needs of the given chunks: whether the Postgres copy is still there, where the
-- object is, and the block index when the row still carries it (NULL once aged out: read the footer).
SELECT
    id,
    state,
    object_key,
    block_size,
    block_index
FROM
    v2_stream_chunk
WHERE
    id = ANY(@ids::bigint[])
ORDER BY
    id;
