-- =====================================================================================================
-- Hatchet v2 core schema: a chunked event log, offloaded to an object store, with projected views.
-- =====================================================================================================
--
-- Reading guide
--
--   1. Functions (this section). Every dynamic object in v2 (per-partition sequences, per-chunk event
--      tables, per-day view partitions) is created and retired through a function defined here, so the
--      shape of a dynamic table is written exactly once in this file: either as a template table the
--      function copies with CREATE TABLE ... LIKE, or as the parent of a partitioned table.
--   2. Partitions and ownership: v2_process, v2_partition, v2_tenant_namespace, v2_namespace_consumer.
--   3. The log: v2_stream_chunk and the v2_stream_event template.
--   4. Configuration: v2_task_version, its policy child tables and its side indexes.
--   5. Views: v2_active_runs, v2_finalized_runs, v2_durable_log_view, v2_wait_condition. 5b. The OLAP
--      read table: v2_olap_run.
--   6. Durable streams as log topics: v2_stream_view, v2_stream_producer_cursor.
--   7. Triggers and tenant resources: crons, schedules, event filters, rate limits, idempotency keys.
--   8. Tenants, users and auth.  9. Tenant settings, alerting, integrations.  10. Workers.
--   11. Operators (contract, serverless, sandbox).  12. Entitlements and resource counts.  13. Misc.
--   Then the guards: the functions a write batch runs first.
--
-- Status
--
--   This file is the reviewable form of the v2 schema. It is not applied by any migration and nothing
--   in the engine reads it yet: pkg/repository/sqlcv2 type-checks it and generates its row types, and
--   `task v2-schema-apply` loads it into a fresh database (DATABASE_URL) for local work. Migrations are
--   added once the schema is agreed on.
--
--   Changelog. 2026-12-09, Alexander's review of the event-tail DDL: topics are UUIDv7 only (checked on
--   the event template; v2_derived_topic is gone, keyed resources carry a topic_id minted at insert);
--   checkpoints are per namespace and per consumer (v2_namespace_consumer, v2_checkpoint_namespace
--   replace v2_partition.applied_event_id / applied_at / standby_process_id and
--   v2_checkpoint_partition); events carry tenant_namespace_id with a (tenant_namespace_id, id) index for the
--   per-namespace tail; every table that projects a topic begins with tenant_id, namespace,
--   last_event_id, chunk_ranges (v2_wait_condition.registered_event_id and
--   v2_idempotency_key.claimed_event_id are now last_event_id, each with chunk_ranges beside it).
--   2026-12-10, Alexander's review of 2026-12-09 applied to the event row: v2_stream_event is keyed by
--   namespace, PRIMARY KEY (tenant_namespace_id, topic_id, id), no tenant_id on the row, one secondary index
--   (tenant_namespace_id, id) for the per-namespace cursor read; v2_stream_event_id_idx is dropped (no
--   partition-wide read exists: every reader is per namespace and an owner batches its namespaces'
--   reads into one round trip per poll). Measured in the tail POC's B3 (hack/v2tail/cmd/nskey).
--
--   A tenant is served by the v2 engine when it has a v2_tenant row, which only `hatchet-admin tenant
--   opt-in-v2` creates. To flip a local tenant: `go run ./cmd/hatchet-migrate` (v0/v1 schema), then
--   `DATABASE_URL=... task v2-schema-apply`, then `go run ./cmd/hatchet-admin quickstart` (a tenant and a
--   user), `go run ./cmd/hatchet-admin token create --tenant-id <id>` (a token), then
--   `go run ./cmd/hatchet-admin tenant opt-in-v2 --tenant-id <id>`. Confirm with `SELECT id FROM
--   v2_tenant`; within seconds the engine routes the tenant's gRPC calls to the v2 path (within a
--   minute if the engine was started before the schema was applied: a missing schema is probed once
--   a minute).
--
-- Design assumptions (from the 2027 engine doc and the chunked-log research spec)
--
--   * Namespaces are first class. Every task carries (tenant_id, namespace) and the unit of partition
--     assignment and of single-threaded scheduling is the (tenant_id, namespace) pair.
--   * Task ids are UUIDv7 and double as the topic id in the log. A task's lifecycle is the sequence of
--     events on its topic; the task views are projections of that sequence.
--   * The DAG operator is always on: a DAG run is itself a task (the orchestrator), so v2_task_version
--     and its child tables replace Workflow / WorkflowVersion / Job / Step and their satellites.
--   * The scheduler is one single-threaded loop per (tenant_id, namespace) that keeps queue, slot,
--     concurrency and timer state in memory and learns about changes from its partition's event log:
--     the writer of an event publishes a pub/sub wake-up carrying the event row after commit, and the
--     consumer reads the namespace's events by (tenant_namespace_id, id) as the backstop and at startup, from
--     the position its predecessor checkpointed for that namespace (v2_namespace_consumer,
--     v2_checkpoint_namespace). Every reader is per namespace: the partition owner batches the cursor
--     reads of all the namespaces it serves into one round trip per poll; a standby runs the same read
--     for one namespace and decides nothing; a namespace may have n of them (event-sourced scheduler
--     design, rev 6). The tables here are the durable truth a consumer rebuilds from on takeover, not
--     the data structure it polls.
--   * There is no outbox in v2, private or pgoutbox: the log is the only hand-off to a scheduler, and
--     the scheduler's hand-off to a dispatcher is a pub/sub push with the ack timeout as its backstop.
--   * Every log topic is a UUIDv7, checked on the event template: a task, user event, stream, cron,
--     schedule, filter, worker or task version id. A resource with no uuid of its own (a rate limit
--     key, a shared concurrency strategy, a namespace's control topic) carries a topic_id minted at
--     insert on its row, and the keyed row IS the mapping from key to topic. There are no derived
--     (hashed) topics.
--   * Every table that is the projection of a log topic carries last_event_id and chunk_ranges, the
--     pointer the tail reader skips by, and begins with exactly tenant_id, namespace, last_event_id,
--     chunk_ranges, then its primary key column(s); child tables keep tenant_id, namespace first and
--     carry no pointer (the parent's governs them). On v2_task_version and v2_worker the pointer is
--     nullable and NULL until the writer appends its event (phase 1 writes it from branch 3 on); on
--     every other projection it has always been written with the event.
--   * View updates are performed by the application in the same transaction as the event append.
--     There are deliberately no triggers that project events onto views: the view controllers live in
--     Go, where they can be batched and reasoned about.
--   * There is no separate OLAP database for v2: every GET of the API reads the core views and the log,
--     and the LIST endpoints read the two tables of section 5b next to the log, so a list is one
--     statement over the projected rows and the not-yet-projected tail of the namespace's log.
--   * Timestamps: inserted_at appears only on v2_stream_event, the append-only log, where it means
--     "appended to the log"; every other table says created_at.
--
-- Capacity targets used in the justifications below: one hot partition sustains 1k tasks/s, which is
-- about 5k events/s, with events averaging 1 KiB.
--
-- What v2 replaces
--
--   v0: Workflow, WorkflowVersion, Job, Step, StepDesiredWorkerLabel, StepExpression, StepRateLimit,
--       WorkflowConcurrency, WorkflowTriggers, WorkflowTriggerEventRef, WorkflowTriggerCronRef,
--       WorkflowTriggerScheduledRef, RateLimit, Ticker, Lease, ControllerPartition, SchedulerPartition,
--       TenantWorkerPartition, WorkflowRun*, StepRun*, JobRun*, QueueItem, InternalQueueItem.
--   v1: v1_task, v1_task_event, v1_lookup_table, v1_task_expression_eval, v1_queue, v1_queue_item,
--       v1_rate_limited_queue_items, v1_batched_queue_item, v1_paused_workflow_queue_item,
--       v1_retry_queue_item, v1_task_runtime, v1_task_runtime_slot, v1_batch_runtime,
--       v1_step_batch_config, v1_step_slot_request, v1_workflow_concurrency, v1_step_concurrency,
--       v1_tenant_concurrency, v1_workflow_concurrency_slot, v1_concurrency_slot, v1_match,
--       v1_match_condition, v1_step_match_condition, v1_durable_sleep, v1_dag, v1_dag_to_task,
--       v1_dag_data, v1_durable_event_log_file, v1_durable_event_log_entry,
--       v1_durable_event_log_branch_point, v1_event, v1_filter, v1_log_line, v1_payload (and its
--       offload machinery), v1_idempotency_key.
--
-- Standalone
--
--   v2 reuses no v0 or v1 table. Everything the engine needs, including tenants, users, API tokens,
--   workers, operators and entitlements, has a v2_ table in this file (sections 8 and on), copied from
--   v0/v1 with v2 conventions and kept in sync by the application during the transition. It has no
--   dependency outside this file: the hand-off between the ingestion layer and the schedulers is the
--   log itself plus the engine's pub/sub, not an outbox table.
-- =====================================================================================================


-- -----------------------------------------------------------------------------------------------------
-- 1. Functions
-- -----------------------------------------------------------------------------------------------------

-- Declared ahead of the functions because v2_heartbeat_process takes it as a parameter type.
CREATE TYPE v2_process_kind AS ENUM ('SCHEDULER', 'INGEST', 'DISPATCHER', 'JOBS', 'OLAP');

-- v2_uuid7_lower_bound returns the smallest UUIDv7 whose embedded timestamp is ts: 48 bits of
-- milliseconds, version nibble 7, the lowest valid variant bits (10xx), then zeros. Used as the
-- boundary of RANGE (id) partitions on tables keyed by a UUIDv7, which is what lets a lookup by id
-- alone prune to one partition without a second timestamp column in the key.
CREATE OR REPLACE FUNCTION v2_uuid7_lower_bound(ts timestamptz) RETURNS uuid
    LANGUAGE sql IMMUTABLE PARALLEL SAFE AS
$$
    SELECT (lpad(to_hex((extract(epoch FROM ts) * 1000)::bigint), 12, '0') || '70008000000000000000')::uuid;
$$;

-- v2_is_uuid7 is the CHECK used on every table partitioned by UUIDv7 range. A random (v4) id would
-- otherwise fail with "no partition of relation found", which is correct but hard to read.
CREATE OR REPLACE FUNCTION v2_is_uuid7(id uuid) RETURNS boolean
    LANGUAGE sql IMMUTABLE PARALLEL SAFE AS
$$
    SELECT get_byte(uuid_send(id), 6) >> 4 = 7;
$$;

-- v2_uuid7 mints a UUIDv7 in SQL (uuidv7() is Postgres 18 only): the millisecond timestamp, the
-- version nibble, then 74 random bits taken from gen_random_uuid(), whose variant bits are already
-- set. Used where a row mints its own topic as it is inserted (v2_assign_namespace mints the
-- namespace's control topic); the application mints the same shape in Go everywhere else.
CREATE OR REPLACE FUNCTION v2_uuid7() RETURNS uuid
    LANGUAGE sql VOLATILE PARALLEL SAFE AS
$$
    SELECT (lpad(to_hex((extract(epoch FROM clock_timestamp()) * 1000)::bigint), 12, '0') || '7' || substr(r, 14, 3) || substr(r, 17, 16))::uuid
    FROM (SELECT replace(gen_random_uuid()::text, '-', '') AS r) AS s;
$$;

-- v2_uuid7_timestamp reads the millisecond timestamp out of a UUIDv7 (uuid_extract_timestamp is
-- Postgres 18 only). Task and payload creation times are not stored; they are this.
CREATE OR REPLACE FUNCTION v2_uuid7_timestamp(id uuid) RETURNS timestamptz
    LANGUAGE sql IMMUTABLE PARALLEL SAFE AS
$$
    SELECT 'epoch'::timestamptz + ('x' || replace(left(id::text, 13), '-', ''))::bit(48)::bigint * INTERVAL '1 millisecond';
$$;

-- create_v2_uuid7_range_partition attaches <table>_YYYYMMDD covering the UTC day of targetDate on a
-- table partitioned BY RANGE (id) where id is a UUIDv7. Mirrors create_v1_range_partition, including
-- the autovacuum settings, so the retention jobs stay shaped the same way.
CREATE OR REPLACE FUNCTION create_v2_uuid7_range_partition(
    targetTableName text,
    targetDate date,
    fillfactor integer DEFAULT 100
) RETURNS integer
    LANGUAGE plpgsql AS
$$
DECLARE
    newTableName text;
    lowerBound uuid;
    upperBound uuid;
BEGIN
    newTableName := lower(format('%s_%s', targetTableName, to_char(targetDate, 'YYYYMMDD')));

    IF EXISTS (SELECT 1 FROM pg_tables WHERE tablename = newTableName) THEN
        RETURN 0;
    END IF;

    lowerBound := v2_uuid7_lower_bound(targetDate::timestamptz);
    upperBound := v2_uuid7_lower_bound((targetDate + INTERVAL '1 day')::timestamptz);

    EXECUTE format('CREATE TABLE %I (LIKE %I INCLUDING INDEXES INCLUDING CONSTRAINTS)', newTableName, targetTableName);
    EXECUTE format('ALTER TABLE %I SET (
        fillfactor = %s,
        autovacuum_vacuum_scale_factor = ''0.1'',
        autovacuum_analyze_scale_factor = ''0.05'',
        autovacuum_vacuum_threshold = ''25'',
        autovacuum_analyze_threshold = ''25'',
        autovacuum_vacuum_cost_delay = ''10'',
        autovacuum_vacuum_cost_limit = ''1000''
    )', newTableName, fillfactor);
    EXECUTE format('ALTER TABLE %I ATTACH PARTITION %I FOR VALUES FROM (%L) TO (%L)', targetTableName, newTableName, lowerBound, upperBound);

    RETURN 1;
END;
$$;

-- get_v2_partitions_before_date lists <table>_YYYYMMDD children whose day ends at or before
-- targetDate. Works off the name suffix, so it serves both uuid-range and timestamp-range parents.
CREATE OR REPLACE FUNCTION get_v2_partitions_before_date(
    targetTableName text,
    targetDate date
) RETURNS TABLE(partition_name text)
    LANGUAGE plpgsql AS
$$
BEGIN
    RETURN QUERY
    SELECT
        i.inhrelid::regclass::text
    FROM
        pg_inherits i
    WHERE
        i.inhparent = targetTableName::regclass
        AND substring(i.inhrelid::regclass::text, format('%s_(\d{8})$', targetTableName)) ~ '^\d{8}$'
        AND to_date(substring(i.inhrelid::regclass::text, format('%s_(\d{8})$', targetTableName)), 'YYYYMMDD') + 1 <= targetDate;
END;
$$;

-- v2_event_sequence_name / v2_event_table_name are the two naming rules for dynamic log objects.
-- Everything else derives names through these so a rename is one edit.
CREATE OR REPLACE FUNCTION v2_event_sequence_name(p_partition_id smallint) RETURNS text
    LANGUAGE sql IMMUTABLE PARALLEL SAFE AS
$$
    SELECT format('v2_event_id_s%s', p_partition_id);
$$;

CREATE OR REPLACE FUNCTION v2_event_table_name(p_chunk_id bigint) RETURNS text
    LANGUAGE sql IMMUTABLE PARALLEL SAFE AS
$$
    SELECT format('v2_stream_event_c%s', p_chunk_id);
$$;

CREATE OR REPLACE FUNCTION v2_chunk_sequence_name(p_partition_id smallint) RETURNS text
    LANGUAGE sql IMMUTABLE PARALLEL SAFE AS
$$
    SELECT format('v2_chunk_seq_s%s', p_partition_id);
$$;

-- v2_chunk_id packs (partition, per-partition chunk number) into one bigint: the partition in the
-- top 16 bits, the chunk number in the low 48. Chunk ids are therefore globally unique, sort by
-- (partition, chunk number), and CONSECUTIVE within a partition, which is what lets a view row hold
-- the chunks a topic touched as a few int8ranges instead of a growing list (see v2_append_chunk).
CREATE OR REPLACE FUNCTION v2_chunk_id(p_partition_id smallint, p_seq bigint) RETURNS bigint
    LANGUAGE sql IMMUTABLE PARALLEL SAFE AS
$$
    SELECT (p_partition_id::bigint << 48) | p_seq;
$$;

CREATE OR REPLACE FUNCTION v2_chunk_partition(p_chunk_id bigint) RETURNS smallint
    LANGUAGE sql IMMUTABLE PARALLEL SAFE AS
$$
    SELECT (p_chunk_id >> 48)::smallint;
$$;

-- v2_append_chunk records that a topic has an event in p_chunk_id. Ranges are kept canonical and
-- ordered; because a partition's chunk ids are consecutive, a topic that writes into every chunk of
-- its partition stays at one range however long it lives, and a topic that finishes inside one chunk
-- holds one single-element range. Cases, in order: empty; already covered by the last range; adjacent
-- to the last range (extend); otherwise append. Used by the view-update statements:
--   SET chunk_ranges = v2_append_chunk(chunk_ranges, $chunk_id)
CREATE OR REPLACE FUNCTION v2_append_chunk(p_ranges int8range[], p_chunk_id bigint) RETURNS int8range[]
    LANGUAGE sql IMMUTABLE PARALLEL SAFE AS
$$
    -- one expression without a subquery, so the planner inlines it into the calling UPDATE
    SELECT CASE
        WHEN p_ranges IS NULL OR cardinality(p_ranges) = 0
            THEN ARRAY[int8range(p_chunk_id, p_chunk_id, '[]')]
        -- already covered. Usually by the last range; by an earlier one for a writer that still
        -- held the previous chunk after a roll, which must not be appended again out of order
        -- (prototype finding)
        WHEN p_chunk_id <@ ANY (p_ranges)
            THEN p_ranges
        WHEN upper(p_ranges[cardinality(p_ranges)]) = p_chunk_id
            THEN p_ranges[1:cardinality(p_ranges) - 1]
                 || int8range(lower(p_ranges[cardinality(p_ranges)]), p_chunk_id, '[]')
        ELSE p_ranges || int8range(p_chunk_id, p_chunk_id, '[]')
    END;
$$;

-- v2_scheduler_topic names the (tenant_id, namespace) scheduler, for logs and metrics. One name per
-- namespace, not per queue or strategy: this is what collapses the v1 lease cardinality problem
-- (thousands of queue and concurrency leases) into one scheduling loop per namespace. It names no
-- transport: the scheduler's input is the partition's event log (wake-ups are published per partition).
CREATE OR REPLACE FUNCTION v2_scheduler_topic(p_tenant_id uuid, p_namespace text) RETURNS text
    LANGUAGE sql IMMUTABLE PARALLEL SAFE AS
$$
    SELECT format('v2_sched.%s.%s', p_tenant_id, p_namespace);
$$;

-- v2_precreate_chunk allocates the next chunk of a partition and creates its event table, in state
-- 'PENDING': the table exists, nothing writes to it yet. The roller calls this as soon as a chunk
-- becomes active so the next flip never waits on DDL. The table is a copy of the v2_stream_event
-- template with its id default pointed at the partition's sequence.
--
-- Why one plain table per chunk rather than a partitioned v2_stream_event:
--   * Writers always know the active table (cached active_chunk_id), so partition routing would be
--     pure overhead on the hottest insert in the system.
--   * DROP TABLE is the cheapest possible retention: no DELETE, no dead tuples, no vacuum, and the
--     catalog cost is one row in pg_class per chunk.
--   * A partitioned parent would need the partition key in the primary key and would pin every
--     child to the same index set; each chunk table stands alone.
-- Autovacuum is disabled on chunk tables: they are insert-only and live for roughly an hour, so
-- there is nothing to vacuum and analyze would only serve the planner on a primary-key lookup.
CREATE OR REPLACE FUNCTION v2_precreate_chunk(p_partition_id smallint) RETURNS bigint
    LANGUAGE plpgsql AS
$$
DECLARE
    v_chunk_id bigint;
    v_table text;
BEGIN
    EXECUTE format('SELECT nextval(%L)', v2_chunk_sequence_name(p_partition_id)) INTO v_chunk_id;
    v_chunk_id := v2_chunk_id(p_partition_id, v_chunk_id);
    v_table := v2_event_table_name(v_chunk_id);

    INSERT INTO v2_stream_chunk (id, partition_id, state, table_name)
    VALUES (v_chunk_id, p_partition_id, 'PENDING', v_table);

    EXECUTE format('CREATE TABLE %I (LIKE v2_stream_event INCLUDING DEFAULTS INCLUDING CONSTRAINTS INCLUDING INDEXES)', v_table);
    EXECUTE format('ALTER TABLE %I ALTER COLUMN id SET DEFAULT nextval(%L)', v_table, v2_event_sequence_name(p_partition_id));
    EXECUTE format('ALTER TABLE %I SET (autovacuum_enabled = false, fillfactor = 100)', v_table);

    RETURN v_chunk_id;
END;
$$;

-- v2_activate_next_chunk flips a partition to its pending chunk in one transaction: the pending chunk
-- becomes 'OPEN' and active, the previous chunk becomes 'CLOSING', writers are notified, and the
-- next pending chunk is created. This is the roller's one call per roll. Writers
-- that already read the old active_chunk_id may still commit into the closing chunk, which is why
-- sealing waits a grace period (see v2_seal_chunk). Membership of an event is defined by the table it
-- was inserted into, never by its id range, so a late commit into the closing chunk is harmless.
--
-- first_event_id is sampled from the partition sequence at the flip. The roller compares the
-- sequence's current value against it to decide when to roll by row count: no COUNT(*) on the hot
-- table. Returns the newly active chunk id.
CREATE OR REPLACE FUNCTION v2_activate_next_chunk(p_partition_id smallint) RETURNS bigint
    LANGUAGE plpgsql AS
$$
DECLARE
    v_prev bigint;
    v_next bigint;
    v_first_id bigint;
BEGIN
    SELECT active_chunk_id INTO v_prev FROM v2_partition WHERE id = p_partition_id FOR UPDATE;

    SELECT id INTO v_next
    FROM v2_stream_chunk
    WHERE partition_id = p_partition_id AND state = 'PENDING'
    ORDER BY id
    LIMIT 1
    FOR UPDATE;

    IF v_next IS NULL THEN
        v_next := v2_precreate_chunk(p_partition_id);
    END IF;

    EXECUTE format('SELECT nextval(%L)', v2_event_sequence_name(p_partition_id)) INTO v_first_id;

    UPDATE v2_stream_chunk
    SET state = 'OPEN', opened_at = now(), first_event_id = v_first_id
    WHERE id = v_next;

    UPDATE v2_partition SET active_chunk_id = v_next WHERE id = p_partition_id;

    IF v_prev IS NOT NULL THEN
        UPDATE v2_stream_chunk SET state = 'CLOSING', closed_at = now() WHERE id = v_prev AND state = 'OPEN';
    END IF;

    PERFORM pg_notify(format('v2_partition_%s', p_partition_id), v_next::text);

    -- keep one pending chunk ahead so the next flip never waits on DDL
    PERFORM v2_precreate_chunk(p_partition_id);

    RETURN v_next;
END;
$$;

-- v2_seal_chunk moves a 'CLOSING' chunk to 'SEALED' once closed_at is older than the grace period.
-- After this no transaction may write to the chunk; the application enforces that with a statement
-- timeout on batch inserts that is shorter than the grace period. Row statistics are not computed
-- here: the exporter streams the whole table anyway and reports them in v2_mark_chunk_uploaded, so
-- the seal costs one row update instead of a 1M-row aggregate.
CREATE OR REPLACE FUNCTION v2_seal_chunk(p_chunk_id bigint, p_grace interval DEFAULT INTERVAL '30 seconds') RETURNS boolean
    LANGUAGE plpgsql AS
$$
DECLARE
    v_updated integer;
BEGIN
    UPDATE v2_stream_chunk
    SET state = 'SEALED', sealed_at = now()
    WHERE id = p_chunk_id
      AND state = 'CLOSING'
      AND closed_at <= now() - p_grace;

    GET DIAGNOSTICS v_updated = ROW_COUNT;
    RETURN v_updated = 1;
END;
$$;

-- v2_mark_chunk_uploaded records the object the exporter wrote. The object key is derived from the chunk
-- id, so a retried export overwrites the same object and this call is idempotent. block_index is the
-- footer of the file; keeping a copy here lets a replay skip the footer GET for recent chunks.
CREATE OR REPLACE FUNCTION v2_mark_chunk_uploaded(
    p_chunk_id bigint,
    p_object_key text,
    p_object_bytes bigint,
    p_block_size integer,
    p_block_index bytea,
    p_min_event_id bigint,
    p_max_event_id bigint,
    p_event_count integer,
    p_topic_count integer,
    p_raw_bytes bigint
) RETURNS void
    LANGUAGE plpgsql AS
$$
BEGIN
    UPDATE v2_stream_chunk
    SET state = 'UPLOADED',
        -- clock_timestamp(): the export runs inside one transaction for minutes; the retention clock
        -- starts when the upload finished, not when the transaction began
        uploaded_at = clock_timestamp(),
        object_key = p_object_key,
        object_bytes = p_object_bytes,
        block_size = p_block_size,
        block_index = p_block_index,
        min_event_id = p_min_event_id,
        max_event_id = p_max_event_id,
        event_count = p_event_count,
        topic_count = p_topic_count,
        raw_bytes = p_raw_bytes
    WHERE id = p_chunk_id
      AND state IN ('SEALED', 'UPLOADED');
END;
$$;

-- v2_drop_chunk_table drops the Postgres copy of a sealed or uploaded chunk. When to call it is the
-- caller's policy: after the configured hot retention following upload (replays of recent topics are
-- served from Postgres until then, an index lookup rather than an object store round trip), or at plain
-- retention when there is no object store. A chunk that was never uploaded goes straight to
-- 'EXPIRED', since nothing of it remains. Returns the number of chunks dropped (0 or 1).
CREATE OR REPLACE FUNCTION v2_drop_chunk_table(p_chunk_id bigint) RETURNS integer
    LANGUAGE plpgsql AS
$$
DECLARE
    v_table text;
    v_uploaded boolean;
BEGIN
    SELECT c.table_name, c.object_key IS NOT NULL INTO v_table, v_uploaded
    FROM v2_stream_chunk c
    WHERE c.id = p_chunk_id
      AND c.state IN ('SEALED', 'UPLOADED')
    FOR UPDATE;

    IF v_table IS NULL THEN
        RETURN 0;
    END IF;

    EXECUTE format('DROP TABLE IF EXISTS %I', v_table);

    IF v_uploaded THEN
        UPDATE v2_stream_chunk SET state = 'DROPPED', dropped_at = now() WHERE id = p_chunk_id;
    ELSE
        UPDATE v2_stream_chunk SET state = 'EXPIRED', dropped_at = now(), expired_at = now() WHERE id = p_chunk_id;
    END IF;

    RETURN 1;
END;
$$;

-- v2_expire_chunks marks dropped chunks as 'EXPIRED' after the retention job has deleted their
-- objects. Rows stay as tombstones so a replay can say "expired" instead of
-- "not found"; block_index is cleared so the chunk table stays small forever.
CREATE OR REPLACE FUNCTION v2_expire_chunks(p_chunk_ids bigint[]) RETURNS integer
    LANGUAGE plpgsql AS
$$
DECLARE
    v_updated integer;
BEGIN
    UPDATE v2_stream_chunk
    SET state = 'EXPIRED', expired_at = now(), block_index = NULL
    WHERE id = ANY (p_chunk_ids)
      AND state = 'DROPPED';

    GET DIAGNOSTICS v_updated = ROW_COUNT;
    RETURN v_updated;
END;
$$;

-- v2_age_chunk_block_indexes nulls the block index copy on chunks uploaded before the cutoff. Replays
-- of those chunks read the footer from the object instead (one extra ranged GET). At 64 partitions
-- rolling every 15 minutes this is what keeps v2_stream_chunk at around 1 GB rather than growing by
-- ~160 MB a day indefinitely.
CREATE OR REPLACE FUNCTION v2_age_chunk_block_indexes(p_uploaded_before timestamptz, p_limit integer DEFAULT 1000) RETURNS integer
    LANGUAGE plpgsql AS
$$
DECLARE
    v_updated integer;
BEGIN
    UPDATE v2_stream_chunk
    SET block_index = NULL
    WHERE id IN (
        SELECT id FROM v2_stream_chunk
        WHERE block_index IS NOT NULL
          AND uploaded_at < p_uploaded_before
        ORDER BY id
        LIMIT p_limit
        FOR UPDATE SKIP LOCKED
    );

    GET DIAGNOSTICS v_updated = ROW_COUNT;
    RETURN v_updated;
END;
$$;

-- v2_create_partition creates a partition: its event and chunk sequences, its row, its first active chunk and
-- (through the activation) a pending second chunk. Partitions are created once at install (64 of them) and never on a hot
-- path. CACHE 1000 on the sequence means a writer takes one sequence round trip per 1000 events;
-- gaps between writers are fine because nothing relies on ids being dense, only on them increasing
-- within a partition.
CREATE OR REPLACE FUNCTION v2_create_partition(p_partition_id smallint) RETURNS void
    LANGUAGE plpgsql AS
$$
BEGIN
    -- CACHE 1, not CACHE 1000: a sequence cache is per SESSION, so with a connection pool each
    -- connection would hand out ids from its own block and a topic's later event could get a
    -- smaller id than an earlier one written on another connection (prototype finding).
    EXECUTE format('CREATE SEQUENCE %I AS bigint CACHE 1', v2_event_sequence_name(p_partition_id));
    EXECUTE format('CREATE SEQUENCE %I AS bigint', v2_chunk_sequence_name(p_partition_id));

    -- active_chunk_id has no foreign key (it would be circular with v2_stream_chunk.partition_id), so
    -- the row can be inserted with a placeholder and corrected by the activation below.
    INSERT INTO v2_partition (id, active_chunk_id) VALUES (p_partition_id, 0);

    PERFORM v2_precreate_chunk(p_partition_id);
    PERFORM v2_activate_next_chunk(p_partition_id);
END;
$$;

-- v2_assign_namespace registers a (tenant_id, namespace) and places it on a partition. Placement is
-- by hash so the table never needs a read to pick a partition; a hot namespace is moved by the
-- migration procedure described on v2_tenant_namespace, not by placement. The row mints the
-- namespace's control topic (control_topic_id, a UUIDv7) as it is created; its surrogate id (the
-- tenant_namespace_id every event of the namespace carries) comes from the identity column. Returns the
-- partition id.
CREATE OR REPLACE FUNCTION v2_assign_namespace(p_tenant_id uuid, p_namespace text) RETURNS smallint
    LANGUAGE plpgsql AS
$$
DECLARE
    v_count integer;
    v_partition smallint;
BEGIN
    SELECT count(*) INTO v_count FROM v2_partition;

    v_partition := (abs(hashtext(p_tenant_id::text || '/' || p_namespace)) % v_count)::smallint;

    INSERT INTO v2_tenant_namespace (tenant_id, namespace, partition_id, control_topic_id)
    VALUES (p_tenant_id, p_namespace, v_partition, v2_uuid7())
    ON CONFLICT (tenant_id, namespace) DO NOTHING;

    SELECT partition_id INTO v_partition FROM v2_tenant_namespace WHERE tenant_id = p_tenant_id AND namespace = p_namespace;

    RETURN v_partition;
END;
$$;

-- v2_touch_namespace bumps last_active_at at most once per window. The partition owner uses the
-- column to decide which namespaces get a live scheduling loop; the window bounds the write rate to
-- one update per namespace per minute regardless of task rate.
CREATE OR REPLACE FUNCTION v2_touch_namespace(p_tenant_id uuid, p_namespace text, p_window interval DEFAULT INTERVAL '1 minute') RETURNS void
    LANGUAGE plpgsql AS
$$
BEGIN
    UPDATE v2_tenant_namespace
    SET last_active_at = now()
    WHERE tenant_id = p_tenant_id
      AND namespace = p_namespace
      AND last_active_at < now() - p_window;
END;
$$;

-- v2_claim_partitions is the only leasing primitive in v2. Liveness is a property of the process row
-- (v2_process.expires_at, one heartbeat per process), not of the partition row, so holding 64
-- partitions costs the same writes as holding one. A partition is claimable when it has no owner or
-- its owner's session has expired. SKIP LOCKED lets several starting schedulers claim concurrently
-- without queueing; fair share is ceil(partitions / live schedulers) minus what the caller already
-- owns. Rebalancing away from a live over-subscribed owner is a cooperative release in the
-- application (v2_release_partitions), never a steal.
CREATE OR REPLACE FUNCTION v2_claim_partitions(p_process_id uuid) RETURNS SETOF smallint
    LANGUAGE plpgsql AS
$$
DECLARE
    v_total integer;
    v_live integer;
    v_owned integer;
    v_want integer;
BEGIN
    SELECT count(*) INTO v_total FROM v2_partition;
    SELECT count(*) INTO v_live FROM v2_process WHERE kind = 'SCHEDULER' AND expires_at > now();
    SELECT count(*) INTO v_owned FROM v2_partition WHERE owner_process_id = p_process_id;

    v_want := ceil(v_total::numeric / GREATEST(v_live, 1))::integer - v_owned;

    IF v_want <= 0 THEN
        RETURN;
    END IF;

    RETURN QUERY
    WITH claimable AS (
        SELECT p.id
        FROM v2_partition p
        LEFT JOIN v2_process s ON s.process_id = p.owner_process_id
        WHERE p.owner_process_id IS NULL
           OR s.process_id IS NULL
           OR s.expires_at < now()
        ORDER BY p.id
        LIMIT v_want
        FOR UPDATE OF p SKIP LOCKED
    )
    UPDATE v2_partition p
    SET owner_process_id = p_process_id, claimed_at = now()
    FROM claimable c
    WHERE p.id = c.id
    RETURNING p.id;
END;
$$;

-- v2_assert_partition_owner is the fencing check of the ownership model. A scheduler acts for its
-- namespaces without a per-namespace lease (owning the partition IS the lease), so every batch in
-- which it writes its decisions carries this call: if the partition was taken over since the
-- scheduler last looked, the statement raises and the whole batch rolls back. The row is locked
-- FOR SHARE until the batch commits, so a claim (which updates the row) cannot slip in between this
-- check and the commit; passes of the same owner share the lock.
CREATE OR REPLACE FUNCTION v2_assert_partition_owner(p_partition_id smallint, p_process_id uuid) RETURNS void
    LANGUAGE plpgsql AS
$$
BEGIN
    PERFORM 1 FROM v2_partition WHERE id = p_partition_id AND owner_process_id = p_process_id FOR SHARE;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'process % does not own partition %', p_process_id, p_partition_id
            USING ERRCODE = 'V2P01';
    END IF;
END;
$$;

-- v2_checkpoint_namespace records the safe position a consumer of a namespace has applied
-- (event-sourced scheduler design, 3.3): every committed event of the namespace with id <= p_event_id
-- is reflected in that consumer's memory. The consumer's v2_namespace_consumer row must exist (the
-- consumer inserts it with its role when it starts tailing); the position only moves forward. Fenced
-- by the row's role: an OWNER row is written only by the current owner of the namespace's partition
-- (so a stale owner's late checkpoint is refused, as its decisions are by v2_assert_partition_owner);
-- a STANDBY or OLAP row only by a live v2_process. Written on the consumer's tick; a takeover starts its tail
-- read at the predecessor's position instead of at the oldest view row.
CREATE OR REPLACE FUNCTION v2_checkpoint_namespace(p_tenant_id uuid, p_namespace text, p_process_id uuid, p_event_id bigint) RETURNS void
    LANGUAGE plpgsql AS
$$
BEGIN
    UPDATE v2_namespace_consumer c
    SET applied_event_id = GREATEST(COALESCE(c.applied_event_id, 0), p_event_id), applied_at = now()
    WHERE c.tenant_id = p_tenant_id
      AND c.namespace = p_namespace
      AND c.process_id = p_process_id
      AND CASE c.role
            WHEN 'OWNER' THEN EXISTS (
                SELECT 1
                FROM v2_tenant_namespace tp
                JOIN v2_partition p ON p.id = tp.partition_id
                WHERE tp.tenant_id = c.tenant_id AND tp.namespace = c.namespace AND p.owner_process_id = p_process_id
            )
            WHEN 'STANDBY' THEN EXISTS (
                SELECT 1 FROM v2_process pr WHERE pr.process_id = p_process_id AND pr.expires_at > now()
            )
            WHEN 'OLAP' THEN EXISTS (
                SELECT 1 FROM v2_process pr WHERE pr.process_id = p_process_id AND pr.expires_at > now()
            )
          END;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'process % is not a live consumer of namespace %/%', p_process_id, p_tenant_id, p_namespace
            USING ERRCODE = 'V2P02';
    END IF;
END;
$$;

CREATE OR REPLACE FUNCTION v2_release_partitions(p_process_id uuid, p_partition_ids smallint[] DEFAULT NULL) RETURNS integer
    LANGUAGE plpgsql AS
$$
DECLARE
    v_updated integer;
BEGIN
    UPDATE v2_partition
    SET owner_process_id = NULL, claimed_at = NULL
    WHERE owner_process_id = p_process_id
      AND (p_partition_ids IS NULL OR id = ANY (p_partition_ids));

    GET DIAGNOSTICS v_updated = ROW_COUNT;
    RETURN v_updated;
END;
$$;

-- v2_heartbeat_process is the one steady-state write of the ownership model: one row per live
-- process, refreshed every few seconds. Expired rows are deleted by v2_delete_expired_processes.
CREATE OR REPLACE FUNCTION v2_heartbeat_process(
    p_process_id uuid,
    p_kind v2_process_kind,
    p_ttl interval,
    p_hostname text DEFAULT NULL,
    p_version text DEFAULT NULL
) RETURNS void
    LANGUAGE plpgsql AS
$$
BEGIN
    INSERT INTO v2_process (process_id, kind, expires_at, hostname, version)
    VALUES (p_process_id, p_kind, now() + p_ttl, p_hostname, p_version)
    ON CONFLICT (process_id) DO UPDATE
    SET expires_at = EXCLUDED.expires_at;
END;
$$;

CREATE OR REPLACE FUNCTION v2_delete_expired_processes(p_expired_before timestamptz) RETURNS integer
    LANGUAGE plpgsql AS
$$
DECLARE
    v_deleted integer;
BEGIN
    DELETE FROM v2_process WHERE expires_at < p_expired_before;
    GET DIAGNOSTICS v_deleted = ROW_COUNT;
    RETURN v_deleted;
END;
$$;


-- -----------------------------------------------------------------------------------------------------
-- 2. Partitions and ownership
-- -----------------------------------------------------------------------------------------------------

-- One row per live engine process; expires_at is its heartbeat. Every ownership question in v2
-- (who owns a partition, whether a claim may be taken over) is answered by joining to this table,
-- which replaces the per-resource heartbeats of Lease, Ticker, ControllerPartition,
-- SchedulerPartition and TenantWorkerPartition with O(processes) writes.
CREATE TABLE v2_process (
    process_id  uuid            NOT NULL,
    kind        v2_process_kind NOT NULL,
    expires_at  timestamptz     NOT NULL,
    hostname    text,
    version     text,
    started_at  timestamptz     NOT NULL DEFAULT now(),
    CONSTRAINT v2_process_pkey PRIMARY KEY (process_id)
);

-- Heartbeats rewrite the same few rows every few seconds; fillfactor leaves room for HOT updates.
ALTER TABLE v2_process SET (
    fillfactor = 50,
    autovacuum_vacuum_scale_factor = '0.1',
    autovacuum_vacuum_threshold = '25',
    autovacuum_analyze_threshold = '25'
);

-- A partition is the unit of (a) event ordering and chunking, (b) scheduler ownership. 64 partitions
-- is a fixed install-time count: comfortably more than we will run schedulers, few enough that the
-- per-partition hot footprint (one open chunk, one pending, a handful awaiting drop) stays small.
-- Every (tenant_id, namespace) maps to exactly one partition, so the owner of a partition is the
-- single scheduler for every namespace on it.
--
-- This table holds state only. Chunking and retention policy (when to roll a chunk, how long a chunk
-- stays in Postgres after upload, whether offload to an object store is enabled at all, how long objects are kept) is
-- engine configuration, not a row here: many installations run without an object store and never
-- upload or expire anything, and policy belongs with the process that applies it. The functions above
-- are pure state transitions; the roller and the retention jobs decide when to call them.
--
-- Sizing guidance for that configuration: a row cap of 2^22 = 4,194,304 means a partition carrying a
-- 5k events/s namespace rolls every ~14 minutes, ~100 chunks a day of ~4 GB raw (~1 GB compressed, ~4k
-- blocks, a ~190 KiB block index). Rows are a poor proxy once large bodies land in the log (there is
-- no separate payload table), so the roller should also cap raw bytes, read from
-- pg_total_relation_size() of the open table. A time cap only matters for partitions too quiet to hit
-- either; it bounds how long an event exists only in Postgres, which is an offload concern and is
-- meaningless without one. The roller must never roll an empty chunk.
CREATE TABLE v2_partition (
    id                smallint    NOT NULL,
    -- The only hot column: writers cache it and refresh on NOTIFY. No FK (circular with v2_stream_chunk).
    active_chunk_id   bigint      NOT NULL,
    -- ownership; liveness is resolved through v2_process, never by a column here. What the owner
    -- has applied is not recorded here: positions are per namespace and per consumer
    -- (v2_namespace_consumer), so a standby of one namespace and the owner of every namespace on the
    -- partition checkpoint the same way
    owner_process_id  uuid,
    claimed_at        timestamptz,
    CONSTRAINT v2_partition_pkey PRIMARY KEY (id)
);

CREATE TYPE v2_namespace_state AS ENUM ('ACTIVE', 'MIGRATING', 'PAUSED');

-- Placement of a (tenant_id, namespace) on a partition. This is also the namespace registry: a
-- namespace exists once it has a row here.
--
-- Moving a namespace (hot tenant, rebalancing): set state = 'MIGRATING' and target_partition_id;
-- the target owner replicates the namespace's log by replaying its active-view topics from the
-- source partition's chunks; writers pause for the switchover, partition_id is set to the target,
-- state returns to 'ACTIVE'. Chunk ids are global and each chunk row records its partition, so
-- replays of events written before the move keep working; only new events land on the new partition.
CREATE TABLE v2_tenant_namespace (
    tenant_id            uuid                NOT NULL,
    namespace            text                NOT NULL,
    -- the namespace's surrogate: every event of the namespace carries it as tenant_namespace_id (8 bytes
    -- instead of a uuid and a text) and the event row is keyed by it: the chunk tables' primary key is
    -- (tenant_namespace_id, topic_id, id) and their cursor index (tenant_namespace_id, id); the event row carries no
    -- tenant_id
    id                   bigint              GENERATED ALWAYS AS IDENTITY,
    -- the namespace's control topic (NAMESPACE_* events, the cutover marker of a move): a UUIDv7
    -- minted when the row is created (v2_assign_namespace). This row is the mapping from the
    -- namespace to its topic; nothing derives it
    control_topic_id     uuid                NOT NULL,
    partition_id         smallint            NOT NULL REFERENCES v2_partition (id),
    state                v2_namespace_state  NOT NULL DEFAULT 'ACTIVE',
    target_partition_id  smallint            REFERENCES v2_partition (id),
    -- bumped by v2_touch_namespace at most once a minute; the owner instantiates a scheduling loop
    -- for namespaces active in the last N minutes and tears idle ones down
    last_active_at       timestamptz         NOT NULL DEFAULT now(),
    created_at           timestamptz         NOT NULL DEFAULT now(),
    CONSTRAINT v2_tenant_namespace_pkey PRIMARY KEY (tenant_id, namespace),
    CONSTRAINT v2_tenant_tenant_namespace_id_key UNIQUE (id),
    CONSTRAINT v2_tenant_namespace_namespace_check CHECK (length(namespace) > 0),
    CONSTRAINT v2_tenant_namespace_control_topic_uuid7_check CHECK (v2_is_uuid7(control_topic_id))
);

-- The owner's startup scan: every namespace on my partitions, most recently active first.
CREATE INDEX v2_tenant_namespace_partition_active_idx ON v2_tenant_namespace (partition_id, last_active_at DESC);

ALTER TABLE v2_tenant_namespace SET (fillfactor = 80);

-- OWNER    the process that owns the namespace's partition and schedules it
-- STANDBY  a process that applies the namespace's events and decides nothing
-- OLAP     the controllers' OLAP writer: projects the namespace's events into the v1 OLAP tables
CREATE TYPE v2_consumer_role AS ENUM ('OWNER', 'STANDBY', 'OLAP');

-- One row per (namespace, process) that reads the namespace's events: the consumer's role and the
-- position it has applied (v2_checkpoint_namespace). These rows are the cursors. The partition owner
-- writes an OWNER row for each namespace it schedules and reads each one by (tenant_namespace_id, id) from
-- its own position (the reads of one poll go out as one batch); each standby writes a STANDBY row
-- for the namespace it follows and runs the same read. A namespace may have any number of standbys.
-- Liveness is v2_process, as
-- everywhere: a row whose process has expired is dead, and the owner deletes such rows on its tick,
-- after a takeover has read its predecessor's position from them. The position is where a successor
-- starts tailing (startup, takeover, promotion of a standby); the view rows' pointers make the
-- re-read a no-op, the position bounds how much is re-read. No row: the consumer starts a bounded
-- distance below the partition sequence's last_value (event-sourced scheduler design, 4.4).
CREATE TABLE v2_namespace_consumer (
    tenant_id         uuid              NOT NULL,
    namespace         text              NOT NULL,
    process_id        uuid              NOT NULL,
    role              v2_consumer_role  NOT NULL,
    -- every committed event of the namespace with id <= applied_event_id is in this consumer's
    -- memory; NULL until its first checkpoint
    applied_event_id  bigint,
    applied_at        timestamptz,
    created_at        timestamptz       NOT NULL DEFAULT now(),
    CONSTRAINT v2_namespace_consumer_pkey PRIMARY KEY (tenant_id, namespace, process_id)
);

-- the rows of one process: cleanup when it is gone, and what a process follows
CREATE INDEX v2_namespace_consumer_process_idx ON v2_namespace_consumer (process_id);

-- The checkpoint rewrites the same rows every tick; fillfactor leaves room for HOT updates.
ALTER TABLE v2_namespace_consumer SET (fillfactor = 50);


-- -----------------------------------------------------------------------------------------------------
-- 3. The log
-- -----------------------------------------------------------------------------------------------------

-- pending   table created, not yet active
-- open      the partition's active chunk; writers insert here
-- closing   no longer active; writers that cached it may still commit for one grace period
-- sealed    immutable; the exporter may read it. Without an object store this is the terminal live
--           state: the chunk is served from Postgres until retention drops it
-- uploaded  object in the object store complete; Postgres copy kept for the configured hot retention
-- dropped   Postgres copy gone; only the object remains
-- expired   nothing remains (object deleted by retention, or dropped with no object store); row kept
--           as a tombstone so a replay can say "expired" rather than "not found"
CREATE TYPE v2_chunk_state AS ENUM ('PENDING', 'OPEN', 'CLOSING', 'SEALED', 'UPLOADED', 'DROPPED', 'EXPIRED');

-- One row per chunk, for its whole life. At 64 partitions and 15-minute rolling this grows by ~6k
-- rows a day; block_index is the only wide column and is aged out after 30 days, so the table stays
-- around 1 GB forever and the engine caches it whole.
CREATE TABLE v2_stream_chunk (
    -- v2_chunk_id(partition_id, n): globally unique, consecutive within the partition (see v2_chunk_id)
    id              bigint          NOT NULL,
    partition_id    smallint        NOT NULL REFERENCES v2_partition (id),
    state           v2_chunk_state  NOT NULL DEFAULT 'PENDING',
    table_name      text            NOT NULL,
    created_at      timestamptz     NOT NULL DEFAULT now(),
    opened_at       timestamptz,
    closed_at       timestamptz,
    sealed_at       timestamptz,
    uploaded_at     timestamptz,
    dropped_at      timestamptz,
    expired_at      timestamptz,
    -- sequence value sampled at activation; (current sequence value - first_event_id) is the free row
    -- count the roller uses to roll on its row cap (bytes are read from pg_total_relation_size)
    first_event_id  bigint,
    -- filled by the exporter (v2_mark_chunk_uploaded). Informational: id ranges of neighbouring chunks
    -- may overlap slightly because of the sealing grace period, and nothing depends on them not to.
    min_event_id    bigint,
    max_event_id    bigint,
    event_count     integer,
    topic_count     integer,
    raw_bytes       bigint,
    -- the object (one per chunk; blocks are byte ranges inside it and the block index is its footer):
    -- chunks/p{partition}/c{chunk}.hcl in whatever store the engine is configured with (S3, GCS, a
    -- local directory). Derived from the id so a retried export overwrites the same object.
    object_key          text,
    object_bytes        bigint,
    block_size      integer,
    -- copy of the file footer (first (tenant_namespace_id, topic_id) of each block, 24 bytes, then offset,
    -- length, count);
    -- NULL once aged out, in which case replays read the footer from the object
    block_index     bytea,
    CONSTRAINT v2_stream_chunk_pkey PRIMARY KEY (id)
);

-- the roller's view of one partition, "which chunks were open at time t", and the enumeration of a
-- partition's chunks by id for heavy topics that are read without a view row
CREATE INDEX v2_stream_chunk_partition_idx ON v2_stream_chunk (partition_id, id);
-- the background jobs: everything that still needs sealing, uploading or dropping
CREATE INDEX v2_stream_chunk_pending_work_idx ON v2_stream_chunk (state, id) WHERE state IN ('CLOSING', 'SEALED', 'UPLOADED');

-- v2_stream_event is a TEMPLATE. It is never written. v2_precreate_chunk copies it into
-- v2_stream_event_c{chunk_id} (one table per chunk) and repoints the id default at the partition's
-- sequence. Keeping the template as a real table gives sqlc a row type and keeps the one definition
-- of an event in this file.
--
-- The event row is keyed by namespace (Alexander's review, 2026-12-09): tenant_namespace_id is
-- v2_tenant_namespace.id, the surrogate of the (tenant_id, namespace) the event belongs to, set by the
-- writer from its placement. There is no tenant_id on the row: the tenant is the namespace's, and
-- nothing reads the log by tenant. Every reader is per namespace, so tenant_namespace_id leads both keys.
--
-- Primary key choice: (tenant_namespace_id, topic_id, id); the one index below is the only other.
--   * It is unique because id is unique within a partition, and a chunk belongs to one partition.
--   * It is the exact order the exporter writes the file in, so export is an index scan, not a sort,
--     and a namespace's events are contiguous in the object; the block index key is the first
--     (tenant_namespace_id, topic_id) of each block, 24 bytes.
--   * It is the exact access path of a hot replay: one range per topic, named by its namespace.
--   * UUIDv7 topic ids plus an increasing id make inserts land near the right edge of each
--     namespace's key range, so the index behaves close to append-only despite the random-looking
--     second key. Every topic is a UUIDv7 (checked below): a resource with no uuid of its own carries
--     a minted topic_id on its row (v2_rate_limit, v2_concurrency_strategy, v2_task_version,
--     v2_tenant_namespace).
--   * Against the previous key (tenant_id, topic_id, id) the leading column is 8 bytes instead of 16:
--     61 MB per 1M rows grown under inserts instead of 74 (tail POC B3, 2026-12-10).
-- Row shape: ~62 bytes of fixed columns plus the payload. kind is a smallint (not an enum) so the
-- file format carries it as two bytes and new kinds never need a type change; the kinds and their
-- numbers are owned by Go (pkg/repository/v2/kinds.go). WORKER_HEARTBEAT (87) exists: one event
-- per worker heartbeat, never coalesced, because the scheduler's liveness verdict is computed from
-- those events.
--
-- Payload: bytea, framed as uint32 BE header length | JSON header | body. The header is the small
-- part the scheduler's state machine reads (and the part a cursor read projects); the body is the
-- serialized task input, output, user event body or stream message, opaque to the engine. The
-- header of a topic-opening event (TASK_CREATED, WORKER_REGISTERED, ...) carries the namespace name;
-- the row carries tenant_namespace_id. Below, "payload" means the whole framed value. There is no
-- separate payload table: task inputs, outputs, user event bodies and stream messages of any size are
-- events. The application inlines bodies up to a cap (64 KiB) in the lifecycle event and writes larger
-- ones as a PAYLOAD event that the lifecycle event points to, so the common case stays one row and
-- the rare multi-megabyte output does not sit in the row every replay of the task touches. Postgres
-- side this costs nothing special: rows over 2 KiB TOAST into the chunk table's own TOAST relation,
-- which is dropped with the table. File side the exporter cuts a block whenever the size threshold is
-- crossed, so an oversize event becomes a block of its own and never bloats the block its small
-- neighbours share; the first-key block index works unchanged.
--
-- Event references. Anything that points at a body points at an event:
--   (chunk_id, tenant_namespace_id, topic_id, event_id)
-- The chunk id is known to the writer (it is the active chunk) and the tenant_namespace_id is the writer's
-- placement, so the reference resolves without a view lookup: a primary-key probe while the chunk is
-- in Postgres, a block-index lookup and one ranged GET once it is in the object store. This replaces
-- v1's payload_reference_id: a durable RUN result that becomes a child task's input is referenced from
-- the child's TASK_CREATED event, not copied. View rows store the two references the engine needs
-- constantly, created_event_id and finalized_event_id, next to chunk_ranges (the view row carries the
-- namespace, so the probe has its tenant_namespace_id). A body written straight to object storage by the
-- ingest plane is still an event, whose payload is the object key.
-- Measured on Postgres 15 with 1M ~1.3 KB task-event documents, batched 500-row inserts, the same
-- documents for every variant, best of two runs (payload-bench report, 2026-12-02):
--                          jsonb      bytea      json(text)
--   insert 1M rows         25.2 s     12.8 s     16.5 s     bytea 1.96x the rows/s of jsonb
--   WAL written            1764 MB    1557 MB    1557 MB    12% less
--   heap size              1639 MB    1508 MB    1508 MB    8% smaller (jsonb binary form is 16% wider than the text)
--   export, binary COPY    9.4 s      3.1 s      2.4 s      3.1x faster: no jsonb_out per row on the server
--   export + client parse  18.0 s     4.2 s      11.2 s
--   replay p50 / p99       0.143/0.205 ms   0.078/0.139 ms
--   zstd-3 object, 100k    26.5 MB    26.1 MB    26.1 MB    jsonb's higher nominal ratio is whitespace it adds; the object is 1.6% larger
-- Where the jsonb cost sits: jsonb_in runs during Bind (parse + build the binary tree, ~8 us per
-- document, invisible to pg_stat_statements) and jsonb_out runs on every export and replay row. At
-- this size no tuple TOASTs, so STORAGE EXTERNAL/MAIN change nothing; over 2 KiB, EXTERNAL doubles WAL.
-- Nothing in Postgres queries into the payload (views carry every queryable field), so bytea gives up
-- nothing but psql readability (use convert_from(payload, 'UTF8')::jsonb when debugging) and buys the
-- numbers above on the hottest insert and the whole export path.
CREATE TABLE v2_stream_event (
    tenant_namespace_id  bigint       NOT NULL,         -- v2_tenant_namespace.id of the event's namespace
    topic_id             uuid         NOT NULL,         -- UUIDv7: the resource's id, or the topic_id its row minted
    id                   bigint       NOT NULL,         -- DEFAULT nextval('v2_event_id_s{partition}') on each copy
    kind                 smallint     NOT NULL,
    inserted_at          timestamptz  NOT NULL DEFAULT now(),
    payload              bytea        NOT NULL,
    CONSTRAINT v2_stream_event_pkey PRIMARY KEY (tenant_namespace_id, topic_id, id),
    CONSTRAINT v2_stream_event_topic_uuid7_check CHECK (v2_is_uuid7(topic_id))
);

-- Three access paths, two indexes, both copied onto every chunk table by v2_precreate_chunk
-- (LIKE ... INCLUDING INDEXES) and dropped with it. Measured on a 5M-row chunk-shaped table with 200
-- namespaces (one of them 30 % of the rows), UUIDv7 topics and ~1 KB payloads (tail POC B3,
-- 2026-12-10, hack/v2tail/cmd/nskey; the previous shape, PK (tenant_id, topic_id, id) + btree (id) +
-- btree (tenant_namespace_id, id), measured alongside):
--   1. Topic replay: the primary key, one range per (tenant_namespace_id, topic_id). 13 buffers, 0.85 to
--      1.2 ms p50 warm for a 10-event topic.
--   2. Cursor read, the read every consumer runs, owner and standby alike:
--      WHERE tenant_namespace_id = $ns AND id > $pos ORDER BY id LIMIT n through the index below, from the
--      position the consumer checkpointed for that namespace (v2_namespace_consumer). It serves the
--      ordered LIMIT, the bounded range (the hole re-read: id > $applied AND id <= $readPos) and the
--      startup catch-up as plain index scans; the primary key cannot serve it because the reader must
--      find topics it does not know yet. An owner serving many namespaces on a partition issues their
--      reads as ONE batch per poll sharing one pg_current_snapshot() before and one
--      pg_current_xact_id() after: an idle namespace costs one empty probe (3 buffers, 5 to 6 us), so
--      10 / 100 / 500 idle namespaces are 0.6 / 3.5 to 3.7 / 16 to 18 ms per batch (30 / 300 /
--      1,500 buffers); 5,000 events behind, 1.4 / 6.0 to 6.4 / 20 to 23 ms. A full 1000-row page is
--      ~1,000 buffers and ~1 ms for a cold namespace, ~580 buffers for the hot one; a 10-namespace
--      catch-up of 10,000 rows is 9 to 11 ms. Under 16 concurrent writers with 0 to 50 ms pre-commit
--      sleeps and 1 % rollbacks at 4.8k events/s, a reader serving 200 namespaces in one batch per
--      poll missed 0 of 574k committed events over two 60 s runs (commit-to-visible p50 12 ms, p99 32
--      to 35 ms; commit-to-confirmed-below-applied p50 51 ms, p99 91 to 111 ms; 402 statements per
--      poll at p50 8.2 ms). No planner care: there is no competing (id) index, the namespace index is
--      the only ordered path for a namespace, and a never-analyzed chunk table uses it.
--   3. Export: the exporter walks the primary key, so the object holds each namespace's topics
--      contiguously and the block index is keyed by (tenant_namespace_id, topic_id), 24 bytes per block.
-- There is no btree on (id) and no partition-wide read: the owner reads each of its namespaces by
-- its own cursor (event-sourced scheduler design, rev 6). Cost against the previous shape (1M rows,
-- 4 connections, 500 rows per transaction, two runs): WAL 1,291 to 1,324 bytes per row against 1,322
-- to 1,325 (dropping the id index and 8 bytes of key pays for itself; the spread is checkpoint
-- timing), indexes 99 MB per 1M rows (PK 61 + cursor 38) against 133 to 134 (PK 74 + id 21 + ns 38 to
-- 39), 296 + 177 MB on the 5M-row table, 52k to 72k rows/s for either shape on a loaded host.
CREATE INDEX v2_stream_event_tenant_namespace_idx ON v2_stream_event (tenant_namespace_id, id);

-- v2_stream_event_c{chunk_id}: see v2_precreate_chunk. Never partitioned, never updated, dropped by
-- v2_drop_chunk_table. Writers INSERT ... RETURNING id in batches of 100 to 1000 rows and apply the
-- batch to the views in the same transaction.


-- -----------------------------------------------------------------------------------------------------
-- 4. Configuration
-- -----------------------------------------------------------------------------------------------------

CREATE TYPE v2_task_version_kind AS ENUM ('TASK', 'DURABLE_TASK', 'DAG');
CREATE TYPE v2_sticky_strategy AS ENUM ('NONE', 'SOFT', 'HARD');
CREATE TYPE v2_paused_queue_behavior AS ENUM ('QUEUE', 'CANCEL', 'SKIP');
-- from v0 idempotency_method
CREATE TYPE v2_idempotency_method AS ENUM ('TTL', 'STATUS');
CREATE TYPE v2_concurrency_limit_strategy AS ENUM (
    'GROUP_ROUND_ROBIN', 'CANCEL_IN_PROGRESS', 'CANCEL_NEWEST', 'CANCEL_QUEUED_EXCEPT_NEWEST', 'CANCEL_QUEUED_EXCEPT_OLDEST'
);
-- from v0 "WorkerLabelComparator"
CREATE TYPE v2_worker_label_comparator AS ENUM (
    'EQUAL', 'NOT_EQUAL', 'GREATER_THAN', 'GREATER_THAN_OR_EQUAL', 'LESS_THAN', 'LESS_THAN_OR_EQUAL'
);
-- from v1_step_match_condition_kind; v2_wait_kind (section 5) is the kinds of an OPEN wait, which a
-- registered PARENT_OVERRIDE never becomes
CREATE TYPE v2_task_version_wait_kind AS ENUM ('SLEEP', 'USER_EVENT', 'PARENT_OVERRIDE');
-- what a satisfied wait does to the task: shared by v2_task_version_wait_condition and v2_wait_condition
CREATE TYPE v2_wait_action AS ENUM ('CREATE', 'QUEUE', 'CANCEL', 'SKIP');

-- v2_task_version and its child tables are the whole of Workflow + WorkflowVersion + Job + Step +
-- StepDesiredWorkerLabel + StepExpression + StepRateLimit + StepBatchConfig + StepSlotRequest +
-- StepMatchCondition + WorkflowConcurrency + v1_workflow_concurrency + v1_step_concurrency +
-- WorkflowTriggerEventRef.
--
-- One row per task definition. Roots are identified by (tenant_id, namespace, name); DAG steps are
-- child rows identified by (parent_task_version_id, step_readable_id). A DAG is a version row of kind
-- 'DAG' whose step rows are its children; the DAG operator runs the DAG row as a task and spawns one
-- task per step row. A task references exactly one version row, so "what is the configuration of this
-- task" is one primary-key lookup plus the policy child tables below. In v1 the same question is a
-- six-table join per task.
--
-- A definition (tenant_id, namespace, name) has one row per version string it was registered with,
-- each MUTABLE in place. Registration without a version overwrites the latest row (v0 when there
-- is none); registration with a version
-- overwrites that version's row, inserting it and making it the latest when it is new. Latest means
-- most recently registered, not highest; runs resolve the is_latest row, tasks reference their
-- version row by id for life. An overwrite bumps revision (the scheduler's cache key) and is skipped
-- when the checksum is unchanged; queue and action_id are snapshotted onto the task row so an
-- overwrite never moves a queued task. Steps are child rows of their version row, upserted by
-- step_readable_id and tombstoned when they disappear from the DAG, never deleted: active tasks
-- reference them. Pause is set on every version row of the definition. Deletion is a tombstone
-- (deleted_at); the unique indexes exclude tombstones so the name can be registered again.
--
-- Policies that were satellite tables (DAG edges, concurrency, rate limits, desired worker labels,
-- slot requests, wait conditions) are child tables keyed by task_version_id, one per v0/v1 table they
-- replace, defined after this table. A registration that changes the checksum replaces a version's
-- child rows wholesale in the registration transaction (delete, then insert); they are read once per
-- task at insert time (expressions) or once per revision by the scheduler (limits), never filtered on
-- in SQL. The child tables carry no foreign keys, so registration is a plain batch of inserts, and
-- nothing cascades: a version row is never deleted, only tombstoned, and its children stay with it.
-- The single-valued policies (batching, idempotency) are typed columns on the row itself.
--
-- The row and its children are the projection of TASK_VERSION_* events on the version's topic
-- (topic_id, not id: see below): the registration appends TASK_VERSION_PUT and publishes the wake-up
-- on the partition's subject, and the scheduler refreshes its cache from the event.
CREATE TABLE v2_task_version (
    tenant_id                  uuid                      NOT NULL,
    namespace                  text                      NOT NULL,
    -- log pointer: the row and its children are the projection of TASK_VERSION_* events on topic_id,
    -- written by the registration pipeline in the same batch as the event.
    -- NULL until the writer appends its event (phase 1 writes it from branch 3 on)
    last_event_id              bigint,
    chunk_ranges               int8range[],
    -- UUIDv4, deliberately: v0 workflow ids are copied into this column at cutover, and tasks
    -- reference it for life. It is therefore NOT the version's topic.
    id                         uuid                      NOT NULL DEFAULT gen_random_uuid(),
    -- the version's topic in the log, a UUIDv7 like every topic, minted by the writer that creates
    -- the row (the row is the mapping from version id to topic, as v2_rate_limit.topic_id is for keys)
    topic_id                   uuid                      NOT NULL DEFAULT v2_uuid7(),
    -- roots: the user-facing task or DAG name. steps: "<dag name>/<step_readable_id>"
    name                       text                      NOT NULL,
    kind                       v2_task_version_kind      NOT NULL,
    parent_task_version_id     uuid,                                          -- steps only: the DAG row
    step_readable_id           text,                                          -- steps only
    -- semver as the API sent it, normalized to a leading v; v0 when the API sent none
    version                    text                      NOT NULL DEFAULT 'v0',
    -- the version runs resolve to: the most recently registered one, exactly one per root name
    is_latest                  boolean                   NOT NULL DEFAULT true,
    -- bumped on every registration that changes the row; cache key for the scheduler
    revision                   bigint                    NOT NULL DEFAULT 1,
    checksum                   text                      NOT NULL,            -- of the registration request; an unchanged checksum skips the write

    -- execution
    action_id                  text,                                          -- NULL for DAG: the orchestrator runs in the engine
    queue                      text,                                          -- NULL means action_id
    schedule_timeout           interval                  NOT NULL DEFAULT INTERVAL '5 minutes',
    execution_timeout          interval                  NOT NULL DEFAULT INTERVAL '60 seconds',
    retries                    integer                   NOT NULL DEFAULT 0,
    retry_backoff_factor       double precision,
    retry_max_backoff          interval,
    default_priority           integer                   NOT NULL DEFAULT 1,
    sticky                     v2_sticky_strategy        NOT NULL DEFAULT 'NONE',

    -- batching (v1_step_batch_config); batch_max_size IS NULL means the task is not batched
    batch_max_size             integer,
    batch_max_interval         interval,
    batch_group_key            text,                                          -- CEL over the input
    batch_group_max_runs       integer,
    batch_broadcast_output     boolean                   NOT NULL DEFAULT false,

    -- idempotency (WorkflowVersion.idempotencyKeyExpression and companions)
    idempotency_key_expression text,                                          -- CEL over the input
    idempotency_key_ttl        interval,
    idempotency_method         v2_idempotency_method,

    -- DAG only: the step row the DAG operator runs when a step fails (the v0 on-failure Job)
    on_failure_task_version_id uuid,
    -- roots only: event keys that trigger a run; mirrored into v2_task_version_event_trigger for the lookup path
    event_triggers             text[],
    -- opaque user data, never read by the engine
    input_schema               jsonb,
    custom_user_data           jsonb,

    -- pause state (Workflow.isPaused and companions); paused_at IS NOT NULL means paused
    paused_at                  timestamptz,
    paused_cron_behavior       v2_paused_queue_behavior,
    paused_scheduled_behavior  v2_paused_queue_behavior,
    paused_queue_ttl           interval,

    created_at                 timestamptz               NOT NULL DEFAULT now(),
    updated_at                 timestamptz               NOT NULL DEFAULT now(),
    deleted_at                 timestamptz,

    CONSTRAINT v2_task_version_pkey PRIMARY KEY (id),
    CONSTRAINT v2_task_version_action_check CHECK (kind = 'DAG' OR action_id IS NOT NULL),
    CONSTRAINT v2_task_version_on_failure_check CHECK (kind = 'DAG' OR on_failure_task_version_id IS NULL),
    CONSTRAINT v2_task_version_step_check CHECK ((parent_task_version_id IS NULL) = (step_readable_id IS NULL)),
    CONSTRAINT v2_task_version_batch_check CHECK (
        batch_max_size IS NOT NULL
        OR (batch_max_interval IS NULL AND batch_group_key IS NULL AND batch_group_max_runs IS NULL AND NOT batch_broadcast_output)
    ),
    CONSTRAINT v2_task_version_idempotency_check CHECK (
        (idempotency_key_expression IS NULL) = (idempotency_method IS NULL)
        AND (idempotency_key_ttl IS NULL OR idempotency_key_expression IS NOT NULL)
    ),
    CONSTRAINT v2_task_version_pause_check CHECK (
        (paused_at IS NULL AND paused_cron_behavior IS NULL AND paused_scheduled_behavior IS NULL AND paused_queue_ttl IS NULL)
        OR (paused_at IS NOT NULL AND paused_cron_behavior IS NOT NULL AND paused_scheduled_behavior IS NOT NULL AND paused_queue_ttl IS NOT NULL)
    ),
    CONSTRAINT v2_task_version_namespace_check CHECK (length(namespace) > 0),
    CONSTRAINT v2_task_version_topic_uuid7_check CHECK (v2_is_uuid7(topic_id))
);

-- resolve a root name to the version runs use (trigger, cron, schedule, API run)
CREATE UNIQUE INDEX v2_task_version_latest_idx ON v2_task_version (tenant_id, namespace, name)
    WHERE is_latest AND parent_task_version_id IS NULL AND deleted_at IS NULL;
-- resolve a root name and version to its row (registration)
CREATE UNIQUE INDEX v2_task_version_version_idx ON v2_task_version (tenant_id, namespace, name, version)
    WHERE parent_task_version_id IS NULL AND deleted_at IS NULL;
-- resolve a step within its DAG (registration upsert, orchestrator spawn)
CREATE UNIQUE INDEX v2_task_version_step_idx ON v2_task_version (parent_task_version_id, step_readable_id)
    WHERE parent_task_version_id IS NOT NULL AND deleted_at IS NULL;

-- Registration rewrites the row in place; fillfactor leaves room for those updates to stay HOT.
ALTER TABLE v2_task_version SET (fillfactor = 80);

-- The policy child tables. Every primary key starts with task_version_id, so a version's policy is one
-- index range per table; rows are replaced wholesale by registration and never updated in place.

-- from v0 "_StepOrder" ("A" = parent Step, "B" = child Step): the edges of a DAG, one row per
-- (step, parent) pair, keyed by the DAG's version row so the whole shape is one range read.
CREATE TABLE v2_task_version_step_parent (
    task_version_id              uuid  NOT NULL,                              -- the DAG row
    step_task_version_id         uuid  NOT NULL,                              -- a step row of that DAG
    parent_step_task_version_id  uuid  NOT NULL,                              -- another step row of that DAG
    CONSTRAINT v2_task_version_step_parent_pkey PRIMARY KEY (task_version_id, step_task_version_id, parent_step_task_version_id)
);

-- from v1_step_concurrency and "WorkflowConcurrency". position is the order a task holds the
-- strategies in, as v1 peels next_strategy_ids. shared_strategy_name names a v2_concurrency_strategy of
-- the same namespace, whose limit then applies and whose columns are not copied here.
CREATE TABLE v2_task_version_concurrency (
    task_version_id       uuid                           NOT NULL,
    position              smallint                       NOT NULL,
    strategy              v2_concurrency_limit_strategy,
    expression            text,                                                -- CEL over the input: the group key
    max_runs              integer,
    max_runs_expression   text,                                                -- CEL over the input; NULL means max_runs applies
    shared_strategy_name  text,
    CONSTRAINT v2_task_version_concurrency_pkey PRIMARY KEY (task_version_id, position),
    CONSTRAINT v2_task_version_concurrency_check CHECK (
        shared_strategy_name IS NOT NULL
        OR (strategy IS NOT NULL AND expression IS NOT NULL AND (max_runs IS NOT NULL OR max_runs_expression IS NOT NULL))
    )
);

-- from v0 "StepRateLimit" and the DYNAMIC_RATE_LIMIT_* "StepExpression" rows: one row per limit a
-- task consumes. key is the limit's name as the SDK sent it; key_expression and units_expression,
-- when set, are CEL over the input and override key and units when the task is inserted; likewise
-- limit_expression and duration_expression override limit_value and duration (v1 supports all four
-- dynamic forms, and the SDK sends them on CreateTaskRateLimit).
CREATE TABLE v2_task_version_rate_limit (
    task_version_id   uuid     NOT NULL,
    key               text     NOT NULL,
    key_expression    text,
    units             integer  NOT NULL DEFAULT 1,
    units_expression  text,
    limit_value       integer,                                                 -- NULL: the v2_rate_limit row's limit applies
    limit_expression  text,                                                    -- CEL over the input; v1 DYNAMIC_RATE_LIMIT_VALUE
    duration          text,                                                    -- SECOND, MINUTE, HOUR, ...; NULL: the v2_rate_limit row's window applies
    duration_expression text,                                                  -- CEL over the input; v1 DYNAMIC_RATE_LIMIT_WINDOW
    CONSTRAINT v2_task_version_rate_limit_pkey PRIMARY KEY (task_version_id, key)
);

-- from v0 "StepDesiredWorkerLabel"
CREATE TABLE v2_task_version_desired_worker_label (
    task_version_id  uuid                        NOT NULL,
    key              text                        NOT NULL,
    str_value        text,
    int_value        integer,
    required         boolean                     NOT NULL,
    comparator       v2_worker_label_comparator  NOT NULL,
    weight           integer                     NOT NULL,
    CONSTRAINT v2_task_version_desired_worker_label_pkey PRIMARY KEY (task_version_id, key),
    CONSTRAINT v2_task_version_desired_worker_label_value_check CHECK ((str_value IS NULL) <> (int_value IS NULL))
);

-- from v1_step_slot_request; the default slot is implied and never has a row
CREATE TABLE v2_task_version_slot_request (
    task_version_id  uuid     NOT NULL,
    slot_type        text     NOT NULL,
    units            integer  NOT NULL,
    CONSTRAINT v2_task_version_slot_request_pkey PRIMARY KEY (task_version_id, slot_type)
);

-- from v1_step_match_condition: the conditions a task of this version registers in v2_wait_condition
-- when it is created (SLEEP, USER_EVENT) or that the DAG operator evaluates against a parent's output
-- (PARENT_OVERRIDE). position orders them; or_group_id groups the alternatives of one OR.
CREATE TABLE v2_task_version_wait_condition (
    task_version_id     uuid                       NOT NULL,
    position            smallint                   NOT NULL,
    kind                v2_task_version_wait_kind  NOT NULL,
    readable_data_key   text                       NOT NULL,
    action              v2_wait_action             NOT NULL DEFAULT 'CREATE',
    or_group_id         uuid                       NOT NULL,
    expression          text,                                                  -- CEL over the condition's data
    sleep_duration      interval,                                              -- SLEEP
    event_key           text,                                                  -- USER_EVENT
    parent_readable_id  text,                                                  -- PARENT_OVERRIDE
    CONSTRAINT v2_task_version_wait_condition_pkey PRIMARY KEY (task_version_id, position),
    CONSTRAINT v2_task_version_wait_condition_kind_check CHECK (
        (kind = 'SLEEP' AND sleep_duration IS NOT NULL)
        OR (kind = 'USER_EVENT' AND event_key IS NOT NULL)
        OR (kind = 'PARENT_OVERRIDE' AND parent_readable_id IS NOT NULL)
    )
);

-- event key -> task versions to run. Rewritten by the registration transaction, so a lookup never has
-- to consult the version row's event_triggers. Primary key order is the lookup: a user event on a
-- namespace resolves its triggers with one index range.
CREATE TABLE v2_task_version_event_trigger (
    tenant_id        uuid  NOT NULL,
    namespace        text  NOT NULL,
    event_key        text  NOT NULL,
    task_version_id  uuid  NOT NULL,
    CONSTRAINT v2_task_version_event_trigger_pkey PRIMARY KEY (tenant_id, namespace, event_key, task_version_id)
);

CREATE INDEX v2_task_version_event_trigger_task_version_idx ON v2_task_version_event_trigger (task_version_id);

-- Shared (formerly tenant-scoped) concurrency strategies, referenced by name from
-- v2_task_version_concurrency.shared_strategy_name. Scoped to the namespace, not the tenant: a limit is
-- enforced by exactly one single-threaded scheduler, and the scheduler is per namespace. Mutable in
-- place; the scheduler reloads it from the CONCURRENCY_STRATEGY_* event on its topic.
CREATE TABLE v2_concurrency_strategy (
    tenant_id            uuid                           NOT NULL,
    namespace            text                           NOT NULL,
    last_event_id        bigint                         NOT NULL,
    chunk_ranges         int8range[]                    NOT NULL,
    name                 text                           NOT NULL,
    -- the topic CONCURRENCY_STRATEGY_* events are on, a UUIDv7 minted by the writer that creates the
    -- row (the same batch appends the first event on it); this row is the mapping from the name to
    -- the topic, and the row is the topic's projection
    topic_id             uuid                           NOT NULL,
    strategy             v2_concurrency_limit_strategy  NOT NULL,
    expression           text                           NOT NULL,
    max_runs             integer                        NOT NULL,
    max_runs_expression  text,
    created_at           timestamptz                    NOT NULL DEFAULT now(),
    updated_at           timestamptz                    NOT NULL DEFAULT now(),
    CONSTRAINT v2_concurrency_strategy_pkey PRIMARY KEY (tenant_id, namespace, name),
    CONSTRAINT v2_concurrency_strategy_topic_uuid7_check CHECK (v2_is_uuid7(topic_id))
);


-- -----------------------------------------------------------------------------------------------------
-- 5. Views
-- -----------------------------------------------------------------------------------------------------
--
-- A view is the projection of one topic's events onto a row. Every view row carries:
--   last_event_id  the id of the last event applied; an event is applied only if its id is greater,
--                  which makes re-applying a batch after a retry a no-op
--   chunk_ranges   the chunks the topic has events in, as ordered int8ranges over chunk ids
--                  (v2_append_chunk). Chunk ids are consecutive within a partition and a topic lives
--                  on one partition, so a task that finishes inside one chunk holds one single-element
--                  range, a 24-hour durable task one range of ~100 chunks, and a topic that never
--                  stops (a tenant's user-event firehose) still one range. The column is bounded by
--                  the number of gaps in a topic's activity, not by its age.
-- The view row is therefore also the per-topic index into the log: replay = read the row, then one
-- range read (Postgres) or one ranged GET (object store) per chunk in the ranges. Topics that need no
-- projected state can skip the view entirely and enumerate their partition's chunks through
-- v2_stream_chunk (partition_id, id) instead.
-- The same two columns sit on every other table that projects a topic (v2_worker, v2_task_version,
-- the triggers, rate limits and strategies of section 7, and the rows that belong to another topic's
-- projection: v2_wait_condition, v2_idempotency_key): the scheduler's tail reader skips an event at or
-- before the row's pointer, which is what makes re-reading the log after a snapshot a no-op. Every such
-- table begins with tenant_id, namespace, last_event_id, chunk_ranges, then its primary key (header).

CREATE TYPE v2_run_status AS ENUM (
    'QUEUED',                  -- eligible for assignment
    'BLOCKED_BY_CONCURRENCY',  -- waiting on a concurrency slot
    'BLOCKED_BY_RATE_LIMIT',   -- waiting on a rate limit window
    'WAITING_FOR_RETRY',       -- waiting on retry_after
    'WAITING_FOR_CONDITIONS',  -- waiting on v2_wait_condition rows (user events, sleeps, parents)
    'PAUSED',                  -- the task version is paused (v2_task_version.paused_at)
    'ASSIGNED',                -- sent to a worker, not yet acked
    'RUNNING'                  -- acked by the worker
);

CREATE TYPE v2_run_final_status AS ENUM ('COMPLETED', 'FAILED', 'CANCELLED', 'SKIPPED');

-- One row per task that is not yet finalized. This single table replaces v1_task (for live rows),
-- v1_queue_item, v1_rate_limited_queue_items, v1_batched_queue_item, v1_paused_workflow_queue_item,
-- v1_retry_queue_item, v1_task_runtime, v1_task_runtime_slot and v1_concurrency_slot. In v1 a task
-- moved between those tables as its state changed (one delete plus one insert per hop, each with
-- its own indexes); here a state change is one HOT update of one row.
--
-- Not partitioned: the row count is the number of in-flight tasks (at 1k tasks/s with a 10 s median
-- lifetime that is ~10k rows, with durable tasks perhaps ~1M), rows leave on finalize, and the table
-- has no retention. Partitioning would only add a key column.
--
-- Indexes are on immutable columns only. status, worker_id, timeout_at, retry_after and the other
-- mutable columns are deliberately unindexed: the namespace scheduler holds queues, slots and timers
-- in memory and rebuilds them from a scan of its namespaces on takeover (v2_active_runs_tenant_namespace_idx),
-- so there is no poller that needs them, and leaving them unindexed means every update is HOT.
-- fillfactor 70 leaves room on the page for those HOT chains between vacuums.
--
-- Not stored here: input (in the TASK_CREATED event, located by created_event_id and lower(chunk_ranges[1])),
-- the task's own configuration beyond the two snapshotted fields (one lookup through task_version_id),
-- its creation time (v2_uuid7_timestamp(id)).
CREATE TABLE v2_active_runs (
    tenant_id              uuid                 NOT NULL,
    namespace              text                 NOT NULL,
    -- log pointer
    last_event_id          bigint               NOT NULL,
    chunk_ranges           int8range[]          NOT NULL,
    id                     uuid                 NOT NULL,            -- UUIDv7; also the topic id
    task_version_id        uuid                 NOT NULL,
    status                 v2_run_status       NOT NULL DEFAULT 'QUEUED',

    -- place in the spawn tree. root_task_id is what the API calls the run; for a single task it is
    -- the task itself, for a DAG step it is the orchestrator (or the orchestrator's root).
    root_task_id           uuid                 NOT NULL,
    parent_task_id         uuid,
    child_index            integer,
    child_key              text,
    display_name           text                 NOT NULL,

    -- scheduling inputs, evaluated at insert and immutable afterwards. action_id and queue are
    -- snapshotted from the (mutable) version row so a queued task cannot move under the in-memory queue.
    action_id              text,
    queue                  text,
    priority               integer              NOT NULL DEFAULT 1,
    sticky                 v2_sticky_strategy   NOT NULL DEFAULT 'NONE',
    desired_worker_id      uuid,
    desired_worker_labels  jsonb,
    concurrency_keys       text[],                                   -- evaluated v2_task_version_concurrency rows, in position order
    concurrency_max_runs   integer[],                                -- parallel; NULL element: the row's static max_runs applies
    rate_limit_keys        text[],                                   -- evaluated v2_task_version_rate_limit rows
    rate_limit_units       integer[],                                -- parallel to rate_limit_keys
    batch_key              text,
    schedule_timeout_at    timestamptz          NOT NULL,
    idempotency_key        text,
    triggering_event_id    uuid,
    created_event_id       bigint               NOT NULL,            -- the TASK_CREATED event, in the first chunk; holds or references the input
    additional_metadata    jsonb,

    -- projected state
    retry_count            integer              NOT NULL DEFAULT 0,
    app_retry_count        integer              NOT NULL DEFAULT 0,
    internal_retry_count   integer              NOT NULL DEFAULT 0,
    retry_after            timestamptz,
    worker_id              uuid,
    batch_id               uuid,
    assigned_at            timestamptz,
    started_at             timestamptz,
    timeout_at             timestamptz,

    CONSTRAINT v2_active_runs_pkey PRIMARY KEY (id),
    CONSTRAINT v2_active_runs_id_uuid7_check CHECK (v2_is_uuid7(id))
);

-- takeover scan: every live task of a namespace, in creation order
CREATE INDEX v2_active_runs_tenant_namespace_idx ON v2_active_runs (tenant_id, namespace, id);

-- vacuum_truncate off: vacuuming the table empty would truncate it to zero pages, the planner would
-- then cache a sequential scan for its primary key lookups, and keep it while the table refills
ALTER TABLE v2_active_runs SET (
    fillfactor = 70,
    autovacuum_vacuum_scale_factor = '0.05',
    autovacuum_analyze_scale_factor = '0.05',
    autovacuum_vacuum_threshold = '50',
    autovacuum_analyze_threshold = '50',
    autovacuum_vacuum_cost_delay = '2',
    autovacuum_vacuum_cost_limit = '2000',
    vacuum_truncate = false
);

-- One row per finalized task, written once when the active row is deleted. Partitioned BY RANGE on
-- the UUIDv7 id (one partition per UTC day of task creation, see create_v2_uuid7_range_partition):
--   * a lookup by id alone prunes to one partition, so the primary key is just (id) and no caller
--     has to carry an inserted_at around, unlike v1's (id, inserted_at) keys;
--   * retention is DROP PARTITION, no deletes;
--   * the uuid range doubles as the retention key, by creation time as in v1.
-- No secondary indexes: listing, filtering and aggregation are the OLAP database's job. The row holds
-- what the core engine needs after finalization: the pointers to the creation and final events for
-- parents and durable replays, and the chunk list for the task detail page. last_event_id is kept
-- separately from finalized_event_id because a late event (a log line after completion) moves it.
CREATE TABLE v2_finalized_runs (
    tenant_id            uuid                   NOT NULL,
    namespace            text                   NOT NULL,
    last_event_id        bigint                 NOT NULL,
    chunk_ranges         int8range[]            NOT NULL,
    id                   uuid                   NOT NULL,
    task_version_id      uuid                   NOT NULL,
    status               v2_run_final_status    NOT NULL,
    root_task_id         uuid                   NOT NULL,
    parent_task_id       uuid,
    child_index          integer,
    child_key            text,
    display_name         text                   NOT NULL,
    retry_count          integer                NOT NULL,
    worker_id            uuid,
    started_at           timestamptz,
    finalized_at         timestamptz            NOT NULL,
    error_message        text,
    -- additional_metadata is not copied here (hundreds of GB on some shards): it is read from the
    -- TASK_CREATED event through created_event_id, which is on the log's offload path
    created_event_id     bigint                 NOT NULL,          -- the TASK_CREATED event, in the first chunk
    finalized_event_id   bigint                 NOT NULL,          -- the final lifecycle event; holds or references the output
    triggering_event_id  uuid,
    additional_metadata  jsonb,                                     -- the run's list filters, kept from its active row
    CONSTRAINT v2_finalized_runs_pkey PRIMARY KEY (id),
    CONSTRAINT v2_finalized_runs_id_uuid7_check CHECK (v2_is_uuid7(id))
) PARTITION BY RANGE (id);

-- Durable task bookkeeping: the counters v1 kept in v1_durable_event_log_file. The entries themselves
-- (v1_durable_event_log_entry, _branch_point) are events on the task's topic (DURABLE_ENTRY_*), so
-- a replay of a durable task is a replay of its topic filtered by kind. snapshot bounds that replay:
-- a resume reads only chunk ids at or after snapshot_event_id. Rows leave on finalize; the finalized
-- view's chunk_ranges still locate the full history.
CREATE TABLE v2_durable_log_view (
    tenant_id               uuid         NOT NULL,
    namespace               text         NOT NULL,
    last_event_id           bigint       NOT NULL,
    chunk_ranges            int8range[]  NOT NULL,
    task_id                 uuid         NOT NULL,
    -- publisher epoch: bumped on every invocation, carried by every DURABLE_* event the invocation
    -- writes, so an event from a superseded invocation is rejected on apply
    invocation_count        integer      NOT NULL DEFAULT 0,
    latest_node_id          bigint       NOT NULL DEFAULT 0,
    latest_branch_id        bigint       NOT NULL DEFAULT 0,
    latest_satisfied_order  bigint       NOT NULL DEFAULT 0,
    snapshot                jsonb,
    snapshot_event_id       bigint,
    CONSTRAINT v2_durable_log_view_pkey PRIMARY KEY (task_id),
    CONSTRAINT v2_durable_log_view_id_uuid7_check CHECK (v2_is_uuid7(task_id))
);

-- vacuum_truncate off: see v2_active_runs
ALTER TABLE v2_durable_log_view SET (
    fillfactor = 70,
    autovacuum_vacuum_scale_factor = '0.05',
    autovacuum_analyze_scale_factor = '0.05',
    autovacuum_vacuum_threshold = '50',
    autovacuum_analyze_threshold = '50',
    autovacuum_vacuum_cost_delay = '2',
    autovacuum_vacuum_cost_limit = '2000',
    vacuum_truncate = false
);

CREATE TYPE v2_wait_kind AS ENUM ('USER_EVENT', 'SLEEP', 'TASK_COMPLETION');

-- Open wait conditions: what a task is waiting for. Replaces v1_match, v1_match_condition and
-- v1_durable_sleep. Insert on register, delete on satisfy or cancel, never update: the data a
-- satisfied condition contributes is written into the WAIT_SATISFIED event and the aggregate is held
-- by the task's scheduler, so there is no is_satisfied flag and no existing_data column to grow.
--
-- Matching is single-threaded per namespace: a user event arrives on its (tenant, namespace), the
-- scheduler looks up open USER_EVENT conditions by key (in memory, loaded through the event_key
-- index on takeover), writes WAIT_SATISFIED events and deletes the rows in one transaction. No
-- FOR UPDATE across tenants, no cross-partition locking. A consequence worth stating: events match
-- only within a namespace.
CREATE TABLE v2_wait_condition (
    tenant_id          uuid            NOT NULL,
    namespace          text            NOT NULL,
    -- log pointer: the event on the waiting task's topic that created this row (WAIT_REGISTERED once
    -- it exists; until then the event of the batch that registered the wait). The row is never
    -- updated, so this is also the id a replay of that event is a no-op at
    last_event_id      bigint          NOT NULL,
    chunk_ranges       int8range[]     NOT NULL,
    task_id            uuid            NOT NULL,          -- the waiting task
    id                 bigint          GENERATED ALWAYS AS IDENTITY,
    durable_node_id    bigint,                            -- the durable log entry this resolves, if any
    kind               v2_wait_kind    NOT NULL,
    or_group_id        uuid            NOT NULL,
    action             v2_wait_action  NOT NULL DEFAULT 'QUEUE',
    readable_data_key  text            NOT NULL,
    expression         text,
    event_key          text,                              -- USER_EVENT
    wait_for_task_id   uuid,                              -- TASK_COMPLETION
    sleep_until        timestamptz,                       -- SLEEP
    registered_at      timestamptz     NOT NULL DEFAULT now(),
    CONSTRAINT v2_wait_condition_pkey PRIMARY KEY (task_id, id),
    CONSTRAINT v2_wait_condition_kind_check CHECK (
        (kind = 'USER_EVENT' AND event_key IS NOT NULL)
        OR (kind = 'SLEEP' AND sleep_until IS NOT NULL)
        OR (kind = 'TASK_COMPLETION' AND wait_for_task_id IS NOT NULL)
    )
);

CREATE INDEX v2_wait_condition_event_key_idx ON v2_wait_condition (tenant_id, namespace, event_key) WHERE kind = 'USER_EVENT';
CREATE INDEX v2_wait_condition_sleep_idx ON v2_wait_condition (tenant_id, namespace, sleep_until) WHERE kind = 'SLEEP';
CREATE INDEX v2_wait_condition_task_completion_idx ON v2_wait_condition (wait_for_task_id) WHERE kind = 'TASK_COMPLETION';
-- takeover scan
CREATE INDEX v2_wait_condition_tenant_namespace_idx ON v2_wait_condition (tenant_id, namespace, id);

-- vacuum_truncate off: see v2_active_runs
ALTER TABLE v2_wait_condition SET (
    autovacuum_vacuum_scale_factor = '0.05',
    autovacuum_analyze_scale_factor = '0.05',
    autovacuum_vacuum_threshold = '50',
    autovacuum_analyze_threshold = '50',
    autovacuum_vacuum_cost_delay = '2',
    autovacuum_vacuum_cost_limit = '2000',
    vacuum_truncate = false
);

-- -----------------------------------------------------------------------------------------------------
-- 5b. OLAP read table
-- -----------------------------------------------------------------------------------------------------
--
-- The one table the LIST endpoints of the API read (docs/plans/v2-phase1/05b-olap-core.md). Every GET
-- (a run, a task, its activity, a DAG's shape, a user event) reads the core views and the log; only
-- listing, filtering and counting runs go through this table, and a list is one statement over these
-- rows and the namespace's events above the OLAP writer's checkpoint (v2_namespace_consumer, role
-- OLAP), the latter read from the open chunk through the cursor index: everything at or below the
-- checkpoint is here, everything above it is in the tail, a row in both is taken from here and
-- overridden only by a tail event above its pointer. Written by the controllers' OLAP process, which
-- follows every namespace's log with the scheduler's reader (pkg/scheduling/v2.Follower); never by the
-- hot path.
--
-- There is no table of user events (Alexander, 2026-12-14): a user event is one USER_EVENT_RECEIVED row
-- of the log whose topic is its own UUIDv7 id, so within a namespace the chunk tables' primary key
-- (tenant_namespace_id, topic_id, id) already orders user events by time, and the events list, the
-- event GET and the key / metadata filters read the log directly: the chunks whose time window
-- overlaps the requested range, newest first, a few at a time in parallel, merged by topic id in Go
-- (pkg/repository/v2/olap_events.go). The runs an event triggered are the rows below with its id in
-- triggering_event_id.
--
-- The row holds the SEARCH columns and the two timestamps a listed row shows (Alexander, 2026-12-14):
-- a column is here because a v1 list filter, sort or metric reads it
-- (api-contracts/openapi/paths/v1/workflow-runs/workflow_run.yaml), because it locates the row's
-- events in the log, or because it is started_at / finished_at. Everything else a listed row shows
-- (display name, error, attempt, the root of the spawn tree) is joined at read time: the display name
-- from v2_task_version, the rest from the TASK_CREATED header and the task's lifecycle events, read by
-- primary key in the chunks the row names, one pipelined batch per page. A row whose chunks are no
-- longer in Postgres lists with those fields empty (the object-store read path is not on this base).
-- The table does not begin with the four pointer columns of rule 10: the namespace is derivable
-- through tenant_namespace_id, and the chunk list is two chunk ids, because a run's events live in
-- the consecutive chunks between the chunk of its creation and the chunk of its final event, one
-- chunk either side included (a writer whose placement cache has not seen a roll still writes to the
-- previous chunk through the seal grace, so one task's events can cross a roll in either direction).
--
-- Partitioned BY RANGE on the UUIDv7 id by UTC day, as v2_finalized_runs
-- (create_v2_uuid7_range_partition; retention is DROP PARTITION; the scheduler pool's partition tick
-- creates them beside the finalized view's). The writer applies an event only when last_event_id is
-- below it, so a batch replayed after a crash between the write and the checkpoint is a no-op.

-- The API's five statuses (V1TaskStatus). v2_run_status and v2_run_final_status are the engine's finer
-- states; the list filters on these, so they are stored as such rather than mapped on every read.
CREATE TYPE v2_olap_run_status AS ENUM ('QUEUED', 'RUNNING', 'COMPLETED', 'FAILED', 'CANCELLED');

-- One row per task run of every kind: a task, a durable task, a DAG orchestrator, a step. Replaces
-- v1_runs_olap, v1_tasks_olap, v1_dags_olap, v1_lookup_table_olap, v1_statuses_olap, v1_dag_to_task_olap,
-- v1_event_to_run_olap and the payload copies: the UUIDv7 carries the creation time (no inserted_at in
-- the key, no lookup table from an external id), the tree is the parent id every run row has (a DAG
-- run's tasks are its children; no mapping table), the triggering event is a column (no event-to-run
-- table), and the input, output, error and attempt stay in the log, located by the pointers.
CREATE TABLE v2_olap_run (
    tenant_id            uuid                  NOT NULL,            -- every list is one tenant's; the first column of every list index
    tenant_namespace_id  bigint                NOT NULL,            -- the chunk tables' key (the namespace is v2_tenant_namespace)
    last_event_id        bigint                NOT NULL,            -- the pointer: the writer applies only an event above it
    created_chunk_id     bigint                NOT NULL,            -- the chunk of the TASK_CREATED event: the input, the root of the tree
    finalized_chunk_id   bigint,                                    -- the chunk of the final event: the output, the error; NULL while the run is live
    id                   uuid                  NOT NULL,            -- UUIDv7; the task id and topic; the sort key; since / until are id bounds
    task_version_id      uuid                  NOT NULL,            -- workflow_ids; the display name through v2_task_version
    kind                 v2_task_version_kind  NOT NULL,            -- only_tasks hides the DAG rows; the API's type and isDurable
    is_root              boolean               NOT NULL,            -- the default list shows the roots of the spawn tree (root_task_id = id in the header): a task, a DAG run, a spawned child; not a DAG's steps
    status               v2_olap_run_status    NOT NULL DEFAULT 'QUEUED',  -- statuses; the status and point metrics
    parent_task_id       uuid,                                      -- parent_task_external_id; a DAG run's tasks; the children v1 nests
    worker_id            uuid,                                      -- worker_id (the task list)
    triggering_event_id  uuid,                                      -- triggering_event_external_id; the events list's run summary
    created_event_id     bigint                NOT NULL,            -- the TASK_CREATED event, by primary key in created_chunk_id
    finalized_event_id   bigint,                                    -- the final lifecycle event, by primary key in finalized_chunk_id
    idempotency_key      text,                                      -- idempotency_keys
    additional_metadata  jsonb,                                     -- additional_metadata (@>, as v1_runs_olap), and the document a listed row shows
    started_at           timestamptz,                               -- the first TASK_STARTED; shown, not filtered
    finished_at          timestamptz,                               -- the final event's time; shown, not filtered
    CONSTRAINT v2_olap_run_pkey PRIMARY KEY (id),
    CONSTRAINT v2_olap_run_id_uuid7_check CHECK (v2_is_uuid7(id))
) PARTITION BY RANGE (id);

-- the tenant's runs newest first: since / until become id bounds (v2_uuid7_lower_bound), which prune
-- the day partitions, and the status filter is the next column of the second index so a window of one
-- status is one range per partition. Two indexes rather than one because the dashboard's default list
-- has no status filter, and a filtered list would otherwise walk every row of the window. The two
-- columns the list's root / task predicate reads ride along so the page total (include_num_pages) and
-- the metrics are index-only walks of the window. status is the one mutable indexed column, hence the
-- partitions' fillfactor (CreateOLAPPartitions).
CREATE INDEX v2_olap_run_tenant_idx ON v2_olap_run (tenant_id, id) INCLUDE (kind, is_root);
CREATE INDEX v2_olap_run_tenant_status_idx ON v2_olap_run (tenant_id, status, id) INCLUDE (kind, is_root);
-- workflow_ids: a run's version row is its workflow (v2_task_version.id is the v0 workflow id at cutover)
CREATE INDEX v2_olap_run_tenant_version_idx ON v2_olap_run (tenant_id, task_version_id, id);
-- a parent's children: a DAG run's tasks, parent_task_external_id, the children v1 nests under a
-- fan-out parent. Partial: roots are most rows and are never looked up this way.
CREATE INDEX v2_olap_run_parent_idx ON v2_olap_run (parent_task_id, id) WHERE parent_task_id IS NOT NULL;
-- the runs an event triggered: triggering_event_external_id and the events list's status summary
CREATE INDEX v2_olap_run_triggering_event_idx ON v2_olap_run (triggering_event_id) WHERE triggering_event_id IS NOT NULL;
-- idempotency_keys: the runs a key was claimed by (v1_runs_olap has the same column). Partial: most runs carry none.
CREATE INDEX v2_olap_run_idempotency_key_idx ON v2_olap_run (tenant_id, idempotency_key, id) WHERE idempotency_key IS NOT NULL;
-- additional_metadata @> filters, as v1_runs_olap; jsonb_path_ops is the smaller operator class and @>
-- is the only operator the filters use
CREATE INDEX v2_olap_run_additional_metadata_idx ON v2_olap_run USING gin (additional_metadata jsonb_path_ops);


-- -----------------------------------------------------------------------------------------------------
-- 6. Durable streams
-- -----------------------------------------------------------------------------------------------------
--
-- v1_stream_topic, v1_stream_message, v1_stream_payload and v1_stream_producer_cursor are replaced by
-- the log. A durable stream is a topic (UUIDv7) whose events have kind STREAM_MESSAGE, and this view
-- holds the per-stream state v1 kept on v1_stream_topic. Messages are events, so retention, offload
-- and replay are the chunk machinery, with nothing stream-specific.
--
-- The producer constraints v1 enforced, and how the log satisfies each:
--
--   1. Offsets are contiguous per stream and become visible in order. v1 reserved offsets from
--      last_offset under the topic row lock held until commit. v2 does exactly that on this row: a
--      publish batch runs UPDATE v2_stream_view SET last_offset = last_offset + n ... RETURNING, then
--      appends n events whose payloads carry offsets last_offset+1 .. last_offset+n. Because the row
--      lock is held to commit, commits to one stream are serialized, so within a stream event id
--      order, offset order and commit order are the same thing. A subscriber paging on event id (the
--      primary key of the chunk tables) therefore never skips an event that commits later with a
--      smaller id. Streams are the one topic kind in v2 that serializes its writers; tasks do not
--      need this because a task's writers are already serialized by its scheduler.
--   2. Producer dedup. Each message carries (producer_id, producer_seq); v2_stream_producer_cursor
--      keeps a producer's last stored seq, checked and advanced in the publish transaction, so a
--      retried publish is a no-op.
--   3. Reset. starting_offset is the offset a subscriber without a cursor starts after; a reset
--      sets it to last_offset.
--   4. Large payloads. A message body over the inline cap is written as a PAYLOAD event on the stream
--      topic ahead of the publish and the STREAM_MESSAGE event references it, as v1_stream_payload did.
--   5. Reads. A subscriber at cursor c reads events with id > c on the chunks in chunk_ranges, which for
--      a live stream is an index range on the open chunk. A cursor into an expired chunk is a gap,
--      reported as such, which is what a dropped v1_stream_message partition did implicitly.
--   6. Placement. A stream lives on its namespace's partition, so all of its events share one
--      sequence and one id order; a namespace move is the only time a stream's events span partitions,
--      and chunk_ranges still locates every one of them.
--
-- Every publish updates this row (last_offset, last_published_at, last_event_id, maybe chunk_ranges), so
-- it is sized for HOT updates and vacuumed aggressively like v1_stream_topic was.
CREATE TABLE v2_stream_view (
    tenant_id          uuid         NOT NULL,
    namespace          text         NOT NULL,
    last_event_id      bigint       NOT NULL DEFAULT 0,
    chunk_ranges       int8range[]  NOT NULL DEFAULT '{}',
    topic_id           uuid         NOT NULL,                      -- UUIDv7; the topic in the log
    name               text         NOT NULL,                      -- the user-facing stream name
    created_at         timestamptz  NOT NULL DEFAULT now(),
    last_published_at  timestamptz  NOT NULL DEFAULT now(),
    -- the last offset reserved; writers lock this row for the duration of the publish transaction
    last_offset        bigint       NOT NULL DEFAULT 0,
    -- subscribers without a cursor start after this offset
    starting_offset    bigint       NOT NULL DEFAULT 0,
    CONSTRAINT v2_stream_view_pkey PRIMARY KEY (topic_id),
    CONSTRAINT v2_stream_view_name_key UNIQUE (tenant_id, namespace, name),
    CONSTRAINT v2_stream_view_id_uuid7_check CHECK (v2_is_uuid7(topic_id))
);

ALTER TABLE v2_stream_view SET (
    fillfactor = 70,
    autovacuum_vacuum_scale_factor = '0.05',
    autovacuum_analyze_scale_factor = '0.05',
    autovacuum_vacuum_threshold = '50',
    autovacuum_analyze_threshold = '50',
    autovacuum_vacuum_cost_delay = '2',
    autovacuum_vacuum_cost_limit = '2000'
);

-- One row per (stream, producer) holding the producer's last stored seq. v1 bucketed these by day so
-- idle producers aged out with a partition drop; here the row is updated in place (it is written in
-- the same transaction that already locks the stream row) and idle rows are deleted by updated_at.
CREATE TABLE v2_stream_producer_cursor (
    topic_id     uuid         NOT NULL,
    producer_id  text         NOT NULL,
    last_seq     bigint       NOT NULL,
    updated_at   timestamptz  NOT NULL DEFAULT now(),
    CONSTRAINT v2_stream_producer_cursor_pkey PRIMARY KEY (topic_id, producer_id)
);

CREATE INDEX v2_stream_producer_cursor_idle_idx ON v2_stream_producer_cursor (updated_at);

ALTER TABLE v2_stream_producer_cursor SET (fillfactor = 70);


-- -----------------------------------------------------------------------------------------------------
-- 7. Triggers and tenant resources
-- -----------------------------------------------------------------------------------------------------

CREATE TYPE v2_trigger_method AS ENUM ('DEFAULT', 'API');

-- Crons. Owned by the namespace scheduler, which fires every row with next_fire_at <= now() on its
-- tick and advances next_fire_at in the same transaction as the TASK_CREATED append. No Ticker, no
-- per-cron lease: the partition claim is the lease. Bound to a task name so a cron always fires the
-- latest version. next_fire_at is rewritten on every fire: one update per fire per cron, which is
-- accepted; the fillfactor below leaves the page room for it to stay HOT.
CREATE TABLE v2_cron_trigger (
    tenant_id            uuid               NOT NULL,
    namespace            text               NOT NULL,
    -- log pointer: this row is the projection of the cron id's topic (CRON_PUT, CRON_FIRED, ...)
    last_event_id        bigint             NOT NULL,
    chunk_ranges         int8range[]        NOT NULL,
    id                   uuid               NOT NULL,                -- UUIDv7
    task_name            text               NOT NULL,
    name                 text               NOT NULL,                -- user-visible cron name
    cron                 text               NOT NULL,
    enabled              boolean            NOT NULL DEFAULT true,
    method               v2_trigger_method  NOT NULL DEFAULT 'DEFAULT',
    priority             integer            NOT NULL DEFAULT 1,
    input                jsonb,
    additional_metadata  jsonb,
    next_fire_at         timestamptz        NOT NULL,
    last_fired_at        timestamptz,
    created_at           timestamptz        NOT NULL DEFAULT now(),
    deleted_at           timestamptz,
    CONSTRAINT v2_cron_trigger_pkey PRIMARY KEY (id),
    CONSTRAINT v2_cron_trigger_id_uuid7_check CHECK (v2_is_uuid7(id))
);

CREATE UNIQUE INDEX v2_cron_trigger_name_idx ON v2_cron_trigger (tenant_id, namespace, task_name, name) WHERE deleted_at IS NULL;
-- the scheduler's tick: due crons of my namespaces
CREATE INDEX v2_cron_trigger_due_idx ON v2_cron_trigger (tenant_id, namespace, next_fire_at) WHERE enabled AND deleted_at IS NULL;

ALTER TABLE v2_cron_trigger SET (fillfactor = 80);

-- One-off schedules. Same ownership as crons; the row is deleted when it fires (the task's
-- TASK_CREATED event records the schedule id), so the table holds only the future.
CREATE TABLE v2_scheduled_trigger (
    tenant_id            uuid               NOT NULL,
    namespace            text               NOT NULL,
    -- log pointer: this row is the projection of the schedule id's topic (SCHEDULE_PUT, ...)
    last_event_id        bigint             NOT NULL,
    chunk_ranges         int8range[]        NOT NULL,
    id                   uuid               NOT NULL,                -- UUIDv7
    task_name            text               NOT NULL,
    trigger_at           timestamptz        NOT NULL,
    method               v2_trigger_method  NOT NULL DEFAULT 'DEFAULT',
    priority             integer            NOT NULL DEFAULT 1,
    input                jsonb,
    additional_metadata  jsonb,
    parent_task_id       uuid,
    child_index          integer,
    child_key            text,
    created_at           timestamptz        NOT NULL DEFAULT now(),
    CONSTRAINT v2_scheduled_trigger_pkey PRIMARY KEY (id),
    CONSTRAINT v2_scheduled_trigger_id_uuid7_check CHECK (v2_is_uuid7(id))
);

CREATE INDEX v2_scheduled_trigger_due_idx ON v2_scheduled_trigger (tenant_id, namespace, trigger_at);

-- Declarative event filters (v1_filter), keyed by task name so they survive re-registration.
CREATE TABLE v2_event_filter (
    tenant_id       uuid         NOT NULL,
    namespace       text         NOT NULL,
    -- log pointer: this row is the projection of the filter id's topic (FILTER_PUT, FILTER_DELETED)
    last_event_id   bigint       NOT NULL,
    chunk_ranges    int8range[]  NOT NULL,
    id              uuid         NOT NULL,                           -- UUIDv7
    task_name       text         NOT NULL,
    scope           text         NOT NULL,
    expression      text         NOT NULL,
    payload         jsonb        NOT NULL DEFAULT '{}'::jsonb,
    payload_hash    text         GENERATED ALWAYS AS (md5(payload::text)) STORED,
    is_declarative  boolean      NOT NULL DEFAULT false,
    created_at      timestamptz  NOT NULL DEFAULT now(),
    updated_at      timestamptz  NOT NULL DEFAULT now(),
    CONSTRAINT v2_event_filter_pkey PRIMARY KEY (id)
);

CREATE UNIQUE INDEX v2_event_filter_unique_idx ON v2_event_filter (tenant_id, namespace, task_name, scope, expression, payload_hash);
-- the match path: filters for (task, scope) when an event with that scope arrives
CREATE INDEX v2_event_filter_scope_idx ON v2_event_filter (tenant_id, namespace, task_name, scope);

-- Rate limit windows. The definition (limit_value, window_size, paused_until) is the projection of
-- RATE_LIMIT_* events on the key's topic (topic_id below). Admissions are not events of their own: a
-- TASK_ASSIGNED carries, per rate-limit key of the task, the units and the window it was admitted
-- into, and the assignment batch projects it here (value, window_start, last_event_id), so value is
-- a checkpoint of the admission events up to last_event_id, not a hot counter: a rebuild loads the
-- row and adds the units of every TASK_ASSIGNED after the pointer whose window is the current one.
-- Scoped to the namespace for the same reason as v2_concurrency_strategy. Replaces "RateLimit" and
-- v1_rate_limit_pause.
CREATE TABLE v2_rate_limit (
    tenant_id     uuid         NOT NULL,
    namespace     text         NOT NULL,
    last_event_id bigint       NOT NULL,
    chunk_ranges  int8range[]  NOT NULL,
    key           text         NOT NULL,
    -- the topic RATE_LIMIT_* events are on, a UUIDv7 minted by the writer that creates the row (the
    -- same batch appends the first event on it); this row is the mapping from the key to the topic
    topic_id      uuid         NOT NULL,
    limit_value   integer      NOT NULL,
    value         integer      NOT NULL,
    window_size   interval     NOT NULL,
    -- the start of the window value counts; an admission into a later window resets value
    window_start  timestamptz  NOT NULL DEFAULT now(),
    paused_until  timestamptz,
    CONSTRAINT v2_rate_limit_pkey PRIMARY KEY (tenant_id, namespace, key),
    CONSTRAINT v2_rate_limit_topic_uuid7_check CHECK (v2_is_uuid7(topic_id))
);

ALTER TABLE v2_rate_limit SET (fillfactor = 70);

-- Idempotency keys for task creation. Claimed in the TASK_CREATED transaction; expired rows are
-- deleted through the expires_at index.
CREATE TABLE v2_idempotency_key (
    tenant_id           uuid         NOT NULL,
    namespace           text         NOT NULL,
    -- log pointer: the TASK_CREATED event (on the claiming task's topic) that claimed the key; a
    -- replay of that event is a no-op here
    last_event_id       bigint       NOT NULL,
    chunk_ranges        int8range[]  NOT NULL,
    key                 text         NOT NULL,
    expires_at          timestamptz  NOT NULL,
    claimed_by_task_id  uuid,
    created_at          timestamptz  NOT NULL DEFAULT now(),
    CONSTRAINT v2_idempotency_key_pkey PRIMARY KEY (tenant_id, namespace, key)
);

CREATE INDEX v2_idempotency_key_expires_at_idx ON v2_idempotency_key (tenant_id, expires_at);

-- vacuum_truncate off: see v2_active_runs
ALTER TABLE v2_idempotency_key SET (vacuum_truncate = false);

-- Sections 8 to 13 are the v0 and v1 tables v2 carries over, translated to v2 conventions: snake_case
-- v2_ identifiers, timestamptz, explicit constraint names, foreign keys only between low-volume
-- configuration tables, namespace next to tenant_id wherever a worker or operator is involved, and
-- process liveness always resolved through v2_process.

-- -----------------------------------------------------------------------------------------------------
-- 8. Tenants, users and auth
-- -----------------------------------------------------------------------------------------------------

-- from v0 "TenantMemberRole"
CREATE TYPE v2_tenant_member_role AS ENUM ('OWNER', 'ADMIN', 'MEMBER', 'VIEWER');

-- from v0 "InviteLinkStatus"
CREATE TYPE v2_invite_link_status AS ENUM ('PENDING', 'ACCEPTED', 'REJECTED');

-- from v0 "Tenant". Dropped: controllerPartitionId, workerPartitionId, schedulerPartitionId
-- (partition assignment is v2_tenant_namespace + v2_process); canUpgradeV1 (v0 -> v1 upgrade flag);
-- version and uiVersion (the major engine version stays on the v0 "Tenant" row during the cutover,
-- and having a row here is what opts a tenant into v2); environment and onboardingData (unused);
-- dataRetentionPeriod (until tenant-level retention exists in v2).
CREATE TABLE v2_tenant (
    id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_at timestamptz,
    name text NOT NULL,
    slug text NOT NULL,
    analytics_opt_out boolean NOT NULL DEFAULT false,
    alert_member_emails boolean NOT NULL DEFAULT true,

    CONSTRAINT v2_tenant_pkey PRIMARY KEY (id)
);

-- from v0 "User"
CREATE TABLE v2_user (
    id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_at timestamptz,
    email text NOT NULL,
    email_verified boolean NOT NULL DEFAULT false,
    name text,

    CONSTRAINT v2_user_pkey PRIMARY KEY (id)
);

-- from v0 "UserOAuth"
CREATE TABLE v2_user_oauth (
    id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    user_id uuid NOT NULL,
    provider text NOT NULL,
    provider_user_id text NOT NULL,
    expires_at timestamptz,
    access_token bytea NOT NULL,
    refresh_token bytea,

    CONSTRAINT v2_user_oauth_pkey PRIMARY KEY (id),
    CONSTRAINT v2_user_oauth_user_id_fkey FOREIGN KEY (user_id) REFERENCES v2_user (id) ON DELETE CASCADE ON UPDATE CASCADE
);

-- from v0 "UserPassword" (had no primary key; user_id was unique, so it is the key here)
CREATE TABLE v2_user_password (
    user_id uuid NOT NULL,
    hash text NOT NULL,

    CONSTRAINT v2_user_password_pkey PRIMARY KEY (user_id),
    CONSTRAINT v2_user_password_user_id_fkey FOREIGN KEY (user_id) REFERENCES v2_user (id) ON DELETE CASCADE ON UPDATE CASCADE
);

-- from v0 "UserSession"
CREATE TABLE v2_user_session (
    id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    user_id uuid,
    data jsonb,
    expires_at timestamptz NOT NULL,

    CONSTRAINT v2_user_session_pkey PRIMARY KEY (id),
    CONSTRAINT v2_user_session_user_id_fkey FOREIGN KEY (user_id) REFERENCES v2_user (id) ON DELETE CASCADE ON UPDATE CASCADE
);

-- from v0 "TenantMember"
CREATE TABLE v2_tenant_member (
    id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    tenant_id uuid NOT NULL,
    user_id uuid NOT NULL,
    role v2_tenant_member_role NOT NULL,
    can_view_payloads boolean NOT NULL DEFAULT true,

    CONSTRAINT v2_tenant_member_pkey PRIMARY KEY (id),
    CONSTRAINT v2_tenant_member_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES v2_tenant (id) ON DELETE CASCADE ON UPDATE CASCADE,
    CONSTRAINT v2_tenant_member_user_id_fkey FOREIGN KEY (user_id) REFERENCES v2_user (id) ON DELETE CASCADE ON UPDATE CASCADE
);

-- from v0 "TenantInviteLink"
CREATE TABLE v2_tenant_invite_link (
    id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    tenant_id uuid NOT NULL,
    inviter_email text NOT NULL,
    invitee_email text NOT NULL,
    expires timestamptz NOT NULL,
    status v2_invite_link_status NOT NULL DEFAULT 'PENDING',
    role v2_tenant_member_role NOT NULL DEFAULT 'OWNER',
    can_view_payloads boolean NOT NULL DEFAULT true,

    CONSTRAINT v2_tenant_invite_link_pkey PRIMARY KEY (id),
    CONSTRAINT v2_tenant_invite_link_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES v2_tenant (id) ON DELETE CASCADE ON UPDATE CASCADE
);

-- from v0 "APIToken"
CREATE TABLE v2_api_token (
    id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    expires_at timestamptz,
    revoked boolean NOT NULL DEFAULT false,
    name text,
    tenant_id uuid,
    next_alert_at timestamptz,
    internal boolean NOT NULL DEFAULT false,
    read_only boolean NOT NULL DEFAULT false,

    CONSTRAINT v2_api_token_pkey PRIMARY KEY (id),
    CONSTRAINT v2_api_token_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES v2_tenant (id) ON DELETE CASCADE ON UPDATE CASCADE
);

-- from v0 "SecurityCheckIdent"
CREATE TABLE v2_security_check_ident (
    id uuid NOT NULL,

    CONSTRAINT v2_security_check_ident_pkey PRIMARY KEY (id)
);

CREATE UNIQUE INDEX v2_tenant_slug_key ON v2_tenant (slug);

CREATE UNIQUE INDEX v2_user_email_key ON v2_user (email);

CREATE UNIQUE INDEX v2_user_oauth_user_id_key ON v2_user_oauth (user_id);

CREATE UNIQUE INDEX v2_user_oauth_user_id_provider_key ON v2_user_oauth (user_id, provider);

CREATE INDEX v2_user_session_created_at_idx ON v2_user_session (created_at) INCLUDE (expires_at);

CREATE INDEX v2_user_session_user_id_idx ON v2_user_session (user_id) WHERE user_id IS NOT NULL;

CREATE UNIQUE INDEX v2_tenant_member_tenant_id_user_id_key ON v2_tenant_member (tenant_id, user_id);

CREATE INDEX v2_api_token_tenant_id_idx ON v2_api_token (tenant_id);


-- -----------------------------------------------------------------------------------------------------
-- 9. Tenant settings, alerting and integrations
-- -----------------------------------------------------------------------------------------------------

-- from v0 "LimitResource"
CREATE TYPE v2_limit_resource AS ENUM (
    'TASK_RUN',
    'EVENT',
    'WORKER',
    'WORKER_SLOT',
    'CRON',
    'SCHEDULE',
    'INCOMING_WEBHOOK',
    'STREAM_TOPIC',
    'STREAM_MESSAGE',
    'STREAM_RETENTION'
);

-- from v0 "TenantResourceLimitAlertType"
CREATE TYPE v2_tenant_resource_limit_alert_type AS ENUM ('Alarm', 'Exhausted');

-- from v1_incoming_webhook_auth_type
CREATE TYPE v2_incoming_webhook_auth_type AS ENUM ('BASIC', 'API_KEY', 'HMAC');

-- from v1_incoming_webhook_hmac_algorithm
CREATE TYPE v2_incoming_webhook_hmac_algorithm AS ENUM ('SHA1', 'SHA256', 'SHA512', 'MD5');

-- from v1_incoming_webhook_hmac_encoding
CREATE TYPE v2_incoming_webhook_hmac_encoding AS ENUM ('HEX', 'BASE64', 'BASE64URL');

-- from v1_incoming_webhook_source_name. Can add more sources in the future.
CREATE TYPE v2_incoming_webhook_source_name AS ENUM ('GENERIC', 'GITHUB', 'STRIPE', 'SLACK', 'LINEAR', 'SVIX');

-- from v0 "TenantAlertingSettings". Dropped tickerId: the Ticker is replaced by v2_process
-- and alert scheduling no longer pins a row to one ticker.
CREATE TABLE v2_tenant_alerting_settings (
    id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_at timestamptz,
    tenant_id uuid NOT NULL,
    max_frequency text NOT NULL DEFAULT '1h',
    last_alerted_at timestamptz,
    enable_expiring_token_alerts boolean NOT NULL DEFAULT true,
    enable_workflow_run_failure_alerts boolean NOT NULL DEFAULT false,
    enable_tenant_resource_limit_alerts boolean NOT NULL DEFAULT true,

    CONSTRAINT v2_tenant_alerting_settings_pkey PRIMARY KEY (id),
    CONSTRAINT v2_tenant_alerting_settings_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES v2_tenant (id) ON DELETE CASCADE ON UPDATE CASCADE
);

-- from v0 "TenantAlertEmailGroup"
CREATE TABLE v2_tenant_alert_email_group (
    id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_at timestamptz,
    tenant_id uuid NOT NULL,
    emails text NOT NULL,

    CONSTRAINT v2_tenant_alert_email_group_pkey PRIMARY KEY (id),
    CONSTRAINT v2_tenant_alert_email_group_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES v2_tenant (id) ON DELETE CASCADE ON UPDATE CASCADE
);

-- from v0 "TenantResourceLimit"
CREATE TABLE v2_tenant_resource_limit (
    id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    resource v2_limit_resource NOT NULL,
    tenant_id uuid NOT NULL,
    limit_value integer NOT NULL,
    alarm_value integer,
    value integer NOT NULL DEFAULT 0,
    -- v0 column "window" (reserved word), renamed
    refill_window text,
    last_refill timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    custom_value_meter boolean NOT NULL DEFAULT false,

    CONSTRAINT v2_tenant_resource_limit_pkey PRIMARY KEY (id),
    CONSTRAINT v2_tenant_resource_limit_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES v2_tenant (id) ON DELETE CASCADE ON UPDATE CASCADE
);

-- from v0 "TenantResourceLimitAlert"
CREATE TABLE v2_tenant_resource_limit_alert (
    id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    resource_limit_id uuid NOT NULL,
    tenant_id uuid NOT NULL,
    resource v2_limit_resource NOT NULL,
    alert_type v2_tenant_resource_limit_alert_type NOT NULL,
    value integer NOT NULL,
    -- v0 column "limit" (reserved word), renamed to match v2_tenant_resource_limit.limit_value
    limit_value integer NOT NULL,

    CONSTRAINT v2_tenant_resource_limit_alert_pkey PRIMARY KEY (id),
    CONSTRAINT v2_tenant_resource_limit_alert_resource_limit_id_fkey FOREIGN KEY (resource_limit_id) REFERENCES v2_tenant_resource_limit (id) ON DELETE CASCADE ON UPDATE CASCADE,
    CONSTRAINT v2_tenant_resource_limit_alert_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES v2_tenant (id) ON DELETE CASCADE ON UPDATE CASCADE
);

-- from v0 "SlackAppWebhook"
CREATE TABLE v2_slack_app_webhook (
    id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_at timestamptz,
    tenant_id uuid NOT NULL,
    team_id text NOT NULL,
    team_name text NOT NULL,
    channel_id text NOT NULL,
    channel_name text NOT NULL,
    webhook_url bytea NOT NULL,

    CONSTRAINT v2_slack_app_webhook_pkey PRIMARY KEY (id),
    CONSTRAINT v2_slack_app_webhook_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES v2_tenant (id) ON DELETE CASCADE ON UPDATE CASCADE
);

-- from v0 "SNSIntegration"
CREATE TABLE v2_sns_integration (
    id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    tenant_id uuid NOT NULL,
    topic_arn text NOT NULL,

    CONSTRAINT v2_sns_integration_pkey PRIMARY KEY (id),
    CONSTRAINT v2_sns_integration_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES v2_tenant (id) ON DELETE CASCADE ON UPDATE CASCADE
);

-- from v1_incoming_webhook; namespace added, names are unique per (tenant, namespace)
CREATE TABLE v2_incoming_webhook (
    tenant_id uuid NOT NULL,
    namespace text NOT NULL,

    -- names are unique within a tenant namespace
    name text NOT NULL,

    source_name v2_incoming_webhook_source_name NOT NULL,

    -- CEL expression that creates an event key
    -- from the payload of the webhook
    event_key_expression text NOT NULL,
    scope_expression text,
    static_payload jsonb,
    return_event_as_response_payload boolean NOT NULL DEFAULT true,

    auth_method v2_incoming_webhook_auth_type NOT NULL,

    auth__basic__username text,
    auth__basic__password bytea,

    auth__api_key__header_name text,
    auth__api_key__key bytea,

    auth__hmac__algorithm v2_incoming_webhook_hmac_algorithm,
    auth__hmac__encoding v2_incoming_webhook_hmac_encoding,
    auth__hmac__signature_header_name text,
    auth__hmac__webhook_signing_secret bytea,

    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,

    CONSTRAINT v2_incoming_webhook_pkey PRIMARY KEY (tenant_id, namespace, name),
    CONSTRAINT v2_incoming_webhook_auth_check CHECK (
        (
            auth_method = 'BASIC'
            AND (
                auth__basic__username IS NOT NULL
                AND auth__basic__password IS NOT NULL
            )
        )
        OR
        (
            auth_method = 'API_KEY'
            AND (
                auth__api_key__header_name IS NOT NULL
                AND auth__api_key__key IS NOT NULL
            )
        )
        OR
        (
            auth_method = 'HMAC'
            AND (
                auth__hmac__algorithm IS NOT NULL
                AND auth__hmac__encoding IS NOT NULL
                AND auth__hmac__signature_header_name IS NOT NULL
                AND auth__hmac__webhook_signing_secret IS NOT NULL
            )
        )
    ),
    CONSTRAINT v2_incoming_webhook_event_key_expression_check CHECK (LENGTH(event_key_expression) > 0),
    -- Optional: prevent empty string but allow NULL
    CONSTRAINT v2_incoming_webhook_scope_expression_check CHECK (scope_expression IS NULL OR LENGTH(scope_expression) > 0),
    CONSTRAINT v2_incoming_webhook_name_check CHECK (LENGTH(name) > 0)
);

CREATE UNIQUE INDEX v2_tenant_alerting_settings_tenant_id_key ON v2_tenant_alerting_settings (tenant_id);

CREATE INDEX v2_tenant_alert_email_group_tenant_id_idx ON v2_tenant_alert_email_group (tenant_id);

CREATE UNIQUE INDEX v2_tenant_resource_limit_tenant_id_resource_key ON v2_tenant_resource_limit (tenant_id, resource);

CREATE INDEX v2_tenant_resource_limit_alert_tenant_id_idx ON v2_tenant_resource_limit_alert (tenant_id);

CREATE UNIQUE INDEX v2_slack_app_webhook_tenant_id_team_id_channel_id_key ON v2_slack_app_webhook (tenant_id, team_id, channel_id);

CREATE UNIQUE INDEX v2_sns_integration_tenant_id_topic_arn_key ON v2_sns_integration (tenant_id, topic_arn);


-- -----------------------------------------------------------------------------------------------------
-- 10. Workers
-- -----------------------------------------------------------------------------------------------------

-- from v0 "WorkerSDKS" without UNKNOWN: v2_worker.language is NULL when the SDK is unknown
CREATE TYPE v2_worker_sdks AS ENUM ('GO', 'PYTHON', 'TYPESCRIPT', 'RUBY');

-- from v0 "Worker". Workers register per namespace. Dropped: dispatcherId (-> process_id),
-- lastListenerEstablished and lastListenerSessionId (listener-session bookkeeping of the v0
-- dispatcher model; the owning dispatcher is process_id and its liveness is v2_process),
-- webhookId (webhook workers are gone), type (the "WorkerType" enum is gone), isPaused (unused),
-- lastHeartbeatAt (a worker's heartbeats are WORKER_HEARTBEAT events on its topic; the scheduler
-- keeps the last one in memory and writes WORKER_DOWN{heartbeat_timeout} when the timeout passes, so
-- nothing reads a per-worker heartbeat column; a cross-process scan of such a column is the v1
-- shape this replaces).
--
-- The row, its actions, labels and slot configs are the projection of WORKER_* events on the worker
-- id's topic (REGISTERED, UP, DOWN, LABELS_PUT, SLOTS_PUT, ACTIONS_PUT, HEARTBEAT); is_active and
-- process_id are the projection of WORKER_UP / WORKER_DOWN. The children are rewritten wholesale by
-- the event that changes them and carry no pointer of their own.
CREATE TABLE v2_worker (
    tenant_id uuid NOT NULL,
    namespace text NOT NULL,
    -- log pointer: every WORKER_* event on the worker's topic advances it in the same batch, a
    -- WORKER_HEARTBEAT advances it and nothing else (one HOT update per heartbeat; see the fillfactor).
    -- NULL until the writer appends its event (phase 1 writes it from branch 3 on)
    last_event_id bigint,
    chunk_ranges int8range[],
    -- the worker's topic, so a UUIDv7 like every topic (the event template checks it)
    id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_at timestamptz,
    name text NOT NULL,
    -- the DISPATCHER process that owns the worker's connection; liveness via v2_process
    process_id uuid,
    -- the DISPATCHER process that owns the worker's durable task stream; always written, and
    -- the same value as process_id when both streams are on one process; liveness via v2_process
    durable_process_id uuid,
    -- FIXME: maxRuns was deprecated in v0 in favour of v2_worker_slot_config; carried as is
    max_runs integer NOT NULL DEFAULT 100,
    is_active boolean NOT NULL DEFAULT false,
    operator_id uuid,
    language v2_worker_sdks,                                        -- NULL: unknown
    language_version text,
    os text,
    runtime_extra text,
    sdk_version text,
    -- The canonical digest of the worker's linked action set (ComputeWorkerActionHash). NULL
    -- for workers registered before the column existed, and for operator workers between a
    -- delta that changed their links and the refresh at the end of the delta sequence; the
    -- scheduler reads such workers' actions through v2_worker_action instead of the hash cache.
    action_hash bytea,
    -- Count of the worker's v2_worker_action rows, read only for operator workers.
    operator_action_count integer NOT NULL DEFAULT 0,
    -- Set at creation by the host: in-process operator workers are exempt, wire-registered ones are metered.
    is_exempt_from_limits boolean NOT NULL DEFAULT false,

    CONSTRAINT v2_worker_pkey PRIMARY KEY (id),
    CONSTRAINT v2_worker_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES v2_tenant (id) ON DELETE CASCADE ON UPDATE CASCADE
);

-- The pointer update per heartbeat (2k/s for 10k workers at the SDK's 5 s interval) rewrites the same
-- rows every few seconds and must stay HOT, as v2_process does for its heartbeats.
ALTER TABLE v2_worker SET (fillfactor = 80);

-- from v0 "Action" + "_ActionToWorker" ("A" = Action id, "B" = Worker id), folded into one
-- row per (worker, action). Action.description is dropped (never surfaced in v1).
CREATE TABLE v2_worker_action (
    tenant_id uuid NOT NULL,
    namespace text NOT NULL,
    worker_id uuid NOT NULL,
    action_id text NOT NULL,

    CONSTRAINT v2_worker_action_pkey PRIMARY KEY (tenant_id, namespace, worker_id, action_id),
    CONSTRAINT v2_worker_action_worker_id_fkey FOREIGN KEY (worker_id) REFERENCES v2_worker (id) ON DELETE CASCADE ON UPDATE CASCADE
);

-- from v0 "WorkerLabel"
CREATE TABLE v2_worker_label (
    tenant_id uuid NOT NULL,
    namespace text NOT NULL,
    id bigint GENERATED ALWAYS AS IDENTITY,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    worker_id uuid NOT NULL,
    key text NOT NULL,
    str_value text,
    int_value integer,

    CONSTRAINT v2_worker_label_pkey PRIMARY KEY (id),
    CONSTRAINT v2_worker_label_worker_id_fkey FOREIGN KEY (worker_id) REFERENCES v2_worker (id) ON DELETE CASCADE ON UPDATE CASCADE,
    CONSTRAINT v2_worker_label_value_check CHECK ((str_value IS NULL) <> (int_value IS NULL))
);

-- from v1_worker_slot_config: per-worker config for arbitrary slot types.
CREATE TABLE v2_worker_slot_config (
    tenant_id uuid NOT NULL,
    namespace text NOT NULL,
    worker_id uuid NOT NULL,
    slot_type text NOT NULL,
    max_units integer NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT v2_worker_slot_config_pkey PRIMARY KEY (tenant_id, namespace, worker_id, slot_type),
    CONSTRAINT v2_worker_slot_config_worker_id_fkey FOREIGN KEY (worker_id) REFERENCES v2_worker (id) ON DELETE CASCADE ON UPDATE CASCADE
);

CREATE INDEX v2_worker_tenant_id_namespace_action_hash_idx ON v2_worker (tenant_id, namespace, action_hash);

CREATE INDEX v2_worker_tenant_id_namespace_operator_id_idx ON v2_worker (tenant_id, namespace, operator_id);

CREATE INDEX v2_worker_tenant_id_namespace_operator_id_active_idx ON v2_worker (tenant_id, namespace, operator_id) WHERE is_active AND operator_id IS NOT NULL;

-- the workers a dispatcher process owns, for deactivating them when it is gone
CREATE INDEX v2_worker_process_id_idx ON v2_worker (process_id) WHERE process_id IS NOT NULL;

CREATE INDEX v2_worker_action_tenant_id_namespace_action_id_idx ON v2_worker_action (tenant_id, namespace, action_id);

CREATE INDEX v2_worker_action_worker_id_idx ON v2_worker_action (worker_id);

CREATE UNIQUE INDEX v2_worker_label_worker_id_key_key ON v2_worker_label (worker_id, key);

CREATE INDEX v2_worker_slot_config_worker_id_idx ON v2_worker_slot_config (worker_id);


-- -----------------------------------------------------------------------------------------------------
-- 11. Operators: contract, serverless, sandbox
-- -----------------------------------------------------------------------------------------------------

-- from v1_operator_kind.
-- What an operator is: DAG is the engine-internal DAG operator, GRPC a contract operator
-- written against pkg/operator, hostable in process or out of process. HTTP_API is retained
-- only because Postgres cannot drop enum values; the engine never instantiates operators of
-- that kind.
CREATE TYPE v2_operator_kind AS ENUM ('HTTP_API', 'DAG', 'GRPC');

-- from v1_operator_leasing_manager.
-- Who keeps an operator alive: for a DISPATCHER row the dispatcher claims the row through
-- ClaimOperators and builds the operator from a factory inside the engine; SELF rows keep
-- themselves alive, through a Listen stream out of process or their own leaser in process, and
-- are never claimed. Wire registration requires SELF.
CREATE TYPE v2_operator_leasing_manager AS ENUM ('SELF', 'DISPATCHER');

-- from v1_serverless_endpoint_kind
CREATE TYPE v2_serverless_endpoint_kind AS ENUM ('GENERIC_HTTP', 'CLOUDFLARE_WORKERS', 'VERCEL');

-- from v1_serverless_endpoint_event_kind
CREATE TYPE v2_serverless_endpoint_event_kind AS ENUM (
    'HEALTHCHECK_FAILED',
    'UNHEALTHY',
    'HEALTHY',
    'CATALOG_REGISTERED',
    'CATALOG_REJECTED',
    'DELIVERY_FAILED'
);

-- from v1_sandbox_provider_kind
CREATE TYPE v2_sandbox_provider_kind AS ENUM ('DAYTONA', 'E2B', 'ARCHIL', 'FREESTYLE');

-- from v1_sandbox_status
CREATE TYPE v2_sandbox_status AS ENUM ('CREATING', 'RUNNING', 'DESTROYED', 'FAILED');

-- from v1_sandbox_event_kind
CREATE TYPE v2_sandbox_event_kind AS ENUM (
    'HEALTHCHECK_FAILED',
    'UNHEALTHY',
    'HEALTHY',
    'SANDBOX_CREATED',
    'SANDBOX_CREATE_FAILED',
    'TURN_FAILED',
    'SNAPSHOT_FAILED',
    'SANDBOX_DESTROYED'
);

-- from v1_operator; namespace added because an operator's worker (worker_id) registers its
-- actions per namespace.
CREATE TABLE v2_operator (
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    tenant_id uuid NOT NULL,
    namespace text NOT NULL,
    name text NOT NULL,
    kind v2_operator_kind NOT NULL,
    leasing_manager v2_operator_leasing_manager NOT NULL DEFAULT 'SELF',
    config jsonb NOT NULL,
    worker_id uuid,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,

    CONSTRAINT v2_operator_pkey PRIMARY KEY (id),
    CONSTRAINT v2_operator_dag_leasing_manager_check CHECK (kind <> 'DAG' OR leasing_manager = 'DISPATCHER')
);

-- from v1_serverless_endpoint; namespace added because registered_actions are namespaced
-- action ids in v2.
-- Customer configuration. Written by the API server; the operator writes only the status
-- columns, and only on state transitions (never per poll).
CREATE TABLE v2_serverless_endpoint (
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    tenant_id uuid NOT NULL,
    namespace text NOT NULL,
    name text NOT NULL,
    kind v2_serverless_endpoint_kind NOT NULL DEFAULT 'CLOUDFLARE_WORKERS',
    healthcheck_url text NOT NULL,
    trigger_url text NOT NULL,
    -- enc.EncryptString(secret, SigningSecretEncryptionDataID)
    signing_secret_enc text NOT NULL,
    request_timeout_seconds integer NOT NULL DEFAULT 300,
    poll_interval_seconds integer NOT NULL DEFAULT 30,
    inline_wait_budget_ms integer NOT NULL DEFAULT 5000,
    labels jsonb NOT NULL DEFAULT '{}'::jsonb,
    enabled boolean NOT NULL DEFAULT true,
    -- hashtext(id::text) % endpoint_partition_count, set on insert
    endpoint_partition integer NOT NULL DEFAULT 0,
    -- status, written on transitions only
    healthy boolean,
    status_error text,
    status_changed_at timestamptz,
    -- the action ids the endpoint's last accepted healthcheck declared, as registered with the
    -- engine; written by the owner on healthcheck change. Several endpoints of a tenant may
    -- declare the same action; each then serves it, like several workers would.
    registered_actions text[] NOT NULL DEFAULT '{}',
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    -- the subset of registered_actions whose task asked for an invocation websocket
    stream_actions text[] NOT NULL DEFAULT '{}',
    -- whether the endpoint's last accepted healthcheck said it accepts the durable websocket
    -- protocol; durable tasks are left out of registered_actions when it did not, and a
    -- durable assignment that still reaches the endpoint is refused before it is dialed
    durable_supported boolean NOT NULL DEFAULT false,
    -- Set by the delete API together with updated_at, so the routing caches' incremental
    -- refresh sees the deletion through the version index and drops the endpoint; every other
    -- read filters deleted rows out. The operator purges the rows after a grace period.
    deleted_at timestamptz,

    CONSTRAINT v2_serverless_endpoint_pkey PRIMARY KEY (id)
);

-- from v1_serverless_endpoint_event.
-- What the serverless operator observed about an endpoint, for the dashboard. Written by the
-- owning process on failure-streak starts, status transitions, catalog changes and rate-limited
-- delivery failures, never once per poll. Partitioned by day like the other core tables, and
-- dropped with them after the core retention period; reads also stop at the tenant's retention.
CREATE TABLE v2_serverless_endpoint_event (
    id bigint GENERATED ALWAYS AS IDENTITY,
    tenant_id uuid NOT NULL,
    endpoint_id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    kind v2_serverless_endpoint_event_kind NOT NULL,
    message text NOT NULL,
    details jsonb NOT NULL DEFAULT '{}'::jsonb,
    -- also serves an endpoint's events newest first, scanned backward
    CONSTRAINT v2_serverless_endpoint_event_pkey PRIMARY KEY (tenant_id, endpoint_id, created_at, id)
) PARTITION BY RANGE(created_at);

-- from v1_serverless_tenant
CREATE TABLE v2_serverless_tenant (
    tenant_id uuid NOT NULL,
    -- > 1 splits a hot tenant across processes
    endpoint_partition_count integer NOT NULL DEFAULT 1,

    CONSTRAINT v2_serverless_tenant_pkey PRIMARY KEY (tenant_id)
);

-- from v1_serverless_lease. v1_serverless_process is gone: the owning process is a v2_process
-- row (out of process: random per start; in-engine: the dispatcher's process id).
-- Lease unit (tenant, partition). One row per unit, created by the API with the tenant's first
-- endpoint (and per partition when endpoint_partition_count grows). process_id NULL = unowned.
-- Owner liveness is resolved through v2_process (a NULL expiry defers to the owning process's
-- session), so holding a unit costs zero writes.
CREATE TABLE v2_serverless_lease (
    tenant_id uuid NOT NULL,
    endpoint_partition integer NOT NULL DEFAULT 0,
    -- liveness via v2_process
    process_id uuid,
    claimed_at timestamptz,
    -- maintained by the API on endpoint create/delete; fair-share weight
    endpoint_count integer NOT NULL DEFAULT 0,

    CONSTRAINT v2_serverless_lease_pkey PRIMARY KEY (tenant_id, endpoint_partition)
);

-- from v1_sandbox_provider
CREATE TABLE v2_sandbox_provider (
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    tenant_id uuid NOT NULL,
    name text NOT NULL,
    kind v2_sandbox_provider_kind NOT NULL,
    api_key_enc text NOT NULL,
    config jsonb NOT NULL DEFAULT '{}'::jsonb,
    default_template text,
    max_idle_ttl_seconds integer NOT NULL DEFAULT 900,
    labels jsonb NOT NULL DEFAULT '{}'::jsonb,
    enabled boolean NOT NULL DEFAULT true,
    provider_partition integer NOT NULL DEFAULT 0,
    healthy boolean,
    status_error text,
    status_changed_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_at timestamptz,

    CONSTRAINT v2_sandbox_provider_pkey PRIMARY KEY (id)
);

-- from v1_sandbox
CREATE TABLE v2_sandbox (
    id text NOT NULL,
    tenant_id uuid NOT NULL,
    provider_id uuid NOT NULL,
    external_id text,
    template text,
    status v2_sandbox_status NOT NULL DEFAULT 'CREATING',
    status_error text,
    metadata jsonb NOT NULL DEFAULT '{}'::jsonb,
    idle_ttl_ms bigint NOT NULL DEFAULT 0,
    latest_snapshot_id text,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    last_used_at timestamptz,
    deleted_at timestamptz,

    CONSTRAINT v2_sandbox_pkey PRIMARY KEY (tenant_id, id)
);

-- from v1_sandbox_snapshot
CREATE TABLE v2_sandbox_snapshot (
    id text NOT NULL,
    tenant_id uuid NOT NULL,
    sandbox_id text NOT NULL,
    parent_id text,
    external_id text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,

    CONSTRAINT v2_sandbox_snapshot_pkey PRIMARY KEY (tenant_id, id)
);

-- from v1_sandbox_turn
CREATE TABLE v2_sandbox_turn (
    run_id text NOT NULL,
    tenant_id uuid NOT NULL,
    sandbox_id text NOT NULL,
    prev_snapshot_id text,
    result jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,

    CONSTRAINT v2_sandbox_turn_pkey PRIMARY KEY (tenant_id, run_id)
);

-- from v1_sandbox_event (partitioned by day like the other core tables)
CREATE TABLE v2_sandbox_event (
    id bigint GENERATED ALWAYS AS IDENTITY,
    tenant_id uuid NOT NULL,
    provider_id uuid NOT NULL,
    sandbox_id text,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    kind v2_sandbox_event_kind NOT NULL,
    message text NOT NULL,
    details jsonb NOT NULL DEFAULT '{}'::jsonb,

    CONSTRAINT v2_sandbox_event_pkey PRIMARY KEY (tenant_id, provider_id, created_at, id)
) PARTITION BY RANGE(created_at);

-- from v1_sandbox_tenant
CREATE TABLE v2_sandbox_tenant (
    tenant_id uuid NOT NULL,
    provider_partition_count integer NOT NULL DEFAULT 1,

    CONSTRAINT v2_sandbox_tenant_pkey PRIMARY KEY (tenant_id)
);

-- from v1_sandbox_lease. v1_sandbox_process is gone; same lease-unit shape as
-- v2_serverless_lease, keyed by (tenant, provider partition). process_id NULL = unowned,
-- owner liveness resolved through v2_process so holding a unit costs zero writes.
CREATE TABLE v2_sandbox_lease (
    tenant_id uuid NOT NULL,
    provider_partition integer NOT NULL DEFAULT 0,
    -- liveness via v2_process
    process_id uuid,
    claimed_at timestamptz,
    provider_count integer NOT NULL DEFAULT 0,

    CONSTRAINT v2_sandbox_lease_pkey PRIMARY KEY (tenant_id, provider_partition)
);

CREATE UNIQUE INDEX v2_operator_tenant_id_namespace_name_kind_key ON v2_operator (tenant_id, namespace, name, kind);

-- Names are unique among the live endpoints of a tenant namespace; a deleted endpoint's name is free.
CREATE UNIQUE INDEX v2_serverless_endpoint_tenant_id_namespace_name_key ON v2_serverless_endpoint (tenant_id, namespace, name) WHERE deleted_at IS NULL;

-- endpoints of an owned unit (owner: polling) and of a served tenant (routing cache)
CREATE INDEX v2_serverless_endpoint_unit_idx ON v2_serverless_endpoint (tenant_id, endpoint_partition, id);

-- incremental refresh of the routing cache, keyed by row version: the later of updated_at
-- (configuration and registered_actions writes) and status_changed_at (health transitions)
CREATE INDEX v2_serverless_endpoint_version_idx ON v2_serverless_endpoint (tenant_id, GREATEST(updated_at, COALESCE(status_changed_at, updated_at)), id);

CREATE INDEX v2_serverless_lease_owner_idx ON v2_serverless_lease (process_id, tenant_id, endpoint_partition);

-- claims walk unowned units with endpoints in key order from a random start; covering so the
-- claimable count is index only. Empty units are never claimed, so they are not in the index.
CREATE INDEX v2_serverless_lease_claimable_idx ON v2_serverless_lease (tenant_id, endpoint_partition) INCLUDE (endpoint_count) WHERE process_id IS NULL AND endpoint_count > 0;

CREATE UNIQUE INDEX v2_sandbox_provider_tenant_id_name_key ON v2_sandbox_provider (tenant_id, name) WHERE deleted_at IS NULL;

CREATE INDEX v2_sandbox_provider_unit_idx ON v2_sandbox_provider (tenant_id, provider_partition, id);

CREATE INDEX v2_sandbox_tenant_id_created_at_idx ON v2_sandbox (tenant_id, created_at DESC, id DESC);

CREATE INDEX v2_sandbox_snapshot_sandbox_idx ON v2_sandbox_snapshot (tenant_id, sandbox_id, created_at DESC);

CREATE INDEX v2_sandbox_turn_created_at_idx ON v2_sandbox_turn (created_at);

CREATE INDEX v2_sandbox_lease_owner_idx ON v2_sandbox_lease (process_id, tenant_id, provider_partition);

CREATE INDEX v2_sandbox_lease_claimable_idx ON v2_sandbox_lease (tenant_id, provider_partition) INCLUDE (provider_count) WHERE process_id IS NULL AND provider_count > 0;


-- -----------------------------------------------------------------------------------------------------
-- 12. Entitlements and resource counts
-- -----------------------------------------------------------------------------------------------------

-- from tenant_entitlement. dag_operator dropped: the DAG operator is always on in v2.
CREATE TABLE v2_tenant_entitlement (
    tenant_id uuid NOT NULL,

    audit_logs boolean NOT NULL DEFAULT false,

    prometheus_metrics boolean NOT NULL DEFAULT false,

    -- Opts the tenant into AND-semantics additional_metadata filters backed by
    -- the GIN indexes on the OLAP runs/tasks tables (jsonb @> containment).
    strict_additional_metadata_filters boolean NOT NULL DEFAULT false,

    durable_streams boolean NOT NULL DEFAULT false,

    -- Gates the serverless operator: endpoint creation over the API and the operator's lease
    -- claims both require it.
    serverless_operator boolean NOT NULL DEFAULT false,

    sandbox_operator boolean NOT NULL DEFAULT false,

    -- Lets DAG operator step children skip the completion match: the finalize transaction
    -- satisfies the orchestrator's log entry directly. Off keeps writing the match so engine pods
    -- that still resolve completions through matching can finish steps during a rolling deploy.
    operator_step_direct_completion boolean NOT NULL DEFAULT false,

    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT v2_tenant_entitlement_pkey PRIMARY KEY (tenant_id),
    CONSTRAINT v2_tenant_entitlement_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES v2_tenant (id) ON DELETE CASCADE ON UPDATE CASCADE
);

-- from tenant_allocated_resource_count.
-- Per-tenant allocated resource counts. A tenant's count is its row here plus
-- its rows in v2_tenant_allocated_resource_count_delta. Only compaction writes
-- this table, so a cron, schedule, or webhook write never waits on a count row.
CREATE TABLE v2_tenant_allocated_resource_count (
    tenant_id uuid NOT NULL,
    cron_count bigint NOT NULL DEFAULT 0,
    scheduled_run_count bigint NOT NULL DEFAULT 0,
    webhook_count bigint NOT NULL DEFAULT 0,

    CONSTRAINT v2_tenant_allocated_resource_count_pkey PRIMARY KEY (tenant_id)
);

-- from tenant_allocated_resource_count_delta.
-- Changes not yet folded into v2_tenant_allocated_resource_count. A write appends
-- its change in its own transaction. Compaction adds a batch of these onto the
-- count rows and deletes them in one statement.
CREATE TABLE v2_tenant_allocated_resource_count_delta (
    id bigint GENERATED ALWAYS AS IDENTITY,
    tenant_id uuid NOT NULL,
    cron_count bigint NOT NULL DEFAULT 0,
    scheduled_run_count bigint NOT NULL DEFAULT 0,
    webhook_count bigint NOT NULL DEFAULT 0,

    CONSTRAINT v2_tenant_allocated_resource_count_delta_pkey PRIMARY KEY (id)
);

CREATE INDEX v2_tenant_allocated_resource_count_delta_tenant_id_idx ON v2_tenant_allocated_resource_count_delta (tenant_id);


-- -----------------------------------------------------------------------------------------------------
-- 13. Misc
-- -----------------------------------------------------------------------------------------------------

-- from v1_operation_interval_settings; namespace added.
-- Interval settings for a specific tenant namespace. "Operation" means any sort of
-- tenant-specific polling-based operation on the engine, like timeouts, reassigns, etc.
CREATE TABLE v2_operation_interval_settings (
    tenant_id uuid NOT NULL,
    namespace text NOT NULL,
    operation_id text NOT NULL,
    -- The interval represents a Go time.Duration, hence the nanoseconds
    interval_nanoseconds bigint NOT NULL,

    CONSTRAINT v2_operation_interval_settings_pkey PRIMARY KEY (tenant_id, namespace, operation_id)
);


-- -----------------------------------------------------------------------------------------------------
-- Guards
-- -----------------------------------------------------------------------------------------------------
-- The write path is a pipelined batch in one implicit transaction. A guard is the first statement
-- of a batch: it takes the row lock that serializes the topic's writers and raises when the batch
-- must not apply, which aborts every statement behind it. That is what makes a batch all or nothing
-- on its PRECONDITION and not only on errors: without it a duplicate request would append an event
-- whose projection then matches no row. Each guard has its own SQLSTATE so the application can tell
-- "obsolete, drop it" from a failure.
--
--   V2T01  the task is not active (finalized, or never existed for this tenant)
--   V2T02  the task is active but not in one of the expected statuses
--   V2T03  the task is active but on another attempt than the caller's
--   V2D01  the durable task's current invocation is not the caller's
--   V2D02  the durable task's log has moved past the node the caller extends
--   V2P01  the process does not own the partition
--   V2P02  the process is not a live consumer of the namespace (v2_checkpoint_namespace)

-- v2_lock_task locks a task's active row for the batch and checks its status. Locking BEFORE the
-- batch takes event ids from the partition sequence is also what gives a topic ids in commit order:
-- two writers of one task allocate in the order they got the lock.
CREATE OR REPLACE FUNCTION v2_lock_task(p_tenant_id uuid, p_task_id uuid, p_statuses v2_run_status[] DEFAULT NULL, p_attempt integer DEFAULT NULL) RETURNS void
    LANGUAGE plpgsql AS
$$
DECLARE
    v_status v2_run_status;
    v_attempt integer;
BEGIN
    SELECT status, retry_count + internal_retry_count INTO v_status, v_attempt
    FROM v2_active_runs
    WHERE id = p_task_id AND tenant_id = p_tenant_id
    FOR UPDATE;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'task % is not active', p_task_id USING ERRCODE = 'V2T01';
    END IF;

    IF p_statuses IS NOT NULL AND NOT (v_status = ANY (p_statuses)) THEN
        RAISE EXCEPTION 'task % is %', p_task_id, v_status USING ERRCODE = 'V2T02';
    END IF;

    -- a report from a worker names the attempt it was given; one from an attempt that has since
    -- been requeued must not touch the task
    IF p_attempt IS NOT NULL AND v_attempt <> p_attempt THEN
        RAISE EXCEPTION 'task % is on attempt %, not %', p_task_id, v_attempt, p_attempt USING ERRCODE = 'V2T03';
    END IF;
END;
$$;

-- v2_lock_final_run locks a finalized run for the batch that replays it, and fails the batch when
-- the run is not final (live, replayed already, or unknown to the tenant).
CREATE OR REPLACE FUNCTION v2_lock_final_run(p_tenant_id uuid, p_task_id uuid) RETURNS void
    LANGUAGE plpgsql AS
$$
BEGIN
    PERFORM 1
    FROM v2_finalized_runs
    WHERE id = p_task_id AND tenant_id = p_tenant_id
    FOR UPDATE;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'task % is not final', p_task_id USING ERRCODE = 'V2T04';
    END IF;
END;
$$;

-- v2_lock_durable_task locks a durable task's log row for a batch that extends its log, and checks
-- that the caller is the current invocation and extends the log exactly at its end. Node ids are
-- handed out by the process holding the task's durable stream; this is what stops a superseded
-- invocation, or a second process, from writing into the same log.
CREATE OR REPLACE FUNCTION v2_lock_durable_task(p_tenant_id uuid, p_task_id uuid, p_invocation_count integer, p_latest_node_id bigint) RETURNS void
    LANGUAGE plpgsql AS
$$
DECLARE
    v_invocation integer;
    v_node bigint;
BEGIN
    SELECT invocation_count, latest_node_id INTO v_invocation, v_node
    FROM v2_durable_log_view
    WHERE task_id = p_task_id AND tenant_id = p_tenant_id
    FOR UPDATE;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'durable task % is not active', p_task_id USING ERRCODE = 'V2T01';
    END IF;

    IF v_invocation <> p_invocation_count THEN
        RAISE EXCEPTION 'durable task % is on invocation %, not %', p_task_id, v_invocation, p_invocation_count USING ERRCODE = 'V2D01';
    END IF;

    IF v_node <> p_latest_node_id THEN
        RAISE EXCEPTION 'durable task % log is at node %, not %', p_task_id, v_node, p_latest_node_id USING ERRCODE = 'V2D02';
    END IF;
END;
$$;


-- -----------------------------------------------------------------------------------------------------
-- Dropped, not carried into v2
-- -----------------------------------------------------------------------------------------------------
-- v0 "Dispatcher": replaced by v2_process (kind DISPATCHER).
-- v0 "Ticker": replaced by v2_process; no per-ticker row ownership of alerts/crons.
-- v0 "ControllerPartition", "SchedulerPartition", "TenantWorkerPartition": replaced by
--     v2_tenant_namespace + v2_process; the matching Tenant.*PartitionId columns are gone too.
-- v0 "WebhookWorker", "WebhookWorkerRequest", "WebhookWorkerWorkflow" and enum
--     "WebhookWorkerRequestMethod": deprecated v0 webhook workers (Worker.webhookId dropped with them).
-- v0 "WorkerType" and "Worker".type: nothing in the engine branches on it.
-- v0 "WorkerAssignEvent": v0 assignment debugging log, superseded by task events.
-- v0 "Service", "_ServiceToWorker": v0 worker service grouping, unused since v1.
-- v0 "Action", "_ActionToWorker": folded into v2_worker_action.
-- v0 "WorkflowTag", "_WorkflowToWorkflowTag": UI-only tags, unused.
-- v0 "TenantVcsProvider" and enum "VcsProvider": dead GitHub VCS integration.
-- v0 "Tenant".canUpgradeV1: v0 -> v1 upgrade flag.
-- v0 "Tenant".version / uiVersion / environment / dataRetentionPeriod / onboardingData: see v2_tenant.
-- v0 "TenantAlertingSettings".tickerId: ticker pinning, see Ticker.
-- v0 "Worker".lastListenerEstablished / lastListenerSessionId / dispatcherId /
--     durableTaskDispatcherId: v0 listener-session model; the owning dispatcher is
--     process_id / durable_process_id with liveness via v2_process.
-- v0 "Worker".lastHeartbeatAt / isPaused: see v2_worker.
-- v1_serverless_process, v1_sandbox_process: per-operator heartbeat tables, replaced by v2_process.
-- tenant_entitlement.dag_operator: always on in v2.
-- trigger tenant_allocated_resource_count_schedule_fire on "WorkflowRunTriggeredBy": the v0
--     run tables do not exist in v2; schedule-fire accounting moves to the v2 scheduler path.
-- Everything else in v0 (workflows, runs, steps, queues, events, leases, message queue) and
--     in v1 (tasks, dags, matches, events, durable logs, idempotency keys, streams, payloads,
--     concurrency slots, OLAP) is out of scope for this part and owned by the v2 task tables.
