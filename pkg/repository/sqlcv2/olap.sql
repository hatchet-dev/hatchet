-- The OLAP read tables of section 5b (docs/plans/v2-phase1/05b-olap-core.md): the writes of the
-- controllers' OLAP process, one pipelined batch per namespace batch of the follower, and the reads
-- of the GET and LIST endpoints. Every write is guarded by the row's pointer (last_event_id below the
-- event applied; an event row's insert by its primary key), so a batch replayed after a crash is a
-- no-op. The not-yet-projected tail of the log is read with tail.sql's cursor read on the chunk
-- tables and merged in Go (pkg/repository/v2/olap_read.go, olap_events.go). The run row holds the
-- search columns and the two timestamps: the display name, error, attempt and root a listed row
-- shows are joined from v2_task_version and the task's lifecycle headers in the log
-- (ReadTopicLifecycle), one pipelined batch per page. The event row holds the search columns and the
-- locator of its one log row, whose header (webhook name, scope) and body are read by primary key.
--
-- The continuous aggregates (section 7 of sql/schema/v2.sql): every statement below that inserts a run row
-- or changes its status writes the change to v2_olap_run_minute_delta (the runs of a creation minute
-- by their current status) and the transition to v2_olap_run_event_minute_delta (how many runs of a
-- creation minute entered each status, plus-one only, task rows only) in the same statement, from
-- what the statement actually did (the insert's RETURNING row; the row's status read under lock
-- before the update against the status the update returns), so a replay or a guarded no-op writes
-- nothing; InsertOLAPEvent writes the user event's minute to v2_olap_event_minute_delta the same
-- way. The compactor (CompactOLAP*MinuteDeltas) folds each delta table into its aggregate; the
-- metrics read the two with UNION ALL and merge the tail in Go, counting the rows that are not a
-- DAG's step (a DAG of n steps counts 1, as in v1); the usage readers (SumOLAPRunEventMinutes,
-- SumOLAPEventMinutes, SumOLAPStreamBytesMinutes) read the two over whole minutes without the tail.
-- Retention (ListOLAPPartitionsBefore and the DDL in olap_partitions.go) drops the day partitions
-- of the six tables together, and with them the day's task log lines and their aggregate (logs.sql,
-- section 8).

-- name: InsertOLAPRun :batchexec
-- Projection of TASK_CREATED. A new row enters the status aggregate as QUEUED in the minute of its
-- creation, under its step flag (a DAG's step is a row the metrics leave out; the readers count
-- WHERE NOT is_step), and a task row (NOT is_dag) enters the transition aggregate with one queued
-- transition. A row that exists is one of two things: a replay of the batch (the event is at or
-- below the row's pointer), which changes nothing and writes no delta; or a durable replay, which
-- re-creates the task on its topic with a new TASK_CREATED above the pointer: the row restarts as
-- QUEUED with its final fields cleared (its next final event applies again), the status aggregate
-- moves it from its status back to queued, the transition aggregate counts one more queued
-- transition. `before` locks the row, as the lifecycle statements do, and both the insert and the
-- restart are written against it (the insert WHERE NOT EXISTS, the restart a join) rather than as
-- one ON CONFLICT upsert, because the CTEs of a statement run in no set order and a FOR UPDATE that
-- runs after the upsert skips the row the statement itself changed, so the old status went
-- unsubtracted. A concurrent writer inserting the same row (a predecessor's late batch) hits the
-- insert's DO NOTHING; the other writer's row is the one.
WITH before AS (
    SELECT tenant_id, tenant_namespace_id, id, task_version_id, is_step, is_dag, status, last_event_id
    FROM v2_olap_run
    WHERE id = @id::uuid
    FOR UPDATE
), inserted AS (
    INSERT INTO v2_olap_run (
        tenant_id,
        tenant_namespace_id,
        last_event_id,
        created_chunk_id,
        id,
        task_version_id,
        is_dag,
        is_step,
        is_durable,
        is_root,
        status,
        parent_task_id,
        triggering_event_id,
        created_event_id,
        idempotency_key,
        additional_metadata
    )
    SELECT
        @tenant_id::uuid,
        @tenant_namespace_id::bigint,
        @event_id::bigint,
        @chunk_id::bigint,
        @id::uuid,
        @task_version_id::uuid,
        @is_dag::boolean,
        @is_step::boolean,
        @is_durable::boolean,
        @is_root::boolean,
        'QUEUED',
        sqlc.narg('parent_task_id')::uuid,
        sqlc.narg('triggering_event_id')::uuid,
        @event_id::bigint,
        sqlc.narg('idempotency_key')::text,
        sqlc.narg('additional_metadata')::jsonb
    WHERE
        NOT EXISTS (SELECT 1 FROM before)
    ON CONFLICT (id) DO NOTHING
    RETURNING tenant_id, tenant_namespace_id, id, task_version_id, is_step, is_dag
), restarted AS (
    UPDATE
        v2_olap_run r
    SET
        status = 'QUEUED',
        worker_id = NULL,
        finalized_event_id = NULL,
        finalized_chunk_id = NULL,
        finished_at = NULL,
        last_event_id = @event_id::bigint
    FROM
        before b
    WHERE
        r.id = b.id
        AND b.last_event_id < @event_id::bigint
    RETURNING r.tenant_id, r.tenant_namespace_id, r.id, r.task_version_id, r.is_step, r.is_dag, b.status AS old_status
), entered AS (
    SELECT tenant_id, tenant_namespace_id, id, task_version_id, is_step, is_dag, NULL::v2_olap_run_status AS old_status
    FROM inserted
    UNION ALL
    SELECT tenant_id, tenant_namespace_id, id, task_version_id, is_step, is_dag, old_status
    FROM restarted
), status_delta AS (
    INSERT INTO v2_olap_run_minute_delta (tenant_id, tenant_namespace_id, bucket, task_version_id, is_step, queued_count, running_count, completed_count, failed_count, cancelled_count, evicted_count)
    SELECT
        tenant_id,
        tenant_namespace_id,
        date_bin('1 minute', v2_uuid7_timestamp(id), TIMESTAMPTZ '1970-01-01 00:00:00+00'),
        task_version_id,
        is_step,
        1 - COALESCE((old_status = 'QUEUED')::integer, 0),
        -COALESCE((old_status = 'RUNNING')::integer, 0),
        -COALESCE((old_status = 'COMPLETED')::integer, 0),
        -COALESCE((old_status = 'FAILED')::integer, 0),
        -COALESCE((old_status = 'CANCELLED')::integer, 0),
        -COALESCE((old_status = 'EVICTED')::integer, 0)
    FROM
        entered
    WHERE
        old_status IS NULL
        OR old_status <> 'QUEUED'
)
INSERT INTO v2_olap_run_event_minute_delta (tenant_id, tenant_namespace_id, bucket, task_version_id, is_step, queued_count)
SELECT
    tenant_id,
    tenant_namespace_id,
    date_bin('1 minute', v2_uuid7_timestamp(id), TIMESTAMPTZ '1970-01-01 00:00:00+00'),
    task_version_id,
    is_step,
    1
FROM
    entered
WHERE
    NOT is_dag;

-- The lifecycle updates below are order-independent and idempotent (Codex, 2026-12-11): a wake-up can
-- deliver a task's completion before its assignment, so the status, the worker and the pointer move
-- only for an event above the row's pointer, while started_at, which the earliest start owns, is
-- filled whatever the order (LEAST), and a replayed or late event is a no-op.
--
-- Each one is four parts of one statement: `before` locks the row and reads its status (the lock
-- comes first so that, under a concurrent writer such as a predecessor's late batch, the status it
-- reports is the one this update replaces: without the lock the same transition applied twice
-- concurrently was counted twice), `updated` is the guarded update joined to `before` and returns
-- the new status, `status_delta` writes -1 under the old status and +1 under the new one to the
-- status aggregate's deltas when they differ (a data-modifying CTE runs whether or not it is
-- read), and the statement's own insert writes +1 under the new status to the transition
-- aggregate's deltas for a task row (NOT is_dag). A statement whose guard changes nothing writes
-- no delta.

-- name: UpdateOLAPRunAssigned :batchexec
-- Projection of TASK_ASSIGNED: the task is on its way to a worker (v1 reads ASSIGNED as RUNNING).
WITH before AS (
    SELECT tenant_id, tenant_namespace_id, id, task_version_id, is_step, is_dag, status
    FROM v2_olap_run
    WHERE id = @id::uuid
    FOR UPDATE
), updated AS (
    UPDATE
        v2_olap_run r
    SET
        status = CASE WHEN r.last_event_id < @event_id::bigint THEN 'RUNNING'::v2_olap_run_status ELSE r.status END,
        worker_id = CASE WHEN r.last_event_id < @event_id::bigint THEN @worker_id::uuid ELSE COALESCE(r.worker_id, @worker_id::uuid) END,
        last_event_id = GREATEST(r.last_event_id, @event_id::bigint)
    FROM
        before b
    WHERE
        r.id = b.id
    RETURNING r.status
), status_delta AS (
    INSERT INTO v2_olap_run_minute_delta (tenant_id, tenant_namespace_id, bucket, task_version_id, is_step, queued_count, running_count, completed_count, failed_count, cancelled_count, evicted_count)
    SELECT
        b.tenant_id,
        b.tenant_namespace_id,
        date_bin('1 minute', v2_uuid7_timestamp(b.id), TIMESTAMPTZ '1970-01-01 00:00:00+00'),
        b.task_version_id,
        b.is_step,
        (u.status = 'QUEUED')::integer - (b.status = 'QUEUED')::integer,
        (u.status = 'RUNNING')::integer - (b.status = 'RUNNING')::integer,
        (u.status = 'COMPLETED')::integer - (b.status = 'COMPLETED')::integer,
        (u.status = 'FAILED')::integer - (b.status = 'FAILED')::integer,
        (u.status = 'CANCELLED')::integer - (b.status = 'CANCELLED')::integer,
        (u.status = 'EVICTED')::integer - (b.status = 'EVICTED')::integer
    FROM
        before b,
        updated u
    WHERE
        b.status <> u.status
)
INSERT INTO v2_olap_run_event_minute_delta (tenant_id, tenant_namespace_id, bucket, task_version_id, is_step, queued_count, running_count, completed_count, failed_count, cancelled_count, evicted_count)
SELECT
    b.tenant_id,
    b.tenant_namespace_id,
    date_bin('1 minute', v2_uuid7_timestamp(b.id), TIMESTAMPTZ '1970-01-01 00:00:00+00'),
    b.task_version_id,
    b.is_step,
    (u.status = 'QUEUED')::integer,
    (u.status = 'RUNNING')::integer,
    (u.status = 'COMPLETED')::integer,
    (u.status = 'FAILED')::integer,
    (u.status = 'CANCELLED')::integer,
    (u.status = 'EVICTED')::integer
FROM
    before b,
    updated u
WHERE
    b.status <> u.status
    AND NOT b.is_dag;

-- name: UpdateOLAPRunStarted :batchexec
-- Projection of TASK_STARTED.
WITH before AS (
    SELECT tenant_id, tenant_namespace_id, id, task_version_id, is_step, is_dag, status
    FROM v2_olap_run
    WHERE id = @id::uuid
    FOR UPDATE
), updated AS (
    UPDATE
        v2_olap_run r
    SET
        status = CASE WHEN r.last_event_id < @event_id::bigint THEN 'RUNNING'::v2_olap_run_status ELSE r.status END,
        started_at = LEAST(r.started_at, @at::timestamptz),
        last_event_id = GREATEST(r.last_event_id, @event_id::bigint)
    FROM
        before b
    WHERE
        r.id = b.id
    RETURNING r.status
), status_delta AS (
    INSERT INTO v2_olap_run_minute_delta (tenant_id, tenant_namespace_id, bucket, task_version_id, is_step, queued_count, running_count, completed_count, failed_count, cancelled_count, evicted_count)
    SELECT
        b.tenant_id,
        b.tenant_namespace_id,
        date_bin('1 minute', v2_uuid7_timestamp(b.id), TIMESTAMPTZ '1970-01-01 00:00:00+00'),
        b.task_version_id,
        b.is_step,
        (u.status = 'QUEUED')::integer - (b.status = 'QUEUED')::integer,
        (u.status = 'RUNNING')::integer - (b.status = 'RUNNING')::integer,
        (u.status = 'COMPLETED')::integer - (b.status = 'COMPLETED')::integer,
        (u.status = 'FAILED')::integer - (b.status = 'FAILED')::integer,
        (u.status = 'CANCELLED')::integer - (b.status = 'CANCELLED')::integer,
        (u.status = 'EVICTED')::integer - (b.status = 'EVICTED')::integer
    FROM
        before b,
        updated u
    WHERE
        b.status <> u.status
)
INSERT INTO v2_olap_run_event_minute_delta (tenant_id, tenant_namespace_id, bucket, task_version_id, is_step, queued_count, running_count, completed_count, failed_count, cancelled_count, evicted_count)
SELECT
    b.tenant_id,
    b.tenant_namespace_id,
    date_bin('1 minute', v2_uuid7_timestamp(b.id), TIMESTAMPTZ '1970-01-01 00:00:00+00'),
    b.task_version_id,
    b.is_step,
    (u.status = 'QUEUED')::integer,
    (u.status = 'RUNNING')::integer,
    (u.status = 'COMPLETED')::integer,
    (u.status = 'FAILED')::integer,
    (u.status = 'CANCELLED')::integer,
    (u.status = 'EVICTED')::integer
FROM
    before b,
    updated u
WHERE
    b.status <> u.status
    AND NOT b.is_dag;

-- name: UpdateOLAPRunFinal :batchexec
-- Projection of TASK_COMPLETED, TASK_FAILED, TASK_CANCELLED and TASK_SKIPPED: the final event is
-- where the output and the error are. A final event is the last of its generation's lifecycle, so it
-- is above every pointer an event of its generation can leave (a completion delivered before its
-- assignment applies, and the assignment behind it is the no-op); a final below the pointer is a
-- previous generation's, arriving after a durable replay's restart, and a no-op too.
WITH before AS (
    SELECT tenant_id, tenant_namespace_id, id, task_version_id, is_step, is_dag, status
    FROM v2_olap_run
    WHERE id = @id::uuid
    FOR UPDATE
), updated AS (
    UPDATE
        v2_olap_run r
    SET
        status = @status::v2_olap_run_status,
        finished_at = @at::timestamptz,
        finalized_event_id = @event_id::bigint,
        finalized_chunk_id = @chunk_id::bigint,
        last_event_id = @event_id::bigint
    FROM
        before b
    WHERE
        r.id = b.id
        AND r.last_event_id < @event_id::bigint
    RETURNING r.status
), status_delta AS (
    INSERT INTO v2_olap_run_minute_delta (tenant_id, tenant_namespace_id, bucket, task_version_id, is_step, queued_count, running_count, completed_count, failed_count, cancelled_count, evicted_count)
    SELECT
        b.tenant_id,
        b.tenant_namespace_id,
        date_bin('1 minute', v2_uuid7_timestamp(b.id), TIMESTAMPTZ '1970-01-01 00:00:00+00'),
        b.task_version_id,
        b.is_step,
        (u.status = 'QUEUED')::integer - (b.status = 'QUEUED')::integer,
        (u.status = 'RUNNING')::integer - (b.status = 'RUNNING')::integer,
        (u.status = 'COMPLETED')::integer - (b.status = 'COMPLETED')::integer,
        (u.status = 'FAILED')::integer - (b.status = 'FAILED')::integer,
        (u.status = 'CANCELLED')::integer - (b.status = 'CANCELLED')::integer,
        (u.status = 'EVICTED')::integer - (b.status = 'EVICTED')::integer
    FROM
        before b,
        updated u
    WHERE
        b.status <> u.status
)
INSERT INTO v2_olap_run_event_minute_delta (tenant_id, tenant_namespace_id, bucket, task_version_id, is_step, queued_count, running_count, completed_count, failed_count, cancelled_count, evicted_count)
SELECT
    b.tenant_id,
    b.tenant_namespace_id,
    date_bin('1 minute', v2_uuid7_timestamp(b.id), TIMESTAMPTZ '1970-01-01 00:00:00+00'),
    b.task_version_id,
    b.is_step,
    (u.status = 'QUEUED')::integer,
    (u.status = 'RUNNING')::integer,
    (u.status = 'COMPLETED')::integer,
    (u.status = 'FAILED')::integer,
    (u.status = 'CANCELLED')::integer,
    (u.status = 'EVICTED')::integer
FROM
    before b,
    updated u
WHERE
    b.status <> u.status
    AND NOT b.is_dag;

-- name: UpdateOLAPRunRequeued :batchexec
-- Projection of TASK_REQUEUED: back in the queue on the next attempt, no worker (a retry, or the
-- restore of an evicted durable task).
WITH before AS (
    SELECT tenant_id, tenant_namespace_id, id, task_version_id, is_step, is_dag, status
    FROM v2_olap_run
    WHERE id = @id::uuid
    FOR UPDATE
), updated AS (
    UPDATE
        v2_olap_run r
    SET
        status = CASE WHEN r.last_event_id < @event_id::bigint THEN 'QUEUED'::v2_olap_run_status ELSE r.status END,
        worker_id = CASE WHEN r.last_event_id < @event_id::bigint THEN NULL ELSE r.worker_id END,
        last_event_id = GREATEST(r.last_event_id, @event_id::bigint)
    FROM
        before b
    WHERE
        r.id = b.id
    RETURNING r.status
), status_delta AS (
    INSERT INTO v2_olap_run_minute_delta (tenant_id, tenant_namespace_id, bucket, task_version_id, is_step, queued_count, running_count, completed_count, failed_count, cancelled_count, evicted_count)
    SELECT
        b.tenant_id,
        b.tenant_namespace_id,
        date_bin('1 minute', v2_uuid7_timestamp(b.id), TIMESTAMPTZ '1970-01-01 00:00:00+00'),
        b.task_version_id,
        b.is_step,
        (u.status = 'QUEUED')::integer - (b.status = 'QUEUED')::integer,
        (u.status = 'RUNNING')::integer - (b.status = 'RUNNING')::integer,
        (u.status = 'COMPLETED')::integer - (b.status = 'COMPLETED')::integer,
        (u.status = 'FAILED')::integer - (b.status = 'FAILED')::integer,
        (u.status = 'CANCELLED')::integer - (b.status = 'CANCELLED')::integer,
        (u.status = 'EVICTED')::integer - (b.status = 'EVICTED')::integer
    FROM
        before b,
        updated u
    WHERE
        b.status <> u.status
)
INSERT INTO v2_olap_run_event_minute_delta (tenant_id, tenant_namespace_id, bucket, task_version_id, is_step, queued_count, running_count, completed_count, failed_count, cancelled_count, evicted_count)
SELECT
    b.tenant_id,
    b.tenant_namespace_id,
    date_bin('1 minute', v2_uuid7_timestamp(b.id), TIMESTAMPTZ '1970-01-01 00:00:00+00'),
    b.task_version_id,
    b.is_step,
    (u.status = 'QUEUED')::integer,
    (u.status = 'RUNNING')::integer,
    (u.status = 'COMPLETED')::integer,
    (u.status = 'FAILED')::integer,
    (u.status = 'CANCELLED')::integer,
    (u.status = 'EVICTED')::integer
FROM
    before b,
    updated u
WHERE
    b.status <> u.status
    AND NOT b.is_dag;

-- name: UpdateOLAPRunEvicted :batchexec
-- Projection of TASK_EVICTED: the durable task's worker gave it up while it waits. The task reads
-- EVICTED, counted apart from QUEUED and RUNNING as v1 counts it (evicted_count on both aggregates);
-- the API tells its clients RUNNING with isEvicted. The worker stays on the row until the restore's
-- TASK_REQUEUED (reason evicted) clears it and reads QUEUED again.
WITH before AS (
    SELECT tenant_id, tenant_namespace_id, id, task_version_id, is_step, is_dag, status
    FROM v2_olap_run
    WHERE id = @id::uuid
    FOR UPDATE
), updated AS (
    UPDATE
        v2_olap_run r
    SET
        status = CASE WHEN r.last_event_id < @event_id::bigint THEN 'EVICTED'::v2_olap_run_status ELSE r.status END,
        last_event_id = GREATEST(r.last_event_id, @event_id::bigint)
    FROM
        before b
    WHERE
        r.id = b.id
    RETURNING r.status
), status_delta AS (
    INSERT INTO v2_olap_run_minute_delta (tenant_id, tenant_namespace_id, bucket, task_version_id, is_step, queued_count, running_count, completed_count, failed_count, cancelled_count, evicted_count)
    SELECT
        b.tenant_id,
        b.tenant_namespace_id,
        date_bin('1 minute', v2_uuid7_timestamp(b.id), TIMESTAMPTZ '1970-01-01 00:00:00+00'),
        b.task_version_id,
        b.is_step,
        (u.status = 'QUEUED')::integer - (b.status = 'QUEUED')::integer,
        (u.status = 'RUNNING')::integer - (b.status = 'RUNNING')::integer,
        (u.status = 'COMPLETED')::integer - (b.status = 'COMPLETED')::integer,
        (u.status = 'FAILED')::integer - (b.status = 'FAILED')::integer,
        (u.status = 'CANCELLED')::integer - (b.status = 'CANCELLED')::integer,
        (u.status = 'EVICTED')::integer - (b.status = 'EVICTED')::integer
    FROM
        before b,
        updated u
    WHERE
        b.status <> u.status
)
INSERT INTO v2_olap_run_event_minute_delta (tenant_id, tenant_namespace_id, bucket, task_version_id, is_step, queued_count, running_count, completed_count, failed_count, cancelled_count, evicted_count)
SELECT
    b.tenant_id,
    b.tenant_namespace_id,
    date_bin('1 minute', v2_uuid7_timestamp(b.id), TIMESTAMPTZ '1970-01-01 00:00:00+00'),
    b.task_version_id,
    b.is_step,
    (u.status = 'QUEUED')::integer,
    (u.status = 'RUNNING')::integer,
    (u.status = 'COMPLETED')::integer,
    (u.status = 'FAILED')::integer,
    (u.status = 'CANCELLED')::integer,
    (u.status = 'EVICTED')::integer
FROM
    before b,
    updated u
WHERE
    b.status <> u.status
    AND NOT b.is_dag;

-- name: InsertOLAPEvent :batchexec
-- Projection of USER_EVENT_RECEIVED: the event is a topic of one event, so the row's pointer is the
-- event's own log id and, with chunk_id, the primary key of its header and body. The push wrote the
-- row already (log.sql InsertOlapEvent, with its delta), so the conflict is the rule and writes no
-- delta; a row the push did not write (a log replayed from before it did) is one event in the
-- minute of its creation.
WITH inserted AS (
    INSERT INTO v2_olap_event (
        tenant_id,
        tenant_namespace_id,
        last_event_id,
        chunk_id,
        id,
        key,
        scope,
        additional_metadata
    ) VALUES (
        @tenant_id::uuid,
        @tenant_namespace_id::bigint,
        @event_id::bigint,
        @chunk_id::bigint,
        @id::uuid,
        @key::text,
        sqlc.narg('scope')::text,
        sqlc.narg('additional_metadata')::jsonb
    ) ON CONFLICT (id) DO NOTHING
    RETURNING tenant_id, tenant_namespace_id, id
)
INSERT INTO v2_olap_event_minute_delta (tenant_id, tenant_namespace_id, bucket, event_count)
SELECT
    tenant_id,
    tenant_namespace_id,
    date_bin('1 minute', v2_uuid7_timestamp(id), TIMESTAMPTZ '1970-01-01 00:00:00+00'),
    1
FROM
    inserted;

-- name: ListExistingOLAPRuns :many
-- Which of a batch's tasks already have a row: a lifecycle event of a task without one waits for its
-- TASK_CREATED (or predates this writer's start and is dropped).
SELECT
    id
FROM
    v2_olap_run
WHERE
    id = ANY(@ids::uuid[]);

-- name: CreateOLAPPartitions :one
-- The day partitions of the OLAP tables, beside the finalized view's; the run rows are updated a
-- few times each and the aggregate rows on every compaction of their minute (the stream bytes on
-- every flush), so their partitions keep room for the updates; an event row, a log line, a span and a
-- trace lookup row never are. An aggregate's day is its rows' (a run's or a line's bucket is in the
-- day its id falls in); a span's day is its start time's, a lookup row's the run id's. Each function
-- returns 1 when this call created the partition, 0 when it existed.
SELECT
    create_v2_uuid7_range_partition('v2_olap_run', @target_date::date, 70)::integer AS run_created,
    create_v2_uuid7_range_partition('v2_olap_event', @target_date::date)::integer AS event_created,
    create_v2_range_partition('v2_olap_run_minute', @target_date::date, 70)::integer AS minute_created,
    create_v2_range_partition('v2_olap_run_event_minute', @target_date::date, 70)::integer AS run_event_minute_created,
    create_v2_range_partition('v2_olap_event_minute', @target_date::date, 70)::integer AS event_minute_created,
    create_v2_range_partition('v2_olap_stream_bytes_minute', @target_date::date, 70)::integer AS stream_bytes_minute_created,
    create_v2_uuid7_range_partition('v2_log_line', @target_date::date)::integer AS log_created,
    create_v2_range_partition('v2_log_line_minute', @target_date::date, 70)::integer AS log_minute_created,
    create_v2_range_partition('v2_otel_span', @target_date::date)::integer AS span_created,
    create_v2_uuid7_range_partition('v2_otel_trace_lookup', @target_date::date)::integer AS trace_lookup_created;

-- name: ListOLAPPartitionsBefore :many
-- Retention: the day partitions of the OLAP tables, the log tables and the trace tables whose day
-- ended at or before the date, by day, a day's in the order aggregates (run, run event, user event,
-- stream bytes), run, event, log aggregate, log, spans, trace lookups, so that a pass that stops
-- short leaves a day of rows (runs, events or lines) without its counts (uncounted until the next
-- pass) rather than a day of counts without its rows, and a day of spans without their lookups rather
-- than lookups that name no span; then, detached, the day tables a previous pass detached and did not
-- get to drop (they are not in pg_inherits any more, whatever their day).
WITH t AS (
    SELECT parent_table, ord
    FROM unnest(ARRAY['v2_olap_run_minute', 'v2_olap_run_event_minute', 'v2_olap_event_minute', 'v2_olap_stream_bytes_minute', 'v2_olap_run', 'v2_olap_event', 'v2_log_line_minute', 'v2_log_line', 'v2_otel_span', 'v2_otel_trace_lookup']::text[]) WITH ORDINALITY AS u(parent_table, ord)
), found AS (
    SELECT
        t.parent_table::text AS parent_table,
        t.ord AS ord,
        p.partition_name::text AS partition_name,
        FALSE AS detached
    FROM
        t,
        get_v2_partitions_before_date(t.parent_table, @before::date) AS p
    UNION ALL
    SELECT
        t.parent_table::text,
        t.ord,
        c.relname::text,
        TRUE
    FROM
        t
        JOIN pg_catalog.pg_class c ON c.relkind = 'r' AND c.relname ~ ('^' || t.parent_table || '_\d{8}$')
        JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace AND n.nspname = current_schema()
    WHERE
        NOT EXISTS (SELECT 1 FROM pg_catalog.pg_inherits i WHERE i.inhrelid = c.oid)
)
SELECT
    parent_table,
    partition_name,
    detached
FROM
    found
ORDER BY
    detached, substring(partition_name FROM '_(\d{8})$'), ord;

-- name: GetOLAPRunRetainedFrom :one
-- The first day the run table has a partition for: an event of a run created before it belongs to a
-- dropped day and the writer skips it, as v1 skips an input past its retention (an insert would
-- find no partition and fail the batch for good). NULL when there is no partition yet.
SELECT
    min(to_date(substring(p.partition_name, '_(\d{8})$'), 'YYYYMMDD'))::timestamptz AS retained_from
FROM
    get_v2_partitions_before_date('v2_olap_run', 'infinity'::date) AS p;

-- name: DeleteOLAPMinuteDeltasBefore :exec
-- The unfolded deltas of the days retention dropped (the fold would discard them, this does it at
-- once so a read of an old window does not sum them meanwhile), in the three delta tables.
WITH run_deltas AS (
    DELETE FROM v2_olap_run_minute_delta
    WHERE
        bucket < @before::timestamptz
), run_event_deltas AS (
    DELETE FROM v2_olap_run_event_minute_delta
    WHERE
        bucket < @before::timestamptz
)
DELETE FROM v2_olap_event_minute_delta
WHERE
    bucket < @before::timestamptz;

-- name: TryOLAPMaintenanceLock :one
-- One partition maintenance pass at a time across the OLAP controllers, for the connection's
-- session: the DDL it runs (DETACH PARTITION CONCURRENTLY) cannot run in a transaction, so the
-- lock is a session lock, released by ReleaseOLAPMaintenanceLock on the same connection.
SELECT
    pg_try_advisory_lock(@key::bigint)::boolean AS locked;

-- name: ReleaseOLAPMaintenanceLock :exec
SELECT
    pg_advisory_unlock(@key::bigint);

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

-- name: ListTenantNamespaceIDs :many
-- Every namespace of the tenant, whatever its state: the OLAP tables keep a paused or migrating
-- namespace's history and the list indexes lead with the namespace id, so a list over the tenant
-- names them all (the tails are read for the ACTIVE ones only, ListTenantNamespaces).
SELECT
    id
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
-- status is the view's own enum as text; the caller maps it to the API's. The row names its namespace by
-- surrogate (tenant_namespace_id); the caller resolves the partition and the name through PartitionCache.
SELECT
    id,
    tenant_id,
    tenant_namespace_id,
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
    tenant_namespace_id,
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
-- caller, which is why the page is offset + limit rows deep. The list indexes lead with the namespace
-- surrogate (open-blocks review block 7), so the page is one backward walk of (tenant_namespace_id, id)
-- or (tenant_namespace_id, status, id) per namespace of the tenant, each stopping at offset + limit
-- (the LATERAL), merged and paged, then the page's rows by primary key; a single = ANY(namespaces)
-- ORDER BY id would sort the whole window. Nearly every tenant has one namespace, for which this is
-- the one walk it was. page_depth is row_limit + row_offset (sqlc cannot rewrite two named arguments
-- in one expression). The total is CountOLAPRuns, asked for separately (a window count here would
-- walk the whole window: 800 ms at 1M rows against 0.5 ms for the page).
SELECT
    r.*
FROM
    v2_olap_run r
JOIN (
    SELECT
        page.id
    FROM
        unnest(@tenant_namespace_ids::bigint[]) AS ns(id)
    CROSS JOIN LATERAL (
        SELECT
            o.id
        FROM
            v2_olap_run o
        WHERE
            o.tenant_namespace_id = ns.id
            AND o.tenant_id = @tenant_id::uuid
            AND o.id >= @id_from::uuid
            AND o.id < @id_to::uuid
            AND (
                (@only_tasks::boolean AND NOT o.is_dag)
                OR (NOT @only_tasks::boolean AND o.is_root)
            )
            AND (sqlc.narg('statuses')::text[] IS NULL OR o.status = ANY((sqlc.narg('statuses')::text[])::v2_olap_run_status[]))
            AND (sqlc.narg('task_version_ids')::uuid[] IS NULL OR o.task_version_id = ANY(sqlc.narg('task_version_ids')::uuid[]))
            AND (sqlc.narg('worker_id')::uuid IS NULL OR o.worker_id = sqlc.narg('worker_id')::uuid)
            AND (sqlc.narg('parent_task_id')::uuid IS NULL OR o.parent_task_id = sqlc.narg('parent_task_id')::uuid)
            AND (sqlc.narg('triggering_event_id')::uuid IS NULL OR o.triggering_event_id = sqlc.narg('triggering_event_id')::uuid)
            AND (sqlc.narg('metadata_all')::jsonb IS NULL OR o.additional_metadata @> sqlc.narg('metadata_all')::jsonb)
            AND (sqlc.narg('metadata_any')::jsonb[] IS NULL OR o.additional_metadata @> ANY(sqlc.narg('metadata_any')::jsonb[]))
            AND (sqlc.narg('idempotency_keys')::text[] IS NULL OR o.idempotency_key = ANY(sqlc.narg('idempotency_keys')::text[]))
            AND NOT (o.id = ANY(@exclude_ids::uuid[]))
        ORDER BY
            o.id DESC
        LIMIT
            @page_depth::bigint
    ) page
    ORDER BY
        page.id DESC
    LIMIT
        @row_limit::bigint
    OFFSET
        @row_offset::bigint
) page ON page.id = r.id
WHERE
    r.tenant_id = @tenant_id::uuid
ORDER BY
    r.id DESC;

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
    r.tenant_namespace_id = ANY(@tenant_namespace_ids::bigint[])
    AND r.tenant_id = @tenant_id::uuid
    AND r.id >= @id_from::uuid
    AND r.id < @id_to::uuid
    AND (
        (@only_tasks::boolean AND NOT r.is_dag)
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
-- The external ids list: the same filters, every id, newest first (v1 has no limit here either; the
-- whole result is returned, so the sort over the namespaces' ranges costs what the list does).
SELECT
    r.id
FROM
    v2_olap_run r
WHERE
    r.tenant_namespace_id = ANY(@tenant_namespace_ids::bigint[])
    AND r.tenant_id = @tenant_id::uuid
    AND r.id >= @id_from::uuid
    AND r.id < @id_to::uuid
    AND r.is_root
    AND (sqlc.narg('statuses')::text[] IS NULL OR r.status = ANY((sqlc.narg('statuses')::text[])::v2_olap_run_status[]))
    AND (sqlc.narg('task_version_ids')::uuid[] IS NULL OR r.task_version_id = ANY(sqlc.narg('task_version_ids')::uuid[]))
    AND (sqlc.narg('metadata_all')::jsonb IS NULL OR r.additional_metadata @> sqlc.narg('metadata_all')::jsonb)
    AND NOT (r.id = ANY(@exclude_ids::uuid[]))
ORDER BY
    r.id DESC;

-- The metrics (section 7 of sql/schema/v2.sql): the aggregate rows and the unfolded deltas of the window,
-- summed in one snapshot, over whole minutes of creation [since, until) as v1 rounds its window
-- (since down, until up); the counted rows only (NOT is_step: a DAG run counts once and its steps not
-- at all, as v1 counts the rows of v1_runs_olap; section 7 of sql/schema/v2.sql).
-- The tail is merged by the caller: the table rows of its topics leave the sums, the merged rows
-- enter them (StatusCounts, PointMetrics in olap_read.go).

-- name: SumOLAPRunMinutes :one
SELECT
    COALESCE(sum(a.queued_count), 0)::bigint AS queued,
    COALESCE(sum(a.running_count), 0)::bigint AS running,
    COALESCE(sum(a.completed_count), 0)::bigint AS completed,
    COALESCE(sum(a.failed_count), 0)::bigint AS failed,
    COALESCE(sum(a.cancelled_count), 0)::bigint AS cancelled,
    COALESCE(sum(a.evicted_count), 0)::bigint AS evicted
FROM (
    SELECT tenant_id, tenant_namespace_id, bucket, task_version_id, is_step, queued_count, running_count, completed_count, failed_count, cancelled_count, evicted_count
    FROM v2_olap_run_minute
    UNION ALL
    SELECT tenant_id, tenant_namespace_id, bucket, task_version_id, is_step, queued_count, running_count, completed_count, failed_count, cancelled_count, evicted_count
    FROM v2_olap_run_minute_delta
) a
WHERE
    a.tenant_namespace_id = ANY(@tenant_namespace_ids::bigint[])
    AND a.tenant_id = @tenant_id::uuid
    AND a.bucket >= @since::timestamptz
    AND a.bucket < @until::timestamptz
    AND NOT a.is_step
    AND (sqlc.narg('task_version_ids')::uuid[] IS NULL OR a.task_version_id = ANY(sqlc.narg('task_version_ids')::uuid[]));

-- name: SumOLAPRunMinutePoints :many
-- The point metrics: finished runs per bucket of bucket_width by outcome, the minutes re-binned on
-- the same grid as v1's DATE_BIN; buckets with nothing finished are left out (the handler zero-fills).
SELECT
    date_bin(@bucket_width::interval, a.bucket, TIMESTAMPTZ '1970-01-01 00:00:00+00')::timestamptz AS bucket,
    sum(a.completed_count)::bigint AS succeeded,
    sum(a.failed_count)::bigint AS failed
FROM (
    SELECT tenant_id, tenant_namespace_id, bucket, is_step, completed_count, failed_count
    FROM v2_olap_run_minute
    UNION ALL
    SELECT tenant_id, tenant_namespace_id, bucket, is_step, completed_count, failed_count
    FROM v2_olap_run_minute_delta
) a
WHERE
    a.tenant_namespace_id = ANY(@tenant_namespace_ids::bigint[])
    AND a.tenant_id = @tenant_id::uuid
    AND a.bucket >= @since::timestamptz
    AND a.bucket < @until::timestamptz
    AND NOT a.is_step
GROUP BY
    1
ORDER BY
    1;

-- The usage readers (OLAPRepository.SumRunEventMinutes, SumEventMinutes, SumStreamBytesMinutes): the
-- aggregate rows and the unfolded deltas of a window, summed in one snapshot over whole minutes
-- [since, until), without the tail (what the writer has not projected yet is not counted until it
-- is; the writer is a follower interval behind the log). What v1's billing reads from its minute
-- aggregates: the task rows' transitions (every task, a DAG's steps included; the DAG rows are not
-- in this table), the user events, the stream bytes.

-- name: SumOLAPRunEventMinutes :one
SELECT
    COALESCE(sum(a.queued_count), 0)::bigint AS queued,
    COALESCE(sum(a.running_count), 0)::bigint AS running,
    COALESCE(sum(a.completed_count), 0)::bigint AS completed,
    COALESCE(sum(a.failed_count), 0)::bigint AS failed,
    COALESCE(sum(a.cancelled_count), 0)::bigint AS cancelled,
    COALESCE(sum(a.evicted_count), 0)::bigint AS evicted
FROM (
    SELECT tenant_id, tenant_namespace_id, bucket, queued_count, running_count, completed_count, failed_count, cancelled_count, evicted_count
    FROM v2_olap_run_event_minute
    UNION ALL
    SELECT tenant_id, tenant_namespace_id, bucket, queued_count, running_count, completed_count, failed_count, cancelled_count, evicted_count
    FROM v2_olap_run_event_minute_delta
) a
WHERE
    a.tenant_namespace_id = ANY(@tenant_namespace_ids::bigint[])
    AND a.tenant_id = @tenant_id::uuid
    AND a.bucket >= @since::timestamptz
    AND a.bucket < @until::timestamptz;

-- name: SumOLAPEventMinutes :one
SELECT
    COALESCE(sum(a.event_count), 0)::bigint AS events
FROM (
    SELECT tenant_id, tenant_namespace_id, bucket, event_count
    FROM v2_olap_event_minute
    UNION ALL
    SELECT tenant_id, tenant_namespace_id, bucket, event_count
    FROM v2_olap_event_minute_delta
) a
WHERE
    a.tenant_namespace_id = ANY(@tenant_namespace_ids::bigint[])
    AND a.tenant_id = @tenant_id::uuid
    AND a.bucket >= @since::timestamptz
    AND a.bucket < @until::timestamptz;

-- name: SumOLAPStreamBytesMinutes :one
SELECT
    COALESCE(sum(published_bytes), 0)::bigint AS published,
    COALESCE(sum(delivered_bytes), 0)::bigint AS delivered
FROM
    v2_olap_stream_bytes_minute
WHERE
    tenant_namespace_id = ANY(@tenant_namespace_ids::bigint[])
    AND tenant_id = @tenant_id::uuid
    AND bucket >= @since::timestamptz
    AND bucket < @until::timestamptz;

-- name: AddOLAPStreamBytes :exec
-- The stream usage flush (OLAPRepository.AddStreamBytes): each process adds what its stream service
-- counted since its last flush to the current minute's row of each tenant, on the tenant's default
-- namespace (where a stream's events are); the caller sorts by namespace id so concurrent flushes
-- lock the rows in one order.
INSERT INTO v2_olap_stream_bytes_minute AS a (tenant_id, tenant_namespace_id, bucket, published_bytes, delivered_bytes)
SELECT
    unnest(@tenant_ids::uuid[]),
    unnest(@tenant_namespace_ids::bigint[]),
    date_bin('1 minute', now(), TIMESTAMPTZ '1970-01-01 00:00:00+00'),
    unnest(@published_bytes::bigint[]),
    unnest(@delivered_bytes::bigint[])
ON CONFLICT (tenant_namespace_id, bucket) DO UPDATE SET
    published_bytes = a.published_bytes + EXCLUDED.published_bytes,
    delivered_bytes = a.delivered_bytes + EXCLUDED.delivered_bytes;

-- Compaction (the OLAP controller's compactor, OLAPRepository.CompactMinuteDeltas).

-- name: TryOLAPCompactionLock :one
-- One compactor folds at a time (every OLAP controller runs one): the others find the lock taken
-- and wait for their next tick.
SELECT
    pg_try_advisory_xact_lock(@key::bigint)::boolean AS locked;

-- name: GetOLAPAggregateRetainedFrom :one
-- The first day the aggregates have a partition for (their day partitions are created and dropped
-- together, so v2_olap_run_minute's answers for all four): a delta below it belongs to a dropped day
-- and is discarded by the fold. NULL when there is no partition yet.
SELECT
    min(to_date(substring(p.partition_name, '_(\d{8})$'), 'YYYYMMDD'))::timestamptz AS retained_from
FROM
    get_v2_partitions_before_date('v2_olap_run_minute', 'infinity'::date) AS p;

-- name: CompactOLAPRunMinuteDeltas :one
-- Folds the oldest batch_size deltas into the aggregate rows and deletes them in one statement,
-- returning how many it claimed; a batch folds one row per key (the deltas of a key summed) and
-- skips keys whose sum is zero. The keys are visited in one order so two compactors that ever hold
-- the lock back to back cannot deadlock on the same rows. tenant_id rides in the GROUP BY (a
-- namespace id is one tenant's, so it adds no key). The two below are the same for the transition
-- and the user event aggregates.
WITH claimed AS (
    DELETE FROM v2_olap_run_minute_delta
    WHERE id IN (
        SELECT id
        FROM v2_olap_run_minute_delta
        ORDER BY id
        LIMIT @batch_size::integer
        FOR UPDATE SKIP LOCKED
    )
    RETURNING tenant_id, tenant_namespace_id, bucket, task_version_id, is_step, queued_count, running_count, completed_count, failed_count, cancelled_count, evicted_count
), folded AS (
    INSERT INTO v2_olap_run_minute AS a (tenant_id, tenant_namespace_id, bucket, task_version_id, is_step, queued_count, running_count, completed_count, failed_count, cancelled_count, evicted_count)
    SELECT
        tenant_id,
        tenant_namespace_id,
        bucket,
        task_version_id,
        is_step,
        sum(queued_count),
        sum(running_count),
        sum(completed_count),
        sum(failed_count),
        sum(cancelled_count),
        sum(evicted_count)
    FROM
        claimed
    WHERE
        bucket >= @retained_from::timestamptz
    GROUP BY
        tenant_id, tenant_namespace_id, bucket, task_version_id, is_step
    HAVING
        sum(queued_count) <> 0
        OR sum(running_count) <> 0
        OR sum(completed_count) <> 0
        OR sum(failed_count) <> 0
        OR sum(cancelled_count) <> 0
        OR sum(evicted_count) <> 0
    ORDER BY
        tenant_namespace_id, bucket, task_version_id, is_step
    ON CONFLICT (tenant_namespace_id, bucket, task_version_id, is_step) DO UPDATE SET
        queued_count = a.queued_count + EXCLUDED.queued_count,
        running_count = a.running_count + EXCLUDED.running_count,
        completed_count = a.completed_count + EXCLUDED.completed_count,
        failed_count = a.failed_count + EXCLUDED.failed_count,
        cancelled_count = a.cancelled_count + EXCLUDED.cancelled_count,
        evicted_count = a.evicted_count + EXCLUDED.evicted_count
)
SELECT
    count(*)::bigint AS claimed
FROM
    claimed;

-- name: CompactOLAPRunEventMinuteDeltas :one
WITH claimed AS (
    DELETE FROM v2_olap_run_event_minute_delta
    WHERE id IN (
        SELECT id
        FROM v2_olap_run_event_minute_delta
        ORDER BY id
        LIMIT @batch_size::integer
        FOR UPDATE SKIP LOCKED
    )
    RETURNING tenant_id, tenant_namespace_id, bucket, task_version_id, is_step, queued_count, running_count, completed_count, failed_count, cancelled_count, evicted_count
), folded AS (
    INSERT INTO v2_olap_run_event_minute AS a (tenant_id, tenant_namespace_id, bucket, task_version_id, is_step, queued_count, running_count, completed_count, failed_count, cancelled_count, evicted_count)
    SELECT
        tenant_id,
        tenant_namespace_id,
        bucket,
        task_version_id,
        is_step,
        sum(queued_count),
        sum(running_count),
        sum(completed_count),
        sum(failed_count),
        sum(cancelled_count),
        sum(evicted_count)
    FROM
        claimed
    WHERE
        bucket >= @retained_from::timestamptz
    GROUP BY
        tenant_id, tenant_namespace_id, bucket, task_version_id, is_step
    HAVING
        sum(queued_count) <> 0
        OR sum(running_count) <> 0
        OR sum(completed_count) <> 0
        OR sum(failed_count) <> 0
        OR sum(cancelled_count) <> 0
        OR sum(evicted_count) <> 0
    ORDER BY
        tenant_namespace_id, bucket, task_version_id, is_step
    ON CONFLICT (tenant_namespace_id, bucket, task_version_id, is_step) DO UPDATE SET
        queued_count = a.queued_count + EXCLUDED.queued_count,
        running_count = a.running_count + EXCLUDED.running_count,
        completed_count = a.completed_count + EXCLUDED.completed_count,
        failed_count = a.failed_count + EXCLUDED.failed_count,
        cancelled_count = a.cancelled_count + EXCLUDED.cancelled_count,
        evicted_count = a.evicted_count + EXCLUDED.evicted_count
)
SELECT
    count(*)::bigint AS claimed
FROM
    claimed;

-- name: CompactOLAPEventMinuteDeltas :one
WITH claimed AS (
    DELETE FROM v2_olap_event_minute_delta
    WHERE id IN (
        SELECT id
        FROM v2_olap_event_minute_delta
        ORDER BY id
        LIMIT @batch_size::integer
        FOR UPDATE SKIP LOCKED
    )
    RETURNING tenant_id, tenant_namespace_id, bucket, event_count
), folded AS (
    INSERT INTO v2_olap_event_minute AS a (tenant_id, tenant_namespace_id, bucket, event_count)
    SELECT
        tenant_id,
        tenant_namespace_id,
        bucket,
        sum(event_count)
    FROM
        claimed
    WHERE
        bucket >= @retained_from::timestamptz
    GROUP BY
        tenant_id, tenant_namespace_id, bucket
    HAVING
        sum(event_count) <> 0
    ORDER BY
        tenant_namespace_id, bucket
    ON CONFLICT (tenant_namespace_id, bucket) DO UPDATE SET
        event_count = a.event_count + EXCLUDED.event_count
)
SELECT
    count(*)::bigint AS claimed
FROM
    claimed;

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

-- name: ListDAGShape :many
-- The shape of a DAG version: every step, its definition and its parents, for the run details' shape.
SELECT
    s.readable_id,
    s.task_version_id,
    s.parent_readable_ids,
    s.is_on_failure,
    v.name
FROM
    v2_dag_step s
JOIN
    v2_task_version v ON v.id = s.task_version_id
WHERE
    s.dag_task_version_id = @dag_task_version_id::uuid
ORDER BY
    s.position;

-- The log reads behind the API's GET paths (pkg/repository/v2/olap_chunks.go, ChunkReader): a task's
-- activity is its topic read in each chunk of its span, an event's header and body are one primary
-- key probe in the chunk its row names. Written against the v2_stream_event template and rewritten
-- to one chunk's table.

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

-- name: ReadEventRows :batchmany
-- The log rows of the given events of one namespace in one chunk, by primary key in one statement
-- (the events a page lists: their headers, and their bodies when with_body): a page of 100 is one
-- statement per chunk instead of 100 probes. A user event is the one event of its topic, so the
-- topic ids name the rows; the ids keep the probe on the primary key.
SELECT
    e.topic_id,
    e.id,
    substring(e.payload FROM 5 FOR (get_byte(e.payload, 0) << 24) | (get_byte(e.payload, 1) << 16) | (get_byte(e.payload, 2) << 8) | get_byte(e.payload, 3))::bytea AS header,
    (CASE WHEN @with_body::boolean THEN substring(e.payload FROM 5 + ((get_byte(e.payload, 0) << 24) | (get_byte(e.payload, 1) << 16) | (get_byte(e.payload, 2) << 8) | get_byte(e.payload, 3))) END)::bytea AS body
FROM
    v2_stream_event e
WHERE
    e.tenant_namespace_id = @tenant_namespace_id::bigint
    AND e.topic_id = ANY(@topic_ids::uuid[])
    AND e.id = ANY(@ids::bigint[]);

-- name: ListChunks :many
-- The chunk rows of the given ids: where their rows are (the state) for the reader of the events a
-- page lists.
SELECT
    id,
    partition_id,
    state,
    opened_at,
    closed_at
FROM
    v2_stream_chunk
WHERE
    id = ANY(@ids::bigint[])
ORDER BY
    id;

-- The user events (05b-olap-core.md, the event table; pkg/repository/v2/olap_events.go): the list,
-- its total and the key list over v2_olap_event, the tail's events merged by the caller as the runs
-- list merges its tail.

-- name: GetOLAPEvent :one
-- An event's row by id, the locator of its header and body in the log; the tenant's own only.
SELECT
    *
FROM
    v2_olap_event
WHERE
    id = @id::uuid
    AND tenant_id = @tenant_id::uuid;

-- name: ListOLAPEventsByIDs :many
-- Event rows by id (the writer's engine spans of the runs an event triggered: its key and metadata).
SELECT
    *
FROM
    v2_olap_event
WHERE
    tenant_id = @tenant_id::uuid
    AND id = ANY(@ids::uuid[]);

-- name: ListOLAPFailedRuns :many
-- The failure alerts: the runs that are not a DAG's step (the DAG run is the alerted one) and ended
-- FAILED in the window, newest first, through the status index of each namespace.
SELECT
    r.*
FROM
    v2_olap_run r
WHERE
    r.tenant_namespace_id = ANY(@tenant_namespace_ids::bigint[])
    AND r.status = 'FAILED'
    AND NOT r.is_step
    AND r.finished_at > @finished_after::timestamptz
    AND r.finished_at <= @finished_through::timestamptz
ORDER BY
    r.finished_at DESC
LIMIT @row_limit::integer;

-- name: CountQueuedRunsByQueue :many
-- The queue metrics: how many runs wait in each queue of the tenant (v1 counts v1_queue_item per
-- queue); the active table is the live set, so this is a scan of the tenant's namespaces' rows.
SELECT
    queue::text AS queue,
    count(*) AS queued
FROM
    v2_active_runs
WHERE
    tenant_namespace_id = ANY(@tenant_namespace_ids::bigint[])
    AND status = 'QUEUED'
    AND queue IS NOT NULL
GROUP BY
    queue
ORDER BY
    queue;

-- name: ListOLAPEvents :many
-- The events list, newest first: since / until are id bounds, keys and event_ids are optional
-- filters, metadata is one document every pair of which must be in the event's (@>, through the
-- GIN), the two run filters are independent EXISTS over the run table as v1 applies them (an event
-- is kept when one of its runs matches the workflow filter and one, not necessarily the same, the
-- status filter), the tail's events are excluded here and merged by the caller, which is why the
-- page is offset + limit rows deep. As ListOLAPRuns, the page is one backward walk of
-- (tenant_namespace_id, id) or (tenant_namespace_id, key, id) per namespace of the tenant, merged,
-- then the page's rows by primary key. The total is CountOLAPEvents.
SELECT
    e.*
FROM
    v2_olap_event e
JOIN (
    SELECT
        page.id
    FROM
        unnest(@tenant_namespace_ids::bigint[]) AS ns(id)
    CROSS JOIN LATERAL (
        SELECT
            o.id
        FROM
            v2_olap_event o
        WHERE
            o.tenant_namespace_id = ns.id
            AND o.tenant_id = @tenant_id::uuid
            AND o.id >= @id_from::uuid
            AND o.id < @id_to::uuid
            AND (sqlc.narg('keys')::text[] IS NULL OR o.key = ANY(sqlc.narg('keys')::text[]))
            AND (sqlc.narg('event_ids')::uuid[] IS NULL OR o.id = ANY(sqlc.narg('event_ids')::uuid[]))
            AND (sqlc.narg('metadata')::jsonb IS NULL OR o.additional_metadata @> sqlc.narg('metadata')::jsonb)
            AND (
                sqlc.narg('run_task_version_ids')::uuid[] IS NULL
                OR EXISTS (
                    SELECT 1
                    FROM v2_olap_run r
                    WHERE r.triggering_event_id = o.id AND r.tenant_id = o.tenant_id AND r.task_version_id = ANY(sqlc.narg('run_task_version_ids')::uuid[])
                )
            )
            AND (
                sqlc.narg('run_statuses')::text[] IS NULL
                OR EXISTS (
                    SELECT 1
                    FROM v2_olap_run r
                    WHERE r.triggering_event_id = o.id AND r.tenant_id = o.tenant_id AND r.status = ANY((sqlc.narg('run_statuses')::text[])::v2_olap_run_status[])
                )
            )
            AND NOT (o.id = ANY(@exclude_ids::uuid[]))
        ORDER BY
            o.id DESC
        LIMIT
            @row_limit::bigint
    ) page
    ORDER BY
        page.id DESC
    LIMIT
        @row_limit::bigint
) page ON page.id = e.id
WHERE
    e.tenant_id = @tenant_id::uuid
ORDER BY
    e.id DESC;

-- name: CountOLAPEvents :one
-- The total of the list above (include_num_pages), counting at most 20,000 as v1's events count does
-- (sqlcv1 olap.sql, LIMIT 20000) and as CountOLAPRuns does.
SELECT
    count(*)
FROM (
SELECT
    1
FROM
    v2_olap_event e
WHERE
    e.tenant_namespace_id = ANY(@tenant_namespace_ids::bigint[])
    AND e.tenant_id = @tenant_id::uuid
    AND e.id >= @id_from::uuid
    AND e.id < @id_to::uuid
    AND (sqlc.narg('keys')::text[] IS NULL OR e.key = ANY(sqlc.narg('keys')::text[]))
    AND (sqlc.narg('event_ids')::uuid[] IS NULL OR e.id = ANY(sqlc.narg('event_ids')::uuid[]))
    AND (sqlc.narg('metadata')::jsonb IS NULL OR e.additional_metadata @> sqlc.narg('metadata')::jsonb)
    AND (
        sqlc.narg('run_task_version_ids')::uuid[] IS NULL
        OR EXISTS (
            SELECT 1
            FROM v2_olap_run r
            WHERE r.triggering_event_id = e.id AND r.tenant_id = e.tenant_id AND r.task_version_id = ANY(sqlc.narg('run_task_version_ids')::uuid[])
        )
    )
    AND (
        sqlc.narg('run_statuses')::text[] IS NULL
        OR EXISTS (
            SELECT 1
            FROM v2_olap_run r
            WHERE r.triggering_event_id = e.id AND r.tenant_id = e.tenant_id AND r.status = ANY((sqlc.narg('run_statuses')::text[])::v2_olap_run_status[])
        )
    )
    AND NOT (e.id = ANY(@exclude_ids::uuid[]))
LIMIT
    20000
) capped;

-- name: ListOLAPEventKeys :many
-- The distinct keys of one namespace's events from an id on (v1 lists the last day's: id_from is the
-- lower bound of now() - 1 day): a skip scan of (tenant_namespace_id, key, id), one probe per distinct
-- key (a DISTINCT over the window walks every entry of the day: 11 ms at 200k events against 0.3 ms).
-- The caller runs it once per namespace of the tenant and unions the results.
WITH RECURSIVE keys AS (
    (
        SELECT
            e.key
        FROM
            v2_olap_event e
        WHERE
            e.tenant_namespace_id = @tenant_namespace_id::bigint
            AND e.tenant_id = @tenant_id::uuid
            AND e.id >= @id_from::uuid
        ORDER BY
            e.key
        LIMIT 1
    )
    UNION ALL
    SELECT
        (
            SELECT
                e.key
            FROM
                v2_olap_event e
            WHERE
                e.tenant_namespace_id = @tenant_namespace_id::bigint
                AND e.tenant_id = @tenant_id::uuid
                AND e.id >= @id_from::uuid
                AND e.key > k.key
            ORDER BY
                e.key
            LIMIT 1
        )
    FROM
        keys k
    WHERE
        k.key IS NOT NULL
)
SELECT
    key::text AS key
FROM
    keys
WHERE
    key IS NOT NULL;
