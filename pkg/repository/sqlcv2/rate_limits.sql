-- name: ProjectAdmission :batchexec
-- Co-projection of a rate-limit admission carried by TASK_ASSIGNED (event-sourced scheduler design
-- 2.3): the units consumed in the window the task was admitted into; a later window resets the
-- count. Exercised when rate limits land.
UPDATE
    v2_rate_limit
SET
    value = CASE WHEN window_start = @window_start::timestamptz THEN value + @units::integer ELSE @units::integer END,
    window_start = @window_start::timestamptz,
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    topic_id = @topic_id::uuid
    AND last_event_id < currval((@event_sequence::text)::regclass);
