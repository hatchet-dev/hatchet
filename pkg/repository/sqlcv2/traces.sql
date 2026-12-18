-- The trace tables of section 9 of sql/schema/v2.sql: the spans the SDKs export to the engine's OTLP
-- endpoint and the engine's own lifecycle spans, which the OLAP writer derives from the log after
-- each batch it applies (pkg/repository/v2/olap_traces.go), and the lookup from a run id to its
-- trace. Writes are best effort: a span's primary key is the conflict, a lookup row's too, and
-- nothing is pointer-guarded (a replayed batch writes the same rows). The API reads a run's trace
-- through the lookup (the highest attempt's newest trace), then the trace's spans by start time.

-- name: InsertOTelSpans :exec
WITH inputs AS (
    SELECT
        unnest(@tenant_ids::uuid[]) AS tenant_id,
        unnest(@trace_ids::bytea[]) AS trace_id,
        unnest(@span_ids::bytea[]) AS span_id,
        unnest(@parent_span_ids::bytea[]) AS parent_span_id,
        unnest(@names::text[]) AS name,
        unnest(CAST(@kinds::text[] AS v2_otel_span_kind[])) AS kind,
        unnest(@service_names::text[]) AS service_name,
        unnest(CAST(@status_codes::text[] AS v2_otel_status_code[])) AS status_code,
        unnest(@status_messages::text[]) AS status_message,
        unnest(@durations_ns::bigint[]) AS duration_ns,
        unnest(@resource_attributes::jsonb[]) AS resource_attributes,
        unnest(@span_attributes::jsonb[]) AS span_attributes,
        unnest(@scope_names::text[]) AS scope_name,
        unnest(@scope_versions::text[]) AS scope_version,
        unnest(@run_ids::uuid[]) AS run_id,
        unnest(@workflow_run_ids::uuid[]) AS workflow_run_id,
        unnest(@attempts::integer[]) AS attempt,
        unnest(@start_times::timestamptz[]) AS start_time
)
INSERT INTO v2_otel_span (
    tenant_id,
    trace_id,
    span_id,
    parent_span_id,
    name,
    kind,
    service_name,
    status_code,
    status_message,
    duration_ns,
    resource_attributes,
    span_attributes,
    scope_name,
    scope_version,
    run_id,
    workflow_run_id,
    attempt,
    start_time
)
SELECT
    tenant_id,
    trace_id,
    span_id,
    NULLIF(parent_span_id, ''::bytea),
    name,
    kind,
    service_name,
    status_code,
    NULLIF(status_message, ''),
    duration_ns,
    NULLIF(resource_attributes, '{}'::jsonb),
    NULLIF(span_attributes, '{}'::jsonb),
    NULLIF(scope_name, ''),
    NULLIF(scope_version, ''),
    NULLIF(run_id, '00000000-0000-0000-0000-000000000000'::uuid),
    NULLIF(workflow_run_id, '00000000-0000-0000-0000-000000000000'::uuid),
    attempt,
    start_time
FROM
    inputs
ORDER BY
    tenant_id, trace_id, start_time, span_id
ON CONFLICT (tenant_id, trace_id, start_time, span_id) DO NOTHING;

-- name: InsertOTelTraceLookups :exec
WITH inputs AS (
    SELECT
        unnest(@tenant_ids::uuid[]) AS tenant_id,
        unnest(@run_ids::uuid[]) AS run_id,
        unnest(@attempts::integer[]) AS attempt,
        unnest(@trace_ids::bytea[]) AS trace_id,
        unnest(@start_times::timestamptz[]) AS start_time
)
INSERT INTO v2_otel_trace_lookup (
    tenant_id,
    run_id,
    attempt,
    trace_id,
    start_time
)
SELECT
    tenant_id,
    run_id,
    attempt,
    trace_id,
    start_time
FROM
    inputs
ORDER BY
    run_id, attempt, trace_id
ON CONFLICT (run_id, attempt, trace_id) DO NOTHING;

-- name: LookUpOTelTrace :one
-- A run's trace: the highest attempt's, the newest when an attempt named several.
SELECT
    trace_id
FROM
    v2_otel_trace_lookup
WHERE
    run_id = @run_id::uuid
    AND tenant_id = @tenant_id::uuid
ORDER BY
    attempt DESC, start_time DESC
LIMIT 1;

-- name: ListOTelTraceLookupsByRunIDs :many
-- The traces the given runs are known in: the writer resolves a lifecycle span's trace through the
-- run's root span, which named it first.
SELECT
    run_id,
    attempt,
    trace_id,
    start_time
FROM
    v2_otel_trace_lookup
WHERE
    tenant_id = @tenant_id::uuid
    AND run_id = ANY(@run_ids::uuid[])
ORDER BY
    run_id, attempt, start_time;

-- name: ListOTelSpansByTrace :many
SELECT
    *
FROM
    v2_otel_span
WHERE
    tenant_id = @tenant_id::uuid
    AND trace_id = @trace_id::bytea
ORDER BY
    start_time ASC
OFFSET COALESCE(sqlc.narg('span_offset')::bigint, 0)
LIMIT COALESCE(sqlc.narg('span_limit')::bigint, 1000);

-- name: GetOTelRetainedFrom :one
-- The first day each trace table has a partition for: a span or a lookup row before it belongs to
-- a dropped day (or predates the tables) and is skipped, as the writer skips the events of such runs.
-- NULL when a table has no partition yet.
SELECT
    (SELECT min(to_date(substring(p.partition_name, '_(\d{8})$'), 'YYYYMMDD'))::timestamptz FROM get_v2_partitions_before_date('v2_otel_span', 'infinity'::date) AS p) AS span_from,
    (SELECT min(to_date(substring(p.partition_name, '_(\d{8})$'), 'YYYYMMDD'))::timestamptz FROM get_v2_partitions_before_date('v2_otel_trace_lookup', 'infinity'::date) AS p) AS lookup_from;
