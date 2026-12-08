-- name: InsertOutboxMessage :batchone
-- One message, bound to the event inserted just before it in the batch: event_id is that event's
-- id. The row is returned so that the writer can publish it as the consumer's wake-up once the
-- batch has committed.
INSERT INTO v2_outbox_message (
    topic,
    payload
) VALUES (
    @topic::text,
    @payload::jsonb || jsonb_build_object('event_id', currval((@event_sequence::text)::regclass))
)
RETURNING id, topic, payload;

-- name: InsertOutboxMessagePlain :batchone
-- One message that refers to no event of the batch.
INSERT INTO v2_outbox_message (
    topic,
    payload
) VALUES (
    @topic::text,
    @payload::jsonb
)
RETURNING id, topic, payload;

-- name: ReadOutboxMessages :many
-- The slow path of a consumer: start-up, takeover, or after a lost notification. A sweep starts
-- from the head (after_id 0) and pages with the last id it saw; the next sweep starts from the head
-- again, because ids are allocated before commit and a cursor kept across sweeps could skip a late
-- committer.
SELECT
    id,
    payload
FROM
    v2_outbox_message
WHERE
    topic = @topic::text
    AND id > @after_id::bigint
ORDER BY
    id
LIMIT @batch_size::integer;

-- name: ConsumeOutboxMessages :batchexec
-- First statement of a consumer batch: deletes the messages the batch acts on, and fails the batch
-- unless every one of them was still there.
SELECT
    v2_consume_outbox(@topic::text, @ids::bigint[]);

-- name: DeleteOutboxMessage :exec
-- Drops one obsolete message outside of a consumer batch.
DELETE FROM
    v2_outbox_message
WHERE
    topic = @topic::text
    AND id = @id::bigint;

-- name: DeleteOutboxMessageInBatch :batchexec
-- A dispatcher's acknowledgement of an assignment message, riding in the batch that writes the
-- first thing the worker says about the task.
DELETE FROM
    v2_outbox_message
WHERE
    topic = @topic::text
    AND id = @id::bigint;

-- name: DeleteOutboxMessages :exec
-- A dispatcher's acknowledgement of messages it has delivered.
DELETE FROM
    v2_outbox_message
WHERE
    topic = @topic::text
    AND id = ANY(@ids::bigint[]);

-- name: GetServerEpoch :one
-- Changes when the server restarts or another server takes over: the two moments an unlogged
-- table can have lost its rows.
SELECT
    pg_postmaster_start_time()::timestamptz;

-- name: SetSynchronousCommit :batchexec
-- SET LOCAL synchronous_commit for the batch it leads. 'off' makes the batch commit without waiting
-- for its WAL flush; only for writes whose loss in a server crash is harmless because they are
-- rebuilt from the views (scheduler decisions).
SELECT
    set_config('synchronous_commit', @value::text, true);
