-- name: LockStreamForPublish :one
-- The stream's row, created on its first publish, locked until the publish commits: offsets are
-- reserved under it, so a stream's commits are serialized and its event ids follow its offsets.
INSERT INTO v2_durable_stream (
    tenant_id,
    namespace,
    topic_id,
    name
) VALUES (
    @tenant_id::uuid,
    @namespace::text,
    @topic_id::uuid,
    @name::text
)
ON CONFLICT (tenant_id, namespace, name) DO UPDATE SET
    last_offset = v2_durable_stream.last_offset
RETURNING
    topic_id,
    last_offset;

-- name: GetStreamProducerSeq :one
SELECT
    last_seq
FROM
    v2_durable_stream_producer_cursor
WHERE
    topic_id = @topic_id::uuid
    AND producer_id = @producer_id::text;

-- name: AdvanceStream :one
UPDATE
    v2_durable_stream
SET
    last_offset = last_offset + @n::bigint,
    last_published_at = now()
WHERE
    topic_id = @topic_id::uuid
RETURNING
    last_offset;

-- name: PutStreamProducerSeq :exec
INSERT INTO v2_durable_stream_producer_cursor (
    topic_id,
    producer_id,
    last_seq
) VALUES (
    @topic_id::uuid,
    @producer_id::text,
    @last_seq::bigint
)
ON CONFLICT (topic_id, producer_id) DO UPDATE SET
    last_seq = EXCLUDED.last_seq,
    updated_at = now();

-- name: UpdateStreamPointer :batchexec
-- After a publish's messages: the stream's last message, and the chunk it is in.
UPDATE
    v2_durable_stream
SET
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    topic_id = @topic_id::uuid;

-- name: GetStream :one
SELECT
    *
FROM
    v2_durable_stream
WHERE
    tenant_id = @tenant_id::uuid
    AND namespace = @namespace::text
    AND name = @name::text;

-- name: ResetStream :one
-- Subscribers without a cursor start after the given message, else after the stream's last. A topic
-- reset before its first publish is created empty.
INSERT INTO v2_durable_stream (
    tenant_id,
    namespace,
    topic_id,
    name
) VALUES (
    @tenant_id::uuid,
    @namespace::text,
    @topic_id::uuid,
    @name::text
)
ON CONFLICT (tenant_id, namespace, name) DO UPDATE SET
    starting_offset = COALESCE(sqlc.narg('offset')::bigint, v2_durable_stream.last_offset),
    starting_event_id = COALESCE(sqlc.narg('event_id')::bigint, v2_durable_stream.last_event_id)
RETURNING
    topic_id;

-- name: ListTopicEventsAfter :many
-- A topic's events in one chunk past an event, in order.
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
    AND id > @after_id::bigint
ORDER BY
    id
LIMIT @lim::int;
