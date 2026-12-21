-- Task log lines (section 8 of sql/schema/v2.sql, docs/plans/v2-phase1/05b-olap-core.md "Log lines"): the
-- lines a task puts through PutLog, written by the ingest process in best-effort batches (one
-- InsertLogLines per flush of pkg/repository/v2/olap_logs.go) straight into v2_log_line, not
-- projected from the event log. Nothing guards a batch: a replayed batch cannot happen (nothing
-- replays it) and a failed one is dropped. The insert writes the per-minute deltas of section 8 in the same
-- statement; the compactor folds them and the logs point metrics read them.

-- name: GetLogTask :one
-- Where a task's lines go: its namespace, its version (workflow_ids) and its retry count when the
-- SDK does not send one. A task that has finished may still have a last line in flight, so the
-- finalized view is read after the active one.
SELECT
    tenant_namespace_id,
    task_version_id,
    retry_count
FROM (
    SELECT
        t.tenant_namespace_id,
        t.task_version_id,
        t.retry_count,
        0 AS ord
    FROM
        v2_active_runs t
    WHERE
        t.id = @id::uuid
        AND t.tenant_id = @tenant_id::uuid
    UNION ALL
    SELECT
        f.tenant_namespace_id,
        f.task_version_id,
        f.retry_count,
        1 AS ord
    FROM
        v2_finalized_runs f
    WHERE
        f.id = @id::uuid
        AND f.tenant_id = @tenant_id::uuid
) r
ORDER BY
    ord
LIMIT 1;

-- name: ListDAGStepVersions :many
-- The step versions of DAG versions: a workflow filter on the logs names a DAG's version, and its
-- steps' lines carry the step versions.
SELECT
    task_version_id
FROM
    v2_dag_step
WHERE
    dag_task_version_id = ANY(@dag_task_version_ids::uuid[]);

-- name: InsertLogLines :execrows
-- One flush of the log writer: the lines of the batch as parallel arrays (unnest in the select list
-- walks them in lockstep), then the minute deltas of what the insert wrote, grouped per namespace,
-- minute and version, in the same statement. A duplicate id (there are none: the writer mints
-- them) would write no delta. The levels travel as text and the metadata as text or '' for none,
-- since pgx has no codec for the enum array or a jsonb array with NULLs.
WITH inserted AS (
    INSERT INTO v2_log_line (
        tenant_id,
        tenant_namespace_id,
        task_id,
        task_version_id,
        id,
        level,
        message,
        metadata,
        retry_count
    )
    SELECT
        l.tenant_id,
        l.tenant_namespace_id,
        l.task_id,
        l.task_version_id,
        l.id,
        l.level::v2_log_line_level,
        l.message,
        NULLIF(l.metadata, '')::jsonb,
        l.retry_count
    FROM (
        SELECT
            unnest(@tenant_ids::uuid[]) AS tenant_id,
            unnest(@tenant_namespace_ids::bigint[]) AS tenant_namespace_id,
            unnest(@task_ids::uuid[]) AS task_id,
            unnest(@task_version_ids::uuid[]) AS task_version_id,
            unnest(@ids::uuid[]) AS id,
            unnest(@levels::text[]) AS level,
            unnest(@messages::text[]) AS message,
            unnest(@metadatas::text[]) AS metadata,
            unnest(@retry_counts::integer[]) AS retry_count
    ) l
    ON CONFLICT (id) DO NOTHING
    RETURNING tenant_id, tenant_namespace_id, task_version_id, id, level
)
INSERT INTO v2_log_line_minute_delta (tenant_id, tenant_namespace_id, bucket, task_version_id, debug_count, info_count, warn_count, error_count)
SELECT
    tenant_id,
    tenant_namespace_id,
    date_bin('1 minute', v2_uuid7_timestamp(id), TIMESTAMPTZ '1970-01-01 00:00:00+00'),
    task_version_id,
    count(*) FILTER (WHERE level = 'DEBUG'),
    count(*) FILTER (WHERE level = 'INFO'),
    count(*) FILTER (WHERE level = 'WARN'),
    count(*) FILTER (WHERE level = 'ERROR')
FROM
    inserted
GROUP BY
    1, 2, 3, 4;

-- name: ListLogLinesDesc :many
-- A page of lines newest first, v1's filters: since / until are id bounds, every optional filter a
-- nullable argument. One backward walk of (task_id, id) or (tenant_namespace_id, id) per namespace
-- of the tenant, each stopping at the page size (the LATERAL, as ListOLAPRuns), merged and cut.
SELECT
    l.*
FROM
    v2_log_line l
JOIN (
    SELECT
        page.id
    FROM
        unnest(@tenant_namespace_ids::bigint[]) AS ns(id)
    CROSS JOIN LATERAL (
        SELECT
            o.id
        FROM
            v2_log_line o
        WHERE
            o.tenant_namespace_id = ns.id
            AND o.tenant_id = @tenant_id::uuid
            AND o.id >= @id_from::uuid
            AND o.id < @id_to::uuid
            AND (sqlc.narg('task_ids')::uuid[] IS NULL OR o.task_id = ANY(sqlc.narg('task_ids')::uuid[]))
            AND (sqlc.narg('task_version_ids')::uuid[] IS NULL OR o.task_version_id = ANY(sqlc.narg('task_version_ids')::uuid[]))
            AND (sqlc.narg('levels')::text[] IS NULL OR o.level = ANY((sqlc.narg('levels')::text[])::v2_log_line_level[]))
            AND (sqlc.narg('search')::text IS NULL OR o.message ILIKE '%' || sqlc.narg('search')::text || '%')
            AND (sqlc.narg('retry_count')::integer IS NULL OR o.retry_count = sqlc.narg('retry_count')::integer)
        ORDER BY
            o.id DESC
        LIMIT
            @row_limit::bigint
    ) page
    ORDER BY
        page.id DESC
    LIMIT
        @row_limit::bigint
) page ON page.id = l.id
WHERE
    l.tenant_id = @tenant_id::uuid
ORDER BY
    l.id DESC;

-- name: ListLogLinesAsc :many
-- ListLogLinesDesc oldest first (the API's default order, and the task page's).
SELECT
    l.*
FROM
    v2_log_line l
JOIN (
    SELECT
        page.id
    FROM
        unnest(@tenant_namespace_ids::bigint[]) AS ns(id)
    CROSS JOIN LATERAL (
        SELECT
            o.id
        FROM
            v2_log_line o
        WHERE
            o.tenant_namespace_id = ns.id
            AND o.tenant_id = @tenant_id::uuid
            AND o.id >= @id_from::uuid
            AND o.id < @id_to::uuid
            AND (sqlc.narg('task_ids')::uuid[] IS NULL OR o.task_id = ANY(sqlc.narg('task_ids')::uuid[]))
            AND (sqlc.narg('task_version_ids')::uuid[] IS NULL OR o.task_version_id = ANY(sqlc.narg('task_version_ids')::uuid[]))
            AND (sqlc.narg('levels')::text[] IS NULL OR o.level = ANY((sqlc.narg('levels')::text[])::v2_log_line_level[]))
            AND (sqlc.narg('search')::text IS NULL OR o.message ILIKE '%' || sqlc.narg('search')::text || '%')
            AND (sqlc.narg('retry_count')::integer IS NULL OR o.retry_count = sqlc.narg('retry_count')::integer)
        ORDER BY
            o.id ASC
        LIMIT
            @row_limit::bigint
    ) page
    ORDER BY
        page.id ASC
    LIMIT
        @row_limit::bigint
) page ON page.id = l.id
WHERE
    l.tenant_id = @tenant_id::uuid
ORDER BY
    l.id ASC;

-- name: SumLogLineMinutePoints :many
-- The logs point metrics from the aggregate: lines per bucket of bucket_width by level, the minutes
-- re-binned on v1's DATE_BIN grid, the unfolded deltas summed beside the folded rows. Serves the
-- filters the aggregate's key holds (the window, workflow ids as versions); a search or a task
-- filter counts the table instead (CountLogLinePoints). Empty buckets are left out (the handler
-- zero-fills).
SELECT
    date_bin(@bucket_width::interval, a.bucket, TIMESTAMPTZ '1970-01-01 00:00:00+00')::timestamptz AS bucket,
    sum(a.debug_count)::bigint AS debug_count,
    sum(a.info_count)::bigint AS info_count,
    sum(a.warn_count)::bigint AS warn_count,
    sum(a.error_count)::bigint AS error_count
FROM (
    SELECT tenant_id, tenant_namespace_id, bucket, task_version_id, debug_count, info_count, warn_count, error_count
    FROM v2_log_line_minute
    UNION ALL
    SELECT tenant_id, tenant_namespace_id, bucket, task_version_id, debug_count, info_count, warn_count, error_count
    FROM v2_log_line_minute_delta
) a
WHERE
    a.tenant_namespace_id = ANY(@tenant_namespace_ids::bigint[])
    AND a.tenant_id = @tenant_id::uuid
    AND a.bucket >= @since::timestamptz
    AND a.bucket < @until::timestamptz
    AND (sqlc.narg('task_version_ids')::uuid[] IS NULL OR a.task_version_id = ANY(sqlc.narg('task_version_ids')::uuid[]))
GROUP BY
    1
ORDER BY
    1;

-- name: CountLogLinePoints :many
-- The logs point metrics counted from the table, v1's GetLogLinePointMetrics: for a search or a task
-- filter, which the aggregate cannot serve. since / until are id bounds.
SELECT
    date_bin(@bucket_width::interval, v2_uuid7_timestamp(l.id), TIMESTAMPTZ '1970-01-01 00:00:00+00')::timestamptz AS bucket,
    count(*) FILTER (WHERE l.level = 'DEBUG')::bigint AS debug_count,
    count(*) FILTER (WHERE l.level = 'INFO')::bigint AS info_count,
    count(*) FILTER (WHERE l.level = 'WARN')::bigint AS warn_count,
    count(*) FILTER (WHERE l.level = 'ERROR')::bigint AS error_count
FROM
    v2_log_line l
WHERE
    l.tenant_namespace_id = ANY(@tenant_namespace_ids::bigint[])
    AND l.tenant_id = @tenant_id::uuid
    AND l.id >= @id_from::uuid
    AND l.id < @id_to::uuid
    AND (sqlc.narg('task_ids')::uuid[] IS NULL OR l.task_id = ANY(sqlc.narg('task_ids')::uuid[]))
    AND (sqlc.narg('task_version_ids')::uuid[] IS NULL OR l.task_version_id = ANY(sqlc.narg('task_version_ids')::uuid[]))
    AND (sqlc.narg('levels')::text[] IS NULL OR l.level = ANY((sqlc.narg('levels')::text[])::v2_log_line_level[]))
    AND (sqlc.narg('search')::text IS NULL OR l.message ILIKE '%' || sqlc.narg('search')::text || '%')
GROUP BY
    1
ORDER BY
    1;

-- Compaction and retention of the log aggregate (OLAPRepository.CompactMinuteDeltas,
-- MaintainPartitions), the run aggregate's statements over the log tables.

-- name: GetLogLineAggregateRetainedFrom :one
-- The first day v2_log_line_minute has a partition for: a delta below it belongs to a dropped day
-- and is discarded by the fold; a read clamps its window to it. NULL when there is no partition yet.
SELECT
    min(to_date(substring(p.partition_name, '_(\d{8})$'), 'YYYYMMDD'))::timestamptz AS retained_from
FROM
    get_v2_partitions_before_date('v2_log_line_minute', 'infinity'::date) AS p;

-- name: DeleteLogLineMinuteDeltasBefore :execrows
DELETE FROM v2_log_line_minute_delta
WHERE
    bucket < @before::timestamptz;

-- name: CompactLogLineMinuteDeltas :one
-- CompactOLAPRunMinuteDeltas for the log aggregate: the oldest batch_size deltas folded into
-- v2_log_line_minute and deleted in one statement, one row per key, keys below retained_from
-- discarded, the keys visited in one order.
WITH claimed AS (
    DELETE FROM v2_log_line_minute_delta
    WHERE id IN (
        SELECT id
        FROM v2_log_line_minute_delta
        ORDER BY id
        LIMIT @batch_size::integer
        FOR UPDATE SKIP LOCKED
    )
    RETURNING tenant_id, tenant_namespace_id, bucket, task_version_id, debug_count, info_count, warn_count, error_count
), folded AS (
    INSERT INTO v2_log_line_minute AS a (tenant_id, tenant_namespace_id, bucket, task_version_id, debug_count, info_count, warn_count, error_count)
    SELECT
        tenant_id,
        tenant_namespace_id,
        bucket,
        task_version_id,
        sum(debug_count),
        sum(info_count),
        sum(warn_count),
        sum(error_count)
    FROM
        claimed
    WHERE
        bucket >= @retained_from::timestamptz
    GROUP BY
        tenant_id, tenant_namespace_id, bucket, task_version_id
    ORDER BY
        tenant_namespace_id, bucket, task_version_id
    ON CONFLICT (tenant_namespace_id, bucket, task_version_id) DO UPDATE SET
        debug_count = a.debug_count + EXCLUDED.debug_count,
        info_count = a.info_count + EXCLUDED.info_count,
        warn_count = a.warn_count + EXCLUDED.warn_count,
        error_count = a.error_count + EXCLUDED.error_count
)
SELECT
    count(*)::bigint AS claimed
FROM
    claimed;
