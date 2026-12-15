-- name: ProjectAdmission :batchexec
-- Co-projection of a rate-limit admission carried by TASK_ASSIGNED (event-sourced scheduler design
-- 2.3): the units consumed in the window the task was admitted into; a later window resets the
-- count. Runs right after the task's AssignTaskGuarded, and only projects when that wrote: the
-- task's row then points at the event.
UPDATE
    v2_rate_limit
SET
    value = CASE WHEN window_start = @window_start::timestamptz THEN value + @units::integer ELSE @units::integer END,
    window_start = @window_start::timestamptz,
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    tenant_id = @tenant_id::uuid
    AND namespace = @namespace::text
    AND key = @key::text
    AND last_event_id < currval((@event_sequence::text)::regclass)
    AND window_start <= @window_start::timestamptz
    AND EXISTS (
        SELECT
            1
        FROM
            v2_active_runs t
        WHERE
            t.id = @task_id::uuid
            AND t.last_event_id = currval((@event_sequence::text)::regclass)
    );

-- name: ListRateLimitsByNamespace :many
-- The scheduler's snapshot of a namespace's rate limits.
SELECT
    key,
    topic_id,
    limit_value,
    value,
    window_size,
    window_start,
    paused_until,
    last_event_id
FROM
    v2_rate_limit
WHERE
    tenant_id = @tenant_id::uuid
    AND namespace = @namespace::text
ORDER BY
    key;

-- name: UpsertRateLimitDefinition :batchexec
-- A task that defines the limit of a key it consumes (v1's dynamic rate limits): the row follows
-- the newest such task, as the scheduler does from TASK_CREATED. Runs right after the task's
-- InsertEvent; the window and its count are left alone.
INSERT INTO v2_rate_limit (
    tenant_id,
    namespace,
    last_event_id,
    chunk_ranges,
    key,
    topic_id,
    limit_value,
    value,
    window_size
) VALUES (
    @tenant_id::uuid,
    @namespace::text,
    currval((@event_sequence::text)::regclass),
    int8multirange(int8range(@chunk_id::bigint, @chunk_id::bigint, '[]')),
    @key::text,
    @topic_id::uuid,
    @limit_value::integer,
    0,
    @window_size::interval
) ON CONFLICT (tenant_id, namespace, key) DO UPDATE SET
    limit_value = EXCLUDED.limit_value,
    window_size = EXCLUDED.window_size
WHERE
    (v2_rate_limit.limit_value, v2_rate_limit.window_size) IS DISTINCT FROM (EXCLUDED.limit_value, EXCLUDED.window_size);

-- name: EnsureRateLimit :one
-- The key's row, created with the given topic when it does not exist; its definition is set by
-- the RATE_LIMIT_PUT that follows.
WITH inserted AS (
    INSERT INTO v2_rate_limit (
        tenant_id,
        namespace,
        last_event_id,
        chunk_ranges,
        key,
        topic_id,
        limit_value,
        value,
        window_size
    ) VALUES (
        @tenant_id::uuid,
        @namespace::text,
        0,
        '{}',
        @key::text,
        @topic_id::uuid,
        @limit_value::integer,
        0,
        @window_size::interval
    ) ON CONFLICT (tenant_id, namespace, key) DO NOTHING
    RETURNING topic_id
)
SELECT topic_id FROM inserted
UNION ALL
SELECT topic_id FROM v2_rate_limit WHERE tenant_id = @tenant_id::uuid AND namespace = @namespace::text AND key = @key::text
LIMIT 1;

-- name: GetRateLimitTopic :one
SELECT
    topic_id
FROM
    v2_rate_limit
WHERE
    tenant_id = @tenant_id::uuid
    AND namespace = @namespace::text
    AND key = @key::text;

-- name: ProjectRateLimitPut :batchexec
-- Projection of RATE_LIMIT_PUT. Runs right after its InsertEvent.
UPDATE
    v2_rate_limit
SET
    limit_value = @limit_value::integer,
    window_size = @window_size::interval,
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    tenant_id = @tenant_id::uuid
    AND namespace = @namespace::text
    AND key = @key::text;

-- name: ProjectRateLimitPaused :batchone
-- Projection of RATE_LIMIT_PAUSED: an earlier time never shortens an active pause. Runs right
-- after its InsertEvent.
UPDATE
    v2_rate_limit
SET
    paused_until = GREATEST(paused_until, @paused_until::timestamptz),
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    tenant_id = @tenant_id::uuid
    AND namespace = @namespace::text
    AND key = @key::text
RETURNING paused_until;
