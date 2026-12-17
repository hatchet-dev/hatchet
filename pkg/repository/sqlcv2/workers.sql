-- name: InsertWorker :batchexec
-- Projection of WORKER_REGISTERED. Runs right after the InsertEvent for the worker's topic in the
-- same batch; the actions, slot configs and labels follow it. id is the public handle (a v4), topic_id
-- the topic the event went to (a v7 the writer minted). A worker imported from v1 (ImportWorker) has
-- no process yet and keeps its v1 created_at and pause; a registration has the registering process
-- and neither. A second row for the same id fails the batch on the primary key, so nothing of it is
-- written.
INSERT INTO v2_worker (
    id,
    topic_id,
    tenant_id,
    namespace,
    name,
    process_id,
    is_active,
    operator_id,
    is_exempt_from_limits,
    is_paused,
    created_at,
    last_event_id,
    chunk_ranges
) VALUES (
    @id::uuid,
    @topic_id::uuid,
    @tenant_id::uuid,
    @namespace::text,
    @name::text,
    sqlc.narg('process_id')::uuid,
    false,
    sqlc.narg('operator_id')::uuid,
    @is_exempt_from_limits::boolean,
    @is_paused::boolean,
    COALESCE(sqlc.narg('created_at')::timestamptz, now()),
    currval((@event_sequence::text)::regclass),
    int8multirange(int8range(@chunk_id::bigint, @chunk_id::bigint, '[]'))
);

-- name: InsertWorkerAction :batchexec
INSERT INTO v2_worker_action (
    tenant_id,
    namespace,
    worker_id,
    action_id
) VALUES (
    @tenant_id::uuid,
    @namespace::text,
    @worker_id::uuid,
    @action_id::text
) ON CONFLICT DO NOTHING;

-- name: UpsertWorkerSlotConfig :batchexec
INSERT INTO v2_worker_slot_config (
    tenant_id,
    namespace,
    worker_id,
    slot_type,
    max_units
) VALUES (
    @tenant_id::uuid,
    @namespace::text,
    @worker_id::uuid,
    @slot_type::text,
    @max_units::integer
) ON CONFLICT (tenant_id, namespace, worker_id, slot_type) DO UPDATE SET
    max_units = EXCLUDED.max_units,
    updated_at = now();

-- name: DeleteWorkerLabels :batchexec
-- The labels are rewritten wholesale by WORKER_REGISTERED and WORKER_LABELS_PUT: this, then one
-- InsertWorkerLabel per label.
DELETE FROM
    v2_worker_label
WHERE
    worker_id = @worker_id::uuid;

-- name: InsertWorkerLabel :batchexec
INSERT INTO v2_worker_label (
    tenant_id,
    namespace,
    worker_id,
    key,
    str_value,
    int_value
) VALUES (
    @tenant_id::uuid,
    @namespace::text,
    @worker_id::uuid,
    @key::text,
    sqlc.narg('str_value')::text,
    sqlc.narg('int_value')::integer
);

-- name: GetWorker :one
SELECT
    id,
    topic_id,
    tenant_id,
    namespace,
    name,
    process_id,
    durable_process_id,
    is_active,
    operator_id,
    is_paused
FROM
    v2_worker
WHERE
    id = @id::uuid
    AND tenant_id = @tenant_id::uuid;

-- name: SetWorkerListener :batchexec
-- Projection of WORKER_UP from the action stream.
UPDATE
    v2_worker
SET
    process_id = @process_id::uuid,
    is_active = true,
    updated_at = now(),
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    id = @id::uuid
    AND last_event_id < currval((@event_sequence::text)::regclass);

-- name: SetWorkerDurableListener :batchexec
-- Projection of WORKER_UP from the durable task stream.
UPDATE
    v2_worker
SET
    durable_process_id = @durable_process_id::uuid,
    is_active = true,
    updated_at = now(),
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    id = @id::uuid
    AND last_event_id < currval((@event_sequence::text)::regclass);

-- name: SetWorkerInactive :batchexec
-- Projection of WORKER_DOWN. The writer has checked, on the locked row, that the stream it closes is
-- still the worker's.
UPDATE
    v2_worker
SET
    is_active = false,
    updated_at = now(),
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    id = @id::uuid
    AND last_event_id < currval((@event_sequence::text)::regclass);

-- name: HeartbeatWorker :batchexec
-- Projection of WORKER_HEARTBEAT: the pointer and nothing else, one HOT update (the table's
-- fillfactor exists for it).
UPDATE
    v2_worker
SET
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    id = @id::uuid
    AND last_event_id < currval((@event_sequence::text)::regclass);

-- name: TouchWorkerLabels :batchexec
-- Projection of WORKER_LABELS_PUT on the parent row: the pointer; the label rows are rewritten by
-- DeleteWorkerLabels and InsertWorkerLabel in the same batch.
UPDATE
    v2_worker
SET
    updated_at = now(),
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    id = @id::uuid
    AND last_event_id < currval((@event_sequence::text)::regclass);

-- name: ListActiveWorkersByNamespace :many
-- The scheduler's snapshot of a namespace: its UP workers, each with its topic (the key its
-- events arrive under) and with whether the dispatcher process
-- holding each one's stream is live. A worker UP on a dead process (the process died without
-- writing WORKER_DOWN) is loaded too: it is already silent, and the owner's first pass downs it
-- through the ordinary heartbeat verdict, so its row does not stay is_active forever. A row UP
-- with no action-stream process (only its durable stream connected) is left out, as before: the
-- verdict's guard needs the process, and such a worker takes no assignment.
SELECT
    w.id,
    w.topic_id,
    w.process_id,
    w.durable_process_id,
    w.last_event_id,
    w.is_paused,
    COALESCE(p.expires_at > now(), false)::boolean AS process_live
FROM
    v2_worker w
LEFT JOIN
    v2_process p ON p.process_id = w.process_id
WHERE
    w.tenant_id = @tenant_id::uuid
    AND w.namespace = @namespace::text
    AND w.is_active
    AND w.process_id IS NOT NULL;

-- name: DeleteInactiveWorkers :batchone
-- The scheduler's sweep of a partition's worker rows that have been down longer than the
-- retention window (the API's list stops showing them at 24 hours): one bounded batch, oldest
-- first through v2_worker_inactive_updated_at_idx, taking only rows nobody holds (SKIP LOCKED,
-- so the sweep never waits on a registration, a heartbeat or a WORKER_DOWN and cannot be a party
-- to a deadlock), deleted in the same statement; the actions, labels and slot configs cascade.
-- Runs behind the partition's fence, which locks v2_partition before any worker row, the order
-- every write takes them in.
WITH candidates AS (
    SELECT
        w.id
    FROM
        v2_worker w
    JOIN
        v2_tenant_namespace tp ON tp.tenant_id = w.tenant_id AND tp.namespace = w.namespace
    WHERE
        tp.partition_id = @partition_id::smallint
        AND NOT w.is_active
        AND w.updated_at < @cutoff::timestamptz
    ORDER BY
        w.updated_at
    LIMIT @batch::integer
    FOR UPDATE OF w SKIP LOCKED
), deleted AS (
    DELETE FROM
        v2_worker w
    USING
        candidates c
    WHERE
        w.id = c.id
    RETURNING w.id
)
SELECT
    count(*)::integer AS deleted
FROM
    deleted;

-- name: ListWorkerActions :many
SELECT
    worker_id,
    action_id
FROM
    v2_worker_action
WHERE
    tenant_id = @tenant_id::uuid
    AND namespace = @namespace::text
    AND worker_id = ANY(@worker_ids::uuid[]);

-- name: ListWorkerSlotConfigs :many
SELECT
    worker_id,
    slot_type,
    max_units
FROM
    v2_worker_slot_config
WHERE
    tenant_id = @tenant_id::uuid
    AND namespace = @namespace::text
    AND worker_id = ANY(@worker_ids::uuid[]);

-- name: ListWorkerLabels :many
SELECT
    worker_id,
    key,
    str_value,
    int_value
FROM
    v2_worker_label
WHERE
    tenant_id = @tenant_id::uuid
    AND namespace = @namespace::text
    AND worker_id = ANY(@worker_ids::uuid[]);

-- name: ListWorkersForAPI :many
-- The API's worker list (05b-olap-core.md, REST reads): the tenant's workers with their actions,
-- labels and slot limits folded in, newest first. A worker is ACTIVE while it is UP on a live
-- dispatcher process, PAUSED when it is up but paused, and INACTIVE otherwise; a worker down for
-- more than a day is left out, as v1 leaves out a worker whose last heartbeat is a day old.
SELECT
    w.id,
    w.tenant_id,
    w.namespace,
    w.name,
    w.created_at,
    w.updated_at,
    w.process_id,
    w.operator_id,
    w.language,
    w.language_version,
    w.os,
    w.runtime_extra,
    w.sdk_version,
    COALESCE(w.is_active AND p.expires_at > now(), false)::boolean AS active,
    w.is_paused,
    COALESCE((SELECT array_agg(a.action_id ORDER BY a.action_id) FROM v2_worker_action a WHERE a.worker_id = w.id), '{}')::text[] AS actions,
    COALESCE((SELECT jsonb_agg(jsonb_build_object('key', l.key, 'str_value', l.str_value, 'int_value', l.int_value, 'created_at', l.created_at, 'updated_at', l.updated_at) ORDER BY l.id) FROM v2_worker_label l WHERE l.worker_id = w.id), '[]')::jsonb AS labels,
    COALESCE((SELECT jsonb_object_agg(s.slot_type, s.max_units) FROM v2_worker_slot_config s WHERE s.worker_id = w.id), '{}')::jsonb AS slots,
    count(*) OVER () AS total
FROM
    v2_worker w
LEFT JOIN
    v2_process p ON p.process_id = w.process_id
WHERE
    w.tenant_id = @tenant_id::uuid
    AND w.deleted_at IS NULL
    AND (w.is_active OR w.updated_at > now() - INTERVAL '24 hours')
    AND (@include_operators::boolean OR w.operator_id IS NULL)
    AND (
        sqlc.narg('statuses')::text[] IS NULL
        OR (CASE WHEN NOT COALESCE(w.is_active AND p.expires_at > now(), false) THEN 'INACTIVE' WHEN w.is_paused THEN 'PAUSED' ELSE 'ACTIVE' END) = ANY(sqlc.narg('statuses')::text[])
    )
    AND (
        sqlc.narg('label_keys')::text[] IS NULL
        OR (
            SELECT bool_and(
                EXISTS (
                    SELECT 1
                    FROM v2_worker_label l
                    WHERE
                        l.worker_id = w.id
                        AND l.key = lf.k
                        AND (l.str_value = lf.v OR l.int_value::text = lf.v)
                )
            )
            FROM (
                SELECT
                    unnest(sqlc.narg('label_keys')::text[]) AS k,
                    unnest(sqlc.narg('label_values')::text[]) AS v
            ) AS lf
        )
    )
ORDER BY
    w.created_at DESC, w.id
LIMIT
    @row_limit::bigint
OFFSET
    @row_offset::bigint;

-- name: GetWorkerTenant :one
-- The tenant of a worker, for a caller that knows the worker's id alone.
SELECT tenant_id FROM v2_worker WHERE id = @id::uuid AND deleted_at IS NULL;

-- name: DeleteWorkerAction :batchexec
DELETE FROM
    v2_worker_action
WHERE
    tenant_id = @tenant_id::uuid
    AND namespace = @namespace::text
    AND worker_id = @worker_id::uuid
    AND action_id = @action_id::text;

-- name: TouchWorker :batchexec
-- Projection of WORKER_ACTIONS_PUT on the parent row: the pointer, and the pause the event sets
-- or lifts; the action rows are written by InsertWorkerAction and DeleteWorkerAction in the same
-- batch.
UPDATE
    v2_worker
SET
    is_paused = @is_paused::boolean,
    updated_at = now(),
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    id = @id::uuid
    AND last_event_id < currval((@event_sequence::text)::regclass);
-- name: GetWorkerForAPI :one
-- One worker as the list above shapes it, by id alone: the populator learns the tenant from the row.
SELECT
    w.id,
    w.tenant_id,
    w.namespace,
    w.name,
    w.created_at,
    w.updated_at,
    w.process_id,
    w.operator_id,
    w.language,
    w.language_version,
    w.os,
    w.runtime_extra,
    w.sdk_version,
    COALESCE(w.is_active AND p.expires_at > now(), false)::boolean AS active,
    w.is_paused,
    COALESCE((SELECT array_agg(a.action_id ORDER BY a.action_id) FROM v2_worker_action a WHERE a.worker_id = w.id), '{}')::text[] AS actions,
    COALESCE((SELECT jsonb_agg(jsonb_build_object('key', l.key, 'str_value', l.str_value, 'int_value', l.int_value, 'created_at', l.created_at, 'updated_at', l.updated_at) ORDER BY l.id) FROM v2_worker_label l WHERE l.worker_id = w.id), '[]')::jsonb AS labels,
    COALESCE((SELECT jsonb_object_agg(s.slot_type, s.max_units) FROM v2_worker_slot_config s WHERE s.worker_id = w.id), '{}')::jsonb AS slots
FROM
    v2_worker w
LEFT JOIN
    v2_process p ON p.process_id = w.process_id
WHERE
    w.id = @id::uuid
    AND w.deleted_at IS NULL;
