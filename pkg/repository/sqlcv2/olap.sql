-- The OLAP read table of section 5b (docs/plans/v2-phase1/05b-olap-core.md): the writes of the
-- controllers' OLAP process, one pipelined batch per namespace batch of the follower, and the reads
-- of the GET and LIST endpoints. Every write is guarded by the row's pointer (last_event_id below the
-- event applied), so a batch replayed after a crash is a no-op. The not-yet-projected tail of the log
-- is read with tail.sql's cursor read on the chunk tables and merged in Go (pkg/repository/v2/olap_read.go).
-- The row holds the search columns and the two timestamps: the display name, error, attempt and
-- root a listed row shows are joined from v2_task_version and the task's lifecycle headers in the
-- log (ReadTopicLifecycle), one pipelined batch per page. User events have no table: the per-chunk
-- reads at the end of this file serve them from the log (pkg/repository/v2/olap_events.go).

-- name: InsertOLAPRun :batchexec
-- Projection of TASK_CREATED. The conflict is a replay.
INSERT INTO v2_olap_run (
    tenant_id,
    tenant_namespace_id,
    last_event_id,
    created_chunk_id,
    id,
    task_version_id,
    kind,
    is_root,
    status,
    parent_task_id,
    triggering_event_id,
    created_event_id,
    idempotency_key,
    additional_metadata
) VALUES (
    @tenant_id::uuid,
    @tenant_namespace_id::bigint,
    @event_id::bigint,
    @chunk_id::bigint,
    @id::uuid,
    @task_version_id::uuid,
    @kind::v2_task_version_kind,
    @is_root::boolean,
    'QUEUED',
    sqlc.narg('parent_task_id')::uuid,
    sqlc.narg('triggering_event_id')::uuid,
    @event_id::bigint,
    sqlc.narg('idempotency_key')::text,
    sqlc.narg('additional_metadata')::jsonb
) ON CONFLICT (id) DO NOTHING;

-- The lifecycle updates below are order-independent and idempotent (Codex, 2026-12-11): a wake-up can
-- deliver a task's completion before its assignment, so the status, the worker and the pointer move
-- only for an event above the row's pointer, while started_at, which the earliest start owns, is
-- filled whatever the order (LEAST), and a replayed or late event is a no-op.

-- name: UpdateOLAPRunAssigned :batchexec
-- Projection of TASK_ASSIGNED: the task is on its way to a worker (v1 reads ASSIGNED as RUNNING).
UPDATE
    v2_olap_run
SET
    status = CASE WHEN last_event_id < @event_id::bigint THEN 'RUNNING'::v2_olap_run_status ELSE status END,
    worker_id = CASE WHEN last_event_id < @event_id::bigint THEN @worker_id::uuid ELSE COALESCE(worker_id, @worker_id::uuid) END,
    last_event_id = GREATEST(last_event_id, @event_id::bigint)
WHERE
    id = @id::uuid;

-- name: UpdateOLAPRunStarted :batchexec
-- Projection of TASK_STARTED.
UPDATE
    v2_olap_run
SET
    status = CASE WHEN last_event_id < @event_id::bigint THEN 'RUNNING'::v2_olap_run_status ELSE status END,
    started_at = LEAST(started_at, @at::timestamptz),
    last_event_id = GREATEST(last_event_id, @event_id::bigint)
WHERE
    id = @id::uuid;

-- name: UpdateOLAPRunFinal :batchexec
-- Projection of TASK_COMPLETED, TASK_FAILED, TASK_CANCELLED and TASK_SKIPPED: the final event is
-- where the output and the error are. A final event is the last of its task's lifecycle, so it wins
-- over any pointer.
UPDATE
    v2_olap_run
SET
    status = @status::v2_olap_run_status,
    finished_at = @at::timestamptz,
    finalized_event_id = @event_id::bigint,
    finalized_chunk_id = @chunk_id::bigint,
    last_event_id = GREATEST(last_event_id, @event_id::bigint)
WHERE
    id = @id::uuid
    AND finalized_event_id IS NULL;

-- name: UpdateOLAPRunRequeued :batchexec
-- Projection of TASK_REQUEUED: back in the queue on the next attempt, no worker.
UPDATE
    v2_olap_run
SET
    status = CASE WHEN last_event_id < @event_id::bigint THEN 'QUEUED'::v2_olap_run_status ELSE status END,
    worker_id = CASE WHEN last_event_id < @event_id::bigint THEN NULL ELSE worker_id END,
    last_event_id = GREATEST(last_event_id, @event_id::bigint)
WHERE
    id = @id::uuid;

-- name: ListExistingOLAPRuns :many
-- Which of a batch's tasks already have a row: a lifecycle event of a task without one waits for its
-- TASK_CREATED (or predates this writer's start and is dropped).
SELECT
    id
FROM
    v2_olap_run
WHERE
    id = ANY(@ids::uuid[]);

-- name: CreateOLAPPartitions :exec
-- The day partition of the run table, beside the finalized view's; the rows are updated a few times
-- each, so the partitions keep room for the updates.
SELECT
    create_v2_uuid7_range_partition('v2_olap_run', @target_date::date, 70);

-- name: ListTenantNamespaces :many
-- The namespaces of a tenant: a list over the tenant unions each namespace's tail.
SELECT
    id,
    namespace,
    partition_id
FROM
    v2_tenant_namespace
WHERE
    tenant_id = @tenant_id::uuid
    AND state = 'ACTIVE';

-- name: ListAllTenantNamespaces :many
-- Every namespace of a tenant whatever its state: a paused or migrating namespace's log is still
-- readable, and the user events list, GET and keys read the log of every one.
SELECT
    id,
    namespace,
    partition_id
FROM
    v2_tenant_namespace
WHERE
    tenant_id = @tenant_id::uuid;

-- name: GetOLAPCursor :one
-- The OLAP writer's position for a namespace: every committed event at or below it is in the OLAP
-- tables. Several rows can exist for a moment (a dead predecessor's and the live writer's), each a
-- position that holds. 0 when no writer has checkpointed yet: the whole retained log is the tail.
SELECT
    COALESCE(max(applied_event_id), 0)::bigint AS cursor
FROM
    v2_namespace_consumer
WHERE
    tenant_id = @tenant_id::uuid
    AND namespace = @namespace::text
    AND role = 'CONSUMER';

-- name: GetRun :one
-- A run by id from the core views: the active row, else the finalized one (one day partition).
-- status is the view's own enum as text; the caller maps it to the API's.
SELECT
    id,
    tenant_id,
    namespace,
    task_version_id,
    status::text AS status,
    root_task_id,
    parent_task_id,
    display_name,
    retry_count,
    worker_id,
    started_at,
    NULL::timestamptz AS finished_at,
    NULL::text AS error_message,
    created_event_id,
    NULL::bigint AS finalized_event_id,
    last_event_id,
    chunk_ranges,
    additional_metadata,
    FALSE AS finalized
FROM
    v2_active_runs
WHERE
    id = @id::uuid
UNION ALL
SELECT
    id,
    tenant_id,
    namespace,
    task_version_id,
    status::text AS status,
    root_task_id,
    parent_task_id,
    display_name,
    retry_count,
    worker_id,
    started_at,
    finalized_at AS finished_at,
    error_message,
    created_event_id,
    finalized_event_id,
    last_event_id,
    chunk_ranges,
    NULL::jsonb AS additional_metadata,
    TRUE AS finalized
FROM
    v2_finalized_runs
WHERE
    id = @id::uuid
LIMIT 1;

-- name: ReadTopicEvents :many
-- A topic's events in one chunk, in order: the task's activity (rewritten to the chunk's table); one
-- query per chunk of the task's span, run in parallel (ChunkReader.ReadTopic).
SELECT
    id,
    kind,
    inserted_at,
    payload
FROM
    v2_stream_event
WHERE
    tenant_namespace_id = @tenant_namespace_id::bigint
    AND topic_id = @topic_id::uuid
ORDER BY
    id;

-- name: ReadTopicLifecycle :batchmany
-- The lifecycle headers of a task's topic in one chunk, in order (rewritten to the chunk's table):
-- what a listed row shows beyond its search columns (the TASK_CREATED header's metadata and root, the
-- start, the final event's time and error, the attempt) comes from these; the bodies are not read.
SELECT
    id,
    kind,
    inserted_at,
    substring(payload FROM 5 FOR (get_byte(payload, 0) << 24) | (get_byte(payload, 1) << 16) | (get_byte(payload, 2) << 8) | get_byte(payload, 3))::bytea AS header
FROM
    v2_stream_event
WHERE
    tenant_namespace_id = @tenant_namespace_id::bigint
    AND topic_id = @topic_id::uuid
    AND kind = ANY(@kinds::smallint[])
ORDER BY
    id;

-- name: ListOLAPRunsByIDs :many
-- Rows by id: the display names endpoint, and the rows of the tail's topics a list merges.
SELECT
    r.*
FROM
    v2_olap_run r
WHERE
    r.tenant_id = @tenant_id::uuid
    AND r.id = ANY(@ids::uuid[]);

-- name: ListOLAPRuns :many
-- The runs list (05b-olap-core.md, LIST paths). since / until are id bounds; every optional filter is
-- a nullable argument (metadata_all is one document every pair of which must match, metadata_any one
-- document per pair, any of which may); the ids of the tail's topics are excluded here and merged by the
-- caller, which is why the page is offset + limit rows deep. The page walks (tenant_id, id) or (tenant_id, status,
-- id) backwards and stops at the limit; the total is CountOLAPRuns, asked for separately (a window
-- count here would walk the whole window: 800 ms at 1M rows against 0.5 ms for the page).
SELECT
    r.*
FROM
    v2_olap_run r
WHERE
    r.tenant_id = @tenant_id::uuid
    AND r.id >= @id_from::uuid
    AND r.id < @id_to::uuid
    AND (
        (@only_tasks::boolean AND r.kind <> 'DAG')
        OR (NOT @only_tasks::boolean AND r.is_root)
    )
    AND (sqlc.narg('statuses')::text[] IS NULL OR r.status = ANY((sqlc.narg('statuses')::text[])::v2_olap_run_status[]))
    AND (sqlc.narg('task_version_ids')::uuid[] IS NULL OR r.task_version_id = ANY(sqlc.narg('task_version_ids')::uuid[]))
    AND (sqlc.narg('worker_id')::uuid IS NULL OR r.worker_id = sqlc.narg('worker_id')::uuid)
    AND (sqlc.narg('parent_task_id')::uuid IS NULL OR r.parent_task_id = sqlc.narg('parent_task_id')::uuid)
    AND (sqlc.narg('triggering_event_id')::uuid IS NULL OR r.triggering_event_id = sqlc.narg('triggering_event_id')::uuid)
    AND (sqlc.narg('metadata_all')::jsonb IS NULL OR r.additional_metadata @> sqlc.narg('metadata_all')::jsonb)
    AND (sqlc.narg('metadata_any')::jsonb[] IS NULL OR r.additional_metadata @> ANY(sqlc.narg('metadata_any')::jsonb[]))
    AND (sqlc.narg('idempotency_keys')::text[] IS NULL OR r.idempotency_key = ANY(sqlc.narg('idempotency_keys')::text[]))
    AND NOT (r.id = ANY(@exclude_ids::uuid[]))
ORDER BY
    r.id DESC
LIMIT
    @row_limit::bigint
OFFSET
    @row_offset::bigint;

-- name: CountOLAPRuns :one
-- The total of the list above (include_num_pages): an index-only walk of the window that stops at
-- 20,000 rows, as v1's events count does (sqlcv1 olap.sql, LIMIT 20000). Exact below the cap; at the
-- cap the pager shows 20,000 / limit pages, which is where a pager stops being useful anyway, and
-- the walk is bounded (5 ms against 60 ms for an exact count of a 1M-row window).
SELECT
    count(*)
FROM (
SELECT
    1
FROM
    v2_olap_run r
WHERE
    r.tenant_id = @tenant_id::uuid
    AND r.id >= @id_from::uuid
    AND r.id < @id_to::uuid
    AND (
        (@only_tasks::boolean AND r.kind <> 'DAG')
        OR (NOT @only_tasks::boolean AND r.is_root)
    )
    AND (sqlc.narg('statuses')::text[] IS NULL OR r.status = ANY((sqlc.narg('statuses')::text[])::v2_olap_run_status[]))
    AND (sqlc.narg('task_version_ids')::uuid[] IS NULL OR r.task_version_id = ANY(sqlc.narg('task_version_ids')::uuid[]))
    AND (sqlc.narg('worker_id')::uuid IS NULL OR r.worker_id = sqlc.narg('worker_id')::uuid)
    AND (sqlc.narg('parent_task_id')::uuid IS NULL OR r.parent_task_id = sqlc.narg('parent_task_id')::uuid)
    AND (sqlc.narg('triggering_event_id')::uuid IS NULL OR r.triggering_event_id = sqlc.narg('triggering_event_id')::uuid)
    AND (sqlc.narg('metadata_all')::jsonb IS NULL OR r.additional_metadata @> sqlc.narg('metadata_all')::jsonb)
    AND (sqlc.narg('metadata_any')::jsonb[] IS NULL OR r.additional_metadata @> ANY(sqlc.narg('metadata_any')::jsonb[]))
    AND (sqlc.narg('idempotency_keys')::text[] IS NULL OR r.idempotency_key = ANY(sqlc.narg('idempotency_keys')::text[]))
    AND NOT (r.id = ANY(@exclude_ids::uuid[]))
LIMIT
    20000
) capped;

-- name: ListOLAPRunIDs :many
-- The external ids list: the same filters, every id, newest first (v1 has no limit here either).
SELECT
    r.id
FROM
    v2_olap_run r
WHERE
    r.tenant_id = @tenant_id::uuid
    AND r.id >= @id_from::uuid
    AND r.id < @id_to::uuid
    AND r.is_root
    AND (sqlc.narg('statuses')::text[] IS NULL OR r.status = ANY((sqlc.narg('statuses')::text[])::v2_olap_run_status[]))
    AND (sqlc.narg('task_version_ids')::uuid[] IS NULL OR r.task_version_id = ANY(sqlc.narg('task_version_ids')::uuid[]))
    AND (sqlc.narg('metadata_all')::jsonb IS NULL OR r.additional_metadata @> sqlc.narg('metadata_all')::jsonb)
    AND NOT (r.id = ANY(@exclude_ids::uuid[]))
ORDER BY
    r.id DESC;

-- name: CountOLAPRunsByStatus :many
-- The status metrics: counts by status over a window, the tail's topics excluded and merged by the caller.
SELECT
    r.status,
    count(*) AS count
FROM
    v2_olap_run r
WHERE
    r.tenant_id = @tenant_id::uuid
    AND r.id >= @id_from::uuid
    AND r.id < @id_to::uuid
    AND r.kind <> 'DAG'
    AND (sqlc.narg('task_version_ids')::uuid[] IS NULL OR r.task_version_id = ANY(sqlc.narg('task_version_ids')::uuid[]))
    AND NOT (r.id = ANY(@exclude_ids::uuid[]))
GROUP BY
    r.status;

-- name: CountOLAPRunPoints :many
-- The point metrics: finished runs per bucket by outcome, bucketed on the creation time the id
-- carries (v1 buckets on inserted_at too). One bucket is one id range, so each bucket is two
-- index-only range counts on (tenant_id, status, id) instead of a scan of the window that computes
-- the bucket per row and sorts (170 ms against 830 ms for 24 h of 1M rows; the same at 1 h). The
-- series is aligned to the bucket grid as v1's DATE_BIN, and clipped to [since, until).
SELECT
    b.bucket::timestamptz AS bucket,
    (
        SELECT count(*)
        FROM v2_olap_run r
        WHERE
            r.tenant_id = @tenant_id::uuid
            AND r.status = 'COMPLETED'
            AND r.id >= v2_uuid7_lower_bound(greatest(b.bucket, @since::timestamptz))
            AND r.id < v2_uuid7_lower_bound(least(b.bucket + @bucket_width::interval, @until::timestamptz))
            AND r.kind <> 'DAG'
    ) AS succeeded,
    (
        SELECT count(*)
        FROM v2_olap_run r
        WHERE
            r.tenant_id = @tenant_id::uuid
            AND r.status = 'FAILED'
            AND r.id >= v2_uuid7_lower_bound(greatest(b.bucket, @since::timestamptz))
            AND r.id < v2_uuid7_lower_bound(least(b.bucket + @bucket_width::interval, @until::timestamptz))
            AND r.kind <> 'DAG'
    ) AS failed
FROM
    generate_series(
        date_bin(@bucket_width::interval, @since::timestamptz, TIMESTAMPTZ '1970-01-01 00:00:00+00'),
        @until::timestamptz,
        @bucket_width::interval
    ) AS b(bucket)
WHERE
    b.bucket < @until::timestamptz
ORDER BY
    b.bucket;

-- name: ListOLAPChildren :many
-- A parent's children, oldest first: a DAG run's tasks, the children a fan-out parent nests. A child
-- is created after its parent, so its UUIDv7 is above the parent's: id_from (the smallest parent id)
-- prunes the day partitions before the parents'.
SELECT
    *
FROM
    v2_olap_run
WHERE
    parent_task_id = ANY(@parent_task_ids::uuid[])
    AND tenant_id = @tenant_id::uuid
    AND id >= @id_from::uuid
ORDER BY
    id;

-- name: CountOLAPChildren :many
-- How many children each parent has (the API's numSpawnedChildren).
SELECT
    parent_task_id,
    count(*) AS count
FROM
    v2_olap_run
WHERE
    parent_task_id = ANY(@parent_task_ids::uuid[])
    AND tenant_id = @tenant_id::uuid
    AND id >= @id_from::uuid
GROUP BY
    parent_task_id;

-- name: ListRetainedChunkIDs :many
-- Which of the given chunks still have their Postgres copy: a probe of a dropped chunk's table would
-- abort the batch it rides in.
SELECT
    id
FROM
    v2_stream_chunk
WHERE
    id = ANY(@ids::bigint[])
    AND state IN ('OPEN', 'CLOSING', 'SEALED', 'UPLOADED')
ORDER BY
    id;

-- name: ListOLAPRunsByTriggeringEvents :many
-- The runs the given events triggered: the events list's status summary and triggered runs.
SELECT
    id,
    triggering_event_id,
    status,
    last_event_id
FROM
    v2_olap_run
WHERE
    triggering_event_id = ANY(@event_ids::uuid[])
    AND tenant_id = @tenant_id::uuid
ORDER BY
    id;

-- name: ListStepParents :many
-- The shape of a DAG version: every step row and its parents, for the run details' shape.
SELECT
    s.id AS step_task_version_id,
    s.step_readable_id,
    s.name,
    (
        SELECT array_remove(array_agg(sp.parent_step_task_version_id), NULL)
        FROM v2_task_version_step_parent sp
        WHERE sp.task_version_id = @task_version_id::uuid AND sp.step_task_version_id = s.id
    )::uuid[] AS parent_step_task_version_ids
FROM
    v2_task_version s
WHERE
    s.parent_task_version_id = @task_version_id::uuid
    AND s.deleted_at IS NULL
ORDER BY
    s.created_at;

-- Per-chunk reads of the log for the API (pkg/repository/v2/olap_events.go, ChunkReader): written
-- against the v2_stream_event template and rewritten to one chunk's table, one query per chunk, the
-- chunks of a range read in parallel and merged in Go.

-- name: ListChunksOfPartitionsFrom :many
-- The chunks of the given partitions from a chunk on, oldest first, with the window of time their
-- events were written in (opened_at to closed_at, NULL while open; a writer behind a roll still
-- writes to the previous chunk through the seal grace) and where their rows are: in Postgres (OPEN,
-- CLOSING, SEALED, UPLOADED), in the object store only (COLD_STORAGE), nowhere (EXPIRED). The span of an
-- OLAP row's events is [created_chunk_id - 1, finalized_chunk_id + 1], or every later chunk of its
-- partition while it is live (chunk ids are consecutive within a partition; v2_chunk_partition is
-- the id's high bits).
SELECT
    id,
    partition_id,
    state,
    opened_at,
    closed_at
FROM
    v2_stream_chunk
WHERE
    partition_id = ANY(@partition_ids::smallint[])
    AND id >= @from_chunk_id::bigint
    AND state <> 'PENDING'
ORDER BY
    id;

-- name: ListChunksOfPartitionsSince :many
-- The chunks of the given partitions that may hold an event written since a time: the open ones and
-- those closed after it, newest first. The events list reads the ones whose window overlaps its range.
SELECT
    id,
    partition_id,
    state,
    opened_at,
    closed_at
FROM
    v2_stream_chunk
WHERE
    partition_id = ANY(@partition_ids::smallint[])
    AND state <> 'PENDING'
    AND (closed_at IS NULL OR closed_at >= @since::timestamptz)
ORDER BY
    id DESC;

-- name: ListTriggeringEventIDs :many
-- The events one of whose triggered runs matches one run filter of the events list (workflow_ids or
-- workflow_run_statuses; v1 applies the two independently, so the caller asks once per filter and
-- intersects): the runs of the window through the run table's indexes, as the runs list filters
-- them, the newest events first and capped as the list's total is (a match past the cap is older
-- than any page the cap lets a pager reach). The ids then bound the log read (ReadUserEvents).
SELECT DISTINCT
    r.triggering_event_id
FROM
    v2_olap_run r
WHERE
    r.tenant_id = @tenant_id::uuid
    AND r.id >= @id_from::uuid
    AND r.id < @id_to::uuid
    AND r.triggering_event_id IS NOT NULL
    AND (sqlc.narg('task_version_ids')::uuid[] IS NULL OR r.task_version_id = ANY(sqlc.narg('task_version_ids')::uuid[]))
    AND (sqlc.narg('statuses')::text[] IS NULL OR r.status = ANY((sqlc.narg('statuses')::text[])::v2_olap_run_status[]))
ORDER BY
    r.triggering_event_id DESC
LIMIT
    @row_limit::bigint;

-- name: ReadUserEvents :many
-- A namespace's user events in one chunk whose id (= topic id, a UUIDv7) lies in [topic_from,
-- topic_to), newest first, at most row_limit, headers only. kind is USER_EVENT_RECEIVED; the key and
-- metadata filters read the header, which is JSON (cast to json, not jsonb: jsonb rejects an escaped
-- NUL anywhere in the document, and only the metadata, which ingestion validates, is compared as
-- jsonb). The primary key (tenant_namespace_id, topic_id, id) walked backwards is the access path;
-- the other rows of the range (the namespace's tasks) are filtered out by kind.
SELECT
    e.id,
    e.topic_id,
    e.inserted_at,
    e.header
FROM (
    SELECT
        id,
        topic_id,
        inserted_at,
        substring(payload FROM 5 FOR (get_byte(payload, 0) << 24) | (get_byte(payload, 1) << 16) | (get_byte(payload, 2) << 8) | get_byte(payload, 3))::bytea AS header
    FROM
        v2_stream_event
    WHERE
        tenant_namespace_id = @tenant_namespace_id::bigint
        AND topic_id >= @topic_from::uuid
        AND topic_id < @topic_to::uuid
        AND kind = @kind::smallint
        AND (sqlc.narg('event_ids')::uuid[] IS NULL OR topic_id = ANY(sqlc.narg('event_ids')::uuid[]))
) e
WHERE
    (sqlc.narg('keys')::text[] IS NULL OR convert_from(e.header, 'UTF8')::json ->> 'key' = ANY(sqlc.narg('keys')::text[]))
    AND (sqlc.narg('metadata')::jsonb IS NULL OR (convert_from(e.header, 'UTF8')::json -> 'additional_metadata')::jsonb @> sqlc.narg('metadata')::jsonb)
ORDER BY
    e.topic_id DESC
LIMIT
    @row_limit::integer;

-- name: CountUserEvents :one
-- How many of the above there are, counting at most row_limit (the events list's total is capped as
-- v1's is).
SELECT
    count(*)
FROM (
    SELECT
        1
    FROM (
        SELECT
            topic_id,
            substring(payload FROM 5 FOR (get_byte(payload, 0) << 24) | (get_byte(payload, 1) << 16) | (get_byte(payload, 2) << 8) | get_byte(payload, 3))::bytea AS header
        FROM
            v2_stream_event
        WHERE
            tenant_namespace_id = @tenant_namespace_id::bigint
            AND topic_id >= @topic_from::uuid
            AND topic_id < @topic_to::uuid
            AND kind = @kind::smallint
            AND (sqlc.narg('event_ids')::uuid[] IS NULL OR topic_id = ANY(sqlc.narg('event_ids')::uuid[]))
    ) e
    WHERE
        (sqlc.narg('keys')::text[] IS NULL OR convert_from(e.header, 'UTF8')::json ->> 'key' = ANY(sqlc.narg('keys')::text[]))
        AND (sqlc.narg('metadata')::jsonb IS NULL OR (convert_from(e.header, 'UTF8')::json -> 'additional_metadata')::jsonb @> sqlc.narg('metadata')::jsonb)
    LIMIT
        @row_limit::integer
) capped;
