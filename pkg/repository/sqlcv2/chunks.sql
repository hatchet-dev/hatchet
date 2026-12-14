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
-- Uploaded chunks past the hot retention whose Postgres copy may go: none that a live run still
-- points at (the scheduler's assignment batch reads the TASK_CREATED input and the durable
-- deliveries read a child's output from the chunk table, and a missing table would abort those
-- batches), so the hot path never needs the object store. The live references are collected once
-- per call (one scan of the active and durable rows, a small distinct set of ranges), not once per
-- candidate.
WITH held AS (
    SELECT DISTINCT r
    FROM (
        SELECT unnest(chunk_ranges) AS r FROM v2_active_runs
        UNION ALL
        SELECT unnest(chunk_ranges) AS r FROM v2_durable_log_view
    ) refs
)
SELECT
    c.id
FROM
    v2_stream_chunk c
WHERE
    c.partition_id = ANY(@partition_ids::smallint[])
    AND c.state = 'UPLOADED'
    AND c.uploaded_at <= now() - @retention::interval
    AND NOT EXISTS (
        SELECT 1
        FROM held
        WHERE held.r @> c.id
    )
ORDER BY
    c.id;

-- name: DropChunkTable :one
SELECT
    v2_drop_chunk_table(@chunk_id::bigint)::integer AS dropped;

-- name: ListExpirableChunks :many
-- Dropped chunks past the total retention: their object is deleted, then the row becomes a tombstone.
SELECT
    id,
    object_key
FROM
    v2_stream_chunk
WHERE
    partition_id = ANY(@partition_ids::smallint[])
    AND state = 'DROPPED'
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
