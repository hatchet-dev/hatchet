-- =====================================================================================================
-- Hatchet v2 schema: event-sourced, chunked log with projections
-- =====================================================================================================
--
-- This schema is the main architecture artifact for the Hatchet v2 engine. This engine is written using
-- a chunked event log as the primary on-disk data structure. Each chunk can live directly on disk, or
-- can be offloaded to an external location, such as object storage.
--
-- The current state of the Hatchet queue, durable tasks, task runtimes, streams, etc are treated as
-- projections off the event log. Events produce UPDATEs and INSERTs into the view tables. The v2 engine
-- is extremely careful and conservative about UPDATEs, as a primary design goal for Hatchet v2 is to
-- reduce autovacuum pressure caused by dead tuples. Wherever possible, UPDATEs aim to be HOT (heap-only tuples).
-- These projections are called "views" and you can identify a view because it contains the following fields:
--   last_event_id  the id of the last event applied
--   chunk_ranges   the chunks the topic has events in, as an int8multirange over chunk ids
--
-- The event log is written into a set of partitions. Each (tenant, namespace) tuple is assigned to a partition.
-- Partitions are owned by a set of processes; each v2_process_kind and partition is owned by a single process
-- at a given time. Leasing and ownership is thus granted by tracking the heartbeat and expiration of v2_process.
--
-- While events and views are currently written in the same transaction, it is critical from a architectural
-- perspective that the event log and the views are decoupled architecturally. It should be possible for a future
-- engine to write and consume from an event log which is stored separately from the views. Events are the source
-- of truth, which allows us to do fancy things like live tenant migrations between different hatchet instances
-- through event log replication.
--
-- This schema is standalone; it does not depend on other schema files.
-- =====================================================================================================

-- -----------------------------------------------------------------------------------------------------
-- 1. Functions
-- -----------------------------------------------------------------------------------------------------

-- hatchet_resource_id is the standard form for a hatchet resource like a namespace, task name, worker name,
-- etc. it is meant to be url-friendly and supports up to 255 bytes.
CREATE DOMAIN hatchet_resource_id AS text
    CHECK (octet_length(VALUE) BETWEEN 1 AND 255 AND VALUE ~ '^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$');

-- hatchet_key is a bound on arbitrary non-hatchet resources which we don't control, like idempotency or
-- rate limit keys, display names, etc
CREATE DOMAIN hatchet_key AS text
    CHECK (octet_length(VALUE) <= 1024);

CREATE TYPE v2_process_kind AS ENUM (
    'SCHEDULER',
    'INGEST',
    'DISPATCHER',
    'JOBS',
    'OLAP'
);

-- provides the daily lower bound on the input timestamptz, used for RANGE(id) partitioning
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

-- v2_uuid7 creates a new UUIDv7. we can't use uuidv7() as it's Postgres 18+ only.
CREATE OR REPLACE FUNCTION v2_uuid7() RETURNS uuid
    LANGUAGE sql VOLATILE PARALLEL SAFE AS
$$
    SELECT (lpad(to_hex((extract(epoch FROM clock_timestamp()) * 1000)::bigint), 12, '0') || '7' || substr(r, 14, 3) || substr(r, 17, 16))::uuid
    FROM (SELECT replace(gen_random_uuid()::text, '-', '') AS r) AS s;
$$;

-- v2_uuid7_timestamp reads the millisecond timestamp out of a UUIDv7. we can't use uuid_extract_timestamp at it's
-- Postgres 18+ only.
CREATE OR REPLACE FUNCTION v2_uuid7_timestamp(id uuid) RETURNS timestamptz
    LANGUAGE sql IMMUTABLE PARALLEL SAFE AS
$$
    SELECT 'epoch'::timestamptz + ('x' || replace(left(id::text, 13), '-', ''))::bit(48)::bigint * INTERVAL '1 millisecond';
$$;

-- create_v2_uuid7_range_partition attaches <table>_YYYYMMDD covering the UTC day of targetDate on a
-- table partitioned BY RANGE (id) where id is a UUIDv7. Concurrent calls for the same day are safe:
-- only one call creates the partition and returns 1. If the partition already exists, or the call
-- lost the race, the function returns 0.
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

    PERFORM pg_advisory_xact_lock(hashtext(newTableName));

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

-- create_v2_range_partition is the same for a table partitioned BY RANGE over a timestamptz column
-- (the OLAP aggregates' bucket): <table>_YYYYMMDD covering the UTC day of targetDate, created by one
-- of any concurrent callers, with the same storage parameters. Both functions take the day's bounds
-- from targetDate in the session's time zone, so the aggregate partition of a day holds exactly the
-- buckets of the runs in the run table's partition of that day (the engine connects in UTC).
CREATE OR REPLACE FUNCTION create_v2_range_partition(
    targetTableName text,
    targetDate date,
    fillfactor integer DEFAULT 100
) RETURNS integer
    LANGUAGE plpgsql AS
$$
DECLARE
    newTableName text;
BEGIN
    newTableName := lower(format('%s_%s', targetTableName, to_char(targetDate, 'YYYYMMDD')));

    PERFORM pg_advisory_xact_lock(hashtext(newTableName));

    IF EXISTS (SELECT 1 FROM pg_tables WHERE tablename = newTableName) THEN
        RETURN 0;
    END IF;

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
    EXECUTE format('ALTER TABLE %I ATTACH PARTITION %I FOR VALUES FROM (%L) TO (%L)', targetTableName, newTableName, targetDate::timestamptz, (targetDate + 1)::timestamptz);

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

-- v2_chunk_id compresses the partition and chunk sequence number into an id number: partition in the
-- top 16 bits, the chunk number in the lower 48 bits; the chunk sequence's MAXVALUE enforces it. this lets
-- us use int8ranges instead of lists for tracking which chunks correspond to a topic.
CREATE OR REPLACE FUNCTION v2_chunk_id(p_partition_id smallint, p_seq bigint) RETURNS bigint
    LANGUAGE sql IMMUTABLE PARALLEL SAFE AS
$$
    SELECT (p_partition_id::bigint << 48) | p_seq;
$$;

-- v2_chunk_partition gets the partition id from a chunk id.
CREATE OR REPLACE FUNCTION v2_chunk_partition(p_chunk_id bigint) RETURNS smallint
    LANGUAGE sql IMMUTABLE PARALLEL SAFE AS
$$
    SELECT (p_chunk_id >> 48)::smallint;
$$;

-- v2_append_chunk adds p_chunk_id to the p_ranges multirange; the multirange keeps itself canonical and
-- ordered (adjacent chunks merge into one range).
CREATE OR REPLACE FUNCTION v2_append_chunk(p_ranges int8multirange, p_chunk_id bigint) RETURNS int8multirange
    LANGUAGE sql IMMUTABLE PARALLEL SAFE AS
$$
    SELECT COALESCE(p_ranges, '{}'::int8multirange) + int8multirange(int8range(p_chunk_id, p_chunk_id, '[]'));
$$;

-- ' (do not remove: this random apostrophe fixes my formatting locally).

-- v2_precreate_chunk creates the next chunk of the event log for a given partition in a 'PENDING' state.
-- it uses the v2_stream_event table as a template. we don't use postgres partitioning because:
-- 1. we know exactly which chunk we want to query
-- 2. chunks may be offloaded, so the application needs to create a plan to read chunks anyway, and
-- 3. partitions can add unexpected overhead in both query planning and execution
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
    EXECUTE format('ALTER TABLE %I SET (fillfactor = 100)', v_table);

    RETURN v_chunk_id;
END;
$$;

-- v2_activate_next_chunk sets the most recent PENDING chunk to OPEN, precreates the next chunk, and
-- closes the previous chunk.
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

    -- keep one pending chunk ahead so the next flip never waits on DDL
    PERFORM v2_precreate_chunk(p_partition_id);

    RETURN v_next;
END;
$$;

-- v2_refuse_insert_into_sealed_chunk is the trigger that always raises V2C01. v2_seal_chunks
-- attaches it BEFORE WRITE on a sealed chunk's table so that any callers that would otherwise still
-- append to that table see an error.
CREATE OR REPLACE FUNCTION v2_refuse_insert_into_sealed_chunk() RETURNS trigger
    LANGUAGE plpgsql AS
$$
BEGIN
    RAISE EXCEPTION 'chunk table % is sealed', TG_TABLE_NAME USING ERRCODE = 'V2C01';
END;
$$;

-- v2_seal_chunks moves the CLOSING chunks of the given partitions to SEALED after the writer grace
-- period. It is meant to be polled periodically from the application for unsealed chunks.
CREATE OR REPLACE FUNCTION v2_seal_chunks(p_partition_ids smallint[], p_grace interval) RETURNS SETOF bigint
    LANGUAGE plpgsql AS
$$
DECLARE
    v_chunk record;
BEGIN
    -- limits the wait for a stuck writer when we can't acquire a table lock. since v2_seal_chunks is
    -- meant to be polled periodically this will be retried on failure.
    PERFORM set_config('lock_timeout', '5s', true);

    FOR v_chunk IN
        SELECT id, table_name
        FROM v2_stream_chunk
        WHERE partition_id = ANY (p_partition_ids)
          AND state = 'CLOSING'
          AND closed_at <= now() - p_grace
        ORDER BY id
        FOR UPDATE SKIP LOCKED
    LOOP
        EXECUTE format('CREATE TRIGGER v2_sealed BEFORE INSERT ON %I FOR EACH STATEMENT EXECUTE FUNCTION v2_refuse_insert_into_sealed_chunk()', v_chunk.table_name);

        UPDATE v2_stream_chunk SET state = 'SEALED', sealed_at = now() WHERE id = v_chunk.id;

        RETURN NEXT v_chunk.id;
    END LOOP;
END;
$$;

-- v2_mark_chunk_uploaded updates a chunk to UPLOADED, adds the block_index footer file, and writes metrics for
-- the chunk (block sizes, bytes, etc).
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
        uploaded_at = now(),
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

-- v2_drop_chunk_table drops the chunk table and updates the chunk metadata (v2_stream_chunk) to mark it
-- as COLD_STORAGE or EXPIRED. it is COLD_STORAGE when it's been uploaded to a different location given by object_key,
-- and EXPIRED when it hasn't been offloaded but we've hit the retention window. Returns the number of
-- chunks dropped (0 or 1).
CREATE OR REPLACE FUNCTION v2_drop_chunk_table(p_chunk_id bigint) RETURNS integer
    LANGUAGE plpgsql AS
$$
DECLARE
    v_table text;
    v_state text;  -- text: the enum is declared below this function
BEGIN
    SELECT c.table_name, c.state::text INTO v_table, v_state
    FROM v2_stream_chunk c
    WHERE c.id = p_chunk_id
      AND c.state IN ('SEALED', 'UPLOADED')
    FOR UPDATE;

    IF v_table IS NULL THEN
        RETURN 0;
    END IF;

    EXECUTE format('DROP TABLE IF EXISTS %I', v_table);

    IF v_state = 'UPLOADED' THEN
        UPDATE v2_stream_chunk SET state = 'COLD_STORAGE', dropped_at = now() WHERE id = p_chunk_id;
    ELSE
        UPDATE v2_stream_chunk SET state = 'EXPIRED', dropped_at = now(), expired_at = now() WHERE id = p_chunk_id;
    END IF;

    RETURN 1;
END;
$$;

-- v2_expire_chunks marks a set of chunks as EXPIRED after the retention window. we keep the rows so
-- the application can run queries on expired chunks gracefully.
CREATE OR REPLACE FUNCTION v2_expire_chunks(p_chunk_ids bigint[]) RETURNS integer
    LANGUAGE plpgsql AS
$$
DECLARE
    v_updated integer;
BEGIN
    -- lock in id order so two concurrent calls cannot deadlock
    WITH locked AS (
        SELECT id FROM v2_stream_chunk
        WHERE id = ANY (p_chunk_ids)
          AND state = 'COLD_STORAGE'
        ORDER BY id
        FOR UPDATE
    )
    UPDATE v2_stream_chunk c
    SET state = 'EXPIRED', expired_at = now(), block_index = NULL
    FROM locked
    WHERE c.id = locked.id;

    GET DIAGNOSTICS v_updated = ROW_COUNT;
    RETURN v_updated;
END;
$$;

-- v2_age_chunk_block_indexes sets the block_index to NULL when chunks are past a certain age to avoid increased
-- disk usage on the block_index column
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
        ORDER BY uploaded_at
        LIMIT p_limit
        FOR UPDATE SKIP LOCKED
    );


    GET DIAGNOSTICS v_updated = ROW_COUNT;
    RETURN v_updated;
END;
$$;

-- v2_create_partition provisions a new partition: creates the partition-scoped sequences, adds a new row
-- to v2_partition, and creates the initial chunk tables for the partition
CREATE OR REPLACE FUNCTION v2_create_partition(p_partition_id smallint) RETURNS void
    LANGUAGE plpgsql AS
$$
BEGIN
    -- the application depends on CACHE 1 here; even though it's the default it's best to be explicit
    EXECUTE format('CREATE SEQUENCE %I AS bigint CACHE 1', v2_event_sequence_name(p_partition_id));
    EXECUTE format('CREATE SEQUENCE %I AS bigint MAXVALUE 281474976710655', v2_chunk_sequence_name(p_partition_id));  -- 2^48 - 1: v2_chunk_id

    -- active_chunk_id has no foreign key (it would be circular with v2_stream_chunk.partition_id), so
    -- the row can be inserted with a placeholder and corrected by the activation below.
    INSERT INTO v2_partition (id, active_chunk_id) VALUES (p_partition_id, 0);

    PERFORM v2_precreate_chunk(p_partition_id);
    PERFORM v2_activate_next_chunk(p_partition_id);
END;
$$;

-- v2_random_namespace_id mints v2_tenant_namespace.id: 63 random bits taken from a v4 uuid (random()
-- has 52 bits of mantissa, so at most 2^52 distinct values; bigint is signed, so 63 bits and not 64
-- keep every value non-negative). A v4 uuid has 122 random bits with the version nibble fixed in its
-- first half and the two variant bits in its second, at different positions, so the XOR of the two
-- halves is 64 uniformly random bits (either half alone would carry a fixed nibble), and the mask
-- clears the sign. A stale or foreign surrogate (a tenant moved between instances without a
-- re-ingest, a missed remap in tooling) then points at nothing rather than at another tenant's
-- namespace, where a sequence value would collide with certainty, for the same 8 bytes on every event
-- row. UNIQUE (id) catches a collision (birthday bound N^2 / 2^64) and v2_assign_namespace retries the
-- insert.
CREATE OR REPLACE FUNCTION v2_random_namespace_id() RETURNS bigint
    LANGUAGE sql VOLATILE AS
$$
    SELECT (('x' || substr(h, 1, 16))::bit(64) # ('x' || substr(h, 17, 16))::bit(64))::bigint & 9223372036854775807
    FROM (SELECT replace(gen_random_uuid()::text, '-', '') AS h) AS u
$$;

-- v2_assign_namespace places a (tenant_id, namespace) on a partition after upserting a row into
-- v2_tenant_namespace and returns the partition id it was placed on.
CREATE OR REPLACE FUNCTION v2_assign_namespace(p_tenant_id uuid, p_namespace text) RETURNS smallint
    LANGUAGE plpgsql AS
$$
DECLARE
    v_count integer;
    v_partition smallint;
    v_attempt integer := 0;
BEGIN
    SELECT count(*) INTO v_count FROM v2_partition;

    -- we cast to bigint and then back to smallint to avoid an edge case: abs of -2,147,483,648
    -- (the smallest possible 32-bit integer) overflows this type.
    v_partition := (abs(hashtext(p_tenant_id::text || '/' || p_namespace)::bigint) % v_count)::smallint;

    -- the id default is random (v2_random_namespace_id): a collision on UNIQUE (id) raises past the
    -- ON CONFLICT arbiter and is retried with a fresh value. The arbiter still covers a concurrent
    -- insert of the same (tenant, namespace), which is not a unique_violation to the caller.
    LOOP
        BEGIN
            INSERT INTO v2_tenant_namespace (tenant_id, namespace, partition_id, control_topic_id)
            VALUES (p_tenant_id, p_namespace, v_partition, v2_uuid7())
            ON CONFLICT (tenant_id, namespace) DO NOTHING;
            EXIT;
        EXCEPTION WHEN unique_violation THEN
            v_attempt := v_attempt + 1;
            IF v_attempt >= 8 THEN
                RAISE;
            END IF;
        END;
    END LOOP;

    SELECT partition_id INTO v_partition FROM v2_tenant_namespace WHERE tenant_id = p_tenant_id AND namespace = p_namespace;

    RETURN v_partition;
END;
$$;

-- v2_touch_namespace bumps last_active_at for a namespace if it hasn't been updated within the specified window.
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

-- v2_claim_partitions is how a scheduler requests and keeps partitions. The function:
--   1. Renews the caller's lease on the partition,
--   2. Assigns unclaimed or free partitions until the caller has a fair share.
--   3. Returns every partition the caller now holds, with its generation; this list
--      can be out of date, so the writes don't rely on it (see v2_assert_partition_owner).
--
-- A claim never takes a partition from a live owner: a scheduler over its share gives partitions
-- back itself (v2_release_partitions).
--
-- An owner will always have a corresponding process row (owner_process_id .. ON DELETE SET NULL).
CREATE OR REPLACE FUNCTION v2_claim_partitions(p_process_id uuid, p_ttl interval)
    RETURNS TABLE (partition_id smallint, generation bigint)
    LANGUAGE plpgsql AS
$$
#variable_conflict use_column
DECLARE
    v_total integer;
    v_live integer;
    v_owned integer;
    v_want integer;
BEGIN
    PERFORM v2_heartbeat_process(p_process_id, 'SCHEDULER', p_ttl);

    SELECT count(*) INTO v_total FROM v2_partition;
    SELECT count(*) INTO v_live FROM v2_process WHERE kind = 'SCHEDULER' AND expires_at > now();
    SELECT count(*) INTO v_owned FROM v2_partition WHERE owner_process_id = p_process_id;

    v_want := ceil(v_total::numeric / GREATEST(v_live, 1))::integer - v_owned;

    IF v_want > 0 THEN
        WITH claimable AS (
            SELECT p.id
            FROM v2_partition p
            LEFT JOIN v2_process s ON s.process_id = p.owner_process_id
            WHERE p.owner_process_id IS NULL
               OR s.expires_at < now()
            ORDER BY p.id
            LIMIT v_want
            FOR UPDATE OF p SKIP LOCKED
        )
        UPDATE v2_partition p
        SET owner_process_id = p_process_id, claimed_at = now(), generation = p.generation + 1
        FROM claimable c
        WHERE p.id = c.id;
    END IF;

    RETURN QUERY
    SELECT p.id, p.generation
    FROM v2_partition p
    WHERE p.owner_process_id = p_process_id
    ORDER BY p.id;
END;
$$;

-- v2_assert_partition_owner guards writes from the scheduler to ensure that it still has ownership over the
-- partition. it uses a FOR SHARE lock so many writers can acquire the lock, but the partition cannot be
-- moved to a different scheduler until all writes commit.
CREATE OR REPLACE FUNCTION v2_assert_partition_owner(p_partition_id smallint, p_process_id uuid, p_generation bigint) RETURNS void
    LANGUAGE plpgsql AS
$$
BEGIN
    PERFORM 1 FROM v2_partition
    WHERE id = p_partition_id
      AND owner_process_id = p_process_id
      AND generation = p_generation
    FOR SHARE;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'process % does not own partition %', p_process_id, p_partition_id
            USING ERRCODE = 'V2P01';
    END IF;
END;
$$;

-- v2_checkpoint_namespace updates the safe "min horizon" event id that a consumer has applied in the event log.
CREATE OR REPLACE FUNCTION v2_checkpoint_namespace(p_tenant_id uuid, p_namespace text, p_process_id uuid, p_event_id bigint) RETURNS void
    LANGUAGE plpgsql AS
$$
BEGIN
    UPDATE v2_namespace_consumer c
    SET applied_event_id = GREATEST(COALESCE(c.applied_event_id, 0), p_event_id), applied_at = now()
    WHERE c.tenant_id = p_tenant_id
      AND c.namespace = p_namespace
      AND c.process_id = p_process_id;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'process % is not a consumer of namespace %/%', p_process_id, p_tenant_id, p_namespace
            USING ERRCODE = 'V2P02';
    END IF;
END;
$$;

-- v2_release_partitions sets the owner process for each of the partitions to NULL so they can be picked up by
-- a new scheduler
-- The rows are locked in id order first (FOR NO KEY UPDATE, the mode the UPDATE takes anyway), the
-- order the ON DELETE SET NULL of v2_delete_expired_processes also takes them in, so a release and a
-- concurrent delete of the same owner cannot deadlock; the lock conflicts with a batch's FOR SHARE
-- fence, so a release waits for the owner's in-flight batches to commit, as a claim does.
CREATE OR REPLACE FUNCTION v2_release_partitions(p_process_id uuid, p_partition_ids smallint[] DEFAULT NULL) RETURNS integer
    LANGUAGE plpgsql AS
$$
DECLARE
    v_updated integer;
BEGIN
    WITH locked AS (
        SELECT id FROM v2_partition
        WHERE owner_process_id = p_process_id
          AND (p_partition_ids IS NULL OR id = ANY (p_partition_ids))
        ORDER BY id
        FOR NO KEY UPDATE
    )
    UPDATE v2_partition p
    SET owner_process_id = NULL, claimed_at = NULL
    FROM locked
    WHERE p.id = locked.id;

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

-- v2_delete_expired_processes deletes processes whose heartbeat expired before the given point in
-- time; the ON DELETE SET NULL also releases their partitions. Callers should pass a time well
-- behind now(): a deleted process that still runs will register again and race with a concurrent
-- claim on its previous partitions (safe under the fence, but needless).
-- It is called from the scheduler's ownership tick and never waits for a lock: a partition row held
-- by someone else raises lock_not_available (55P03) and the caller tries again next tick, so the
-- sweep cannot delay the caller's own lease renewal.
CREATE OR REPLACE FUNCTION v2_delete_expired_processes(p_expired_before timestamptz) RETURNS integer
    LANGUAGE plpgsql AS
$$
DECLARE
    v_deleted integer;
BEGIN
    -- lock the partitions the ON DELETE SET NULL will touch, in id order, before the DELETE fires
    -- it: v2_release_partitions locks in the same order, so the cascade cannot deadlock with the
    -- owner's own release (the cascade's UPDATE then finds every row already locked by this
    -- transaction). NOWAIT: see above
    PERFORM 1 FROM v2_partition p
    WHERE p.owner_process_id IN (SELECT process_id FROM v2_process WHERE expires_at < p_expired_before)
    ORDER BY p.id
    FOR NO KEY UPDATE OF p NOWAIT;

    -- then delete the expired rows in key order, skipping one a live heartbeat is updating this
    -- instant (it is not expired any more; the next sweep decides)
    DELETE FROM v2_process
    WHERE process_id IN (
        SELECT process_id FROM v2_process
        WHERE expires_at < p_expired_before
        ORDER BY process_id
        FOR UPDATE SKIP LOCKED
    );

    GET DIAGNOSTICS v_deleted = ROW_COUNT;
    RETURN v_deleted;
END;
$$;


-- -----------------------------------------------------------------------------------------------------
-- 2. Partitions and ownership
-- -----------------------------------------------------------------------------------------------------

-- v2_process represents an engine process, like scheduler, dispatcher, etc. it updates expires_at
-- as a HOT update. it's the only form of heartbeating and source of truth for ownership.
CREATE TABLE v2_process (
    process_id  uuid            NOT NULL,
    kind        v2_process_kind NOT NULL,
    expires_at  timestamptz     NOT NULL,
    hostname    text,
    version     text,
    started_at  timestamptz     NOT NULL DEFAULT now(),
    CONSTRAINT v2_process_pkey PRIMARY KEY (process_id)
) WITH (
    -- lower fillfactor to leave room for HOT updates on expires_at
    fillfactor = 50,
    autovacuum_vacuum_scale_factor = 0.1,
    autovacuum_vacuum_threshold = 25,
    autovacuum_analyze_threshold = 25
);

-- v2_partition rows represent a fixed set of partitions which are distributed between schedulers. each
-- partition has a separate event log, and (tenant, namespace) tuples are distributed between partitions.
-- 64 partitions is the default, as it seems like a reasonably large number so we can always distribute
-- between schedulers, but not large enough that it will bloat the table catalogue.
CREATE TABLE v2_partition (
    id                smallint    NOT NULL,
    -- The only hot column: writers cache it and refresh on a timer. No FK (circular with v2_stream_chunk).
    active_chunk_id   bigint      NOT NULL,
    -- owner_process_id refers to the scheduler process which currently owns the partition
    owner_process_id  uuid        REFERENCES v2_process (process_id) ON DELETE SET NULL,
    claimed_at        timestamptz,
    -- used by schedulers to ensure they have ownership of the partition
    generation        bigint      NOT NULL DEFAULT 0,
    CONSTRAINT v2_partition_pkey PRIMARY KEY (id)
);

CREATE TYPE v2_namespace_state AS ENUM (
    'ACTIVE',
    'MIGRATING',
    'PAUSED'
);

-- A row represents a (tenant, namespace) tuple. This table tracks placement of namespaces on partitions.
-- The id column is used as the canonical tuple id referenced by stream events (which saves on bytes).
CREATE TABLE v2_tenant_namespace (
    tenant_id            uuid                NOT NULL,
    namespace            hatchet_resource_id NOT NULL,
    -- surrogate id for a (tenant, namespace) pair: 63 random bits, not a sequence value, so a stale
    -- surrogate points at nothing (v2_random_namespace_id)
    id                   bigint              NOT NULL DEFAULT v2_random_namespace_id(),
    -- the control topic in the event log, used to track NAMESPACE_* events for things like migrations
    control_topic_id     uuid                NOT NULL,
    partition_id         smallint            NOT NULL REFERENCES v2_partition (id),
    state                v2_namespace_state  NOT NULL DEFAULT 'ACTIVE',
    target_partition_id  smallint            REFERENCES v2_partition (id),
    last_active_at       timestamptz         NOT NULL DEFAULT now(),
    created_at           timestamptz         NOT NULL DEFAULT now(),
    CONSTRAINT v2_tenant_namespace_pkey PRIMARY KEY (tenant_id, namespace),
    CONSTRAINT v2_tenant_tenant_namespace_id_key UNIQUE (id),
    CONSTRAINT v2_tenant_namespace_control_topic_uuid7_check CHECK (v2_is_uuid7(control_topic_id))
) WITH (fillfactor = 80);

-- The owner's startup scan: every namespace on my partitions, most recently active first.
CREATE INDEX v2_tenant_namespace_partition_active_idx ON v2_tenant_namespace (partition_id, last_active_at DESC);

-- PRIMARY   the scheduler process that owns the namespace's partition
-- STANDBY   the scheduler process that follows the event log but doesn't actively schedule
-- CONSUMER  any other reader of the event log
CREATE TYPE v2_consumer_role AS ENUM (
    'PRIMARY',
    'STANDBY',
    'CONSUMER'
);

-- any consumer of the namespace: includes the primary scheduler process, standbys, or consumers
CREATE TABLE v2_namespace_consumer (
    tenant_id         uuid                NOT NULL,
    namespace         hatchet_resource_id NOT NULL,
    process_id        uuid                NOT NULL,
    role              v2_consumer_role    NOT NULL,
    applied_event_id  bigint,
    applied_at        timestamptz,
    created_at        timestamptz         NOT NULL DEFAULT now(),
    CONSTRAINT v2_namespace_consumer_pkey PRIMARY KEY (tenant_id, namespace, process_id)
) WITH (
    -- HOT updates for applied_event_id and applied_at
    fillfactor = 50
);

CREATE INDEX v2_namespace_consumer_process_idx ON v2_namespace_consumer (process_id);

-- -----------------------------------------------------------------------------------------------------
-- 3. The log
-- -----------------------------------------------------------------------------------------------------

CREATE TYPE v2_chunk_state AS ENUM (
    'PENDING',
    'OPEN',
    'CLOSING',
    'SEALED',
    'UPLOADED',
    'COLD_STORAGE',
    'EXPIRED'
);

-- each row represents a chunk of events in the log, assigned to a single partition. when the chunks are
-- active or within the retention, the rows have corresponding tables (table_name). chunks are flexible
-- and are designed to be offloaded to object storage. after chunks hit the retention window, chunks are
-- kept in this table either as COLD_STORAGE or EXPIRED entries so that the application can disambiguate
-- between 404s and "out of retention" errors.
CREATE TABLE v2_stream_chunk (
    -- the id gets generated via the nextval of the shared chunk sequence
    id              bigint         NOT NULL,
    partition_id    smallint       NOT NULL REFERENCES v2_partition (id),
    state           v2_chunk_state NOT NULL DEFAULT 'PENDING',
    table_name      text           NOT NULL,
    created_at      timestamptz    NOT NULL DEFAULT now(),
    opened_at       timestamptz,
    closed_at       timestamptz,
    sealed_at       timestamptz,
    uploaded_at     timestamptz,
    dropped_at      timestamptz,
    expired_at      timestamptz,
    -- sequence value sampled at activation
    first_event_id  bigint,
    -- note: id ranges of neighbouring chunks may overlap slightly because of the sealing grace period,
    -- so we should not assume that the ranges are exclusive bounds!
    min_event_id    bigint,
    max_event_id    bigint,
    event_count     integer,
    topic_count     integer,
    raw_bytes       bigint,
    object_key      text,
    object_bytes    bigint,
    block_size      integer,
    -- the block index which points to the (tenant_namespace_id, topic_id) of each block
    block_index     bytea,
    CONSTRAINT v2_stream_chunk_pkey PRIMARY KEY (id)
);

CREATE INDEX v2_stream_chunk_partition_idx ON v2_stream_chunk (partition_id, id);
CREATE INDEX v2_stream_chunk_pending_work_idx ON v2_stream_chunk (state, id) WHERE state IN ('CLOSING', 'SEALED', 'UPLOADED', 'COLD_STORAGE');
CREATE INDEX v2_stream_chunk_block_index_age_idx ON v2_stream_chunk (uploaded_at) WHERE block_index IS NOT NULL;

-- v2_stream_event is a template for the individual event log tables which correspond to chunk rows
CREATE TABLE v2_stream_event (
    tenant_namespace_id  bigint      NOT NULL,  -- v2_tenant_namespace.id of the event's namespace
    topic_id             uuid        NOT NULL,  -- UUIDv7: the resource's id, or the topic_id its row minted
    id                   bigint      NOT NULL,  -- DEFAULT nextval('v2_event_id_s{partition}') on each copy
    kind                 smallint    NOT NULL,  -- kind is decided by the application
    inserted_at          timestamptz NOT NULL DEFAULT now(),
    payload              bytea       NOT NULL,  -- bytea was measured to be faster than json or jsonb

    -- primary key considerations: aligns well with the ordering we'd like to write events to an object store or
    -- external file, and (chunk, namespace, topic, id) is the most common read path and guaranteed to be unique
    CONSTRAINT v2_stream_event_pkey PRIMARY KEY (tenant_namespace_id, topic_id, id),
    CONSTRAINT v2_stream_event_topic_uuid7_check CHECK (v2_is_uuid7(topic_id))
);

-- cursor-based reads are scoped to the namespace, not the individual topic, so this index is necessary
CREATE INDEX v2_stream_event_tenant_namespace_idx ON v2_stream_event (tenant_namespace_id, id);

-- -----------------------------------------------------------------------------------------------------
-- 4. Configuration
-- -----------------------------------------------------------------------------------------------------

CREATE TYPE v2_sticky_strategy AS ENUM (
    'NONE',
    'SOFT',
    'HARD'
);
CREATE TYPE v2_paused_queue_behavior AS ENUM (
    'QUEUE',
    'CANCEL',
    'SKIP'
);
CREATE TYPE v2_idempotency_method AS ENUM (
    'TTL',
    'STATUS'
);
CREATE TYPE v2_concurrency_limit_strategy AS ENUM (
    'GROUP_ROUND_ROBIN', 'CANCEL_IN_PROGRESS', 'CANCEL_NEWEST', 'CANCEL_QUEUED_EXCEPT_NEWEST', 'CANCEL_QUEUED_EXCEPT_OLDEST'
);
CREATE TYPE v2_worker_label_comparator AS ENUM (
    'EQUAL', 'NOT_EQUAL', 'GREATER_THAN', 'GREATER_THAN_OR_EQUAL', 'LESS_THAN', 'LESS_THAN_OR_EQUAL'
);
CREATE TYPE v2_task_version_wait_kind AS ENUM (
    'SLEEP',
    'USER_EVENT',
    'PARENT_OVERRIDE'
);
CREATE TYPE v2_wait_action AS ENUM (
    'CREATE',
    'QUEUE',
    'CANCEL',
    'SKIP'
);

-- v2_task_version stores the configuration for a single task, along with auxiliary tables. versions
-- are mutable and are keyed by a UUID v4 id (migrated from v0). versions are incremented when the
-- `version` column is modified, though a `checksum` is still maintained to skip write transactions
-- whenever possible. the `name` of a task is also uniquely identifying within a (tenant_id, namespace).
CREATE TABLE v2_task_version (
    tenant_id                    uuid                                    NOT NULL,
    namespace                    hatchet_resource_id                     NOT NULL,
    last_event_id                bigint,
    chunk_ranges                 int8multirange,
    -- UUIDv4, deliberately: this is migrated from v0 workflow ids for backwards compatibility
    id                           uuid                                    NOT NULL DEFAULT gen_random_uuid(),
    topic_id                     uuid                                    NOT NULL DEFAULT v2_uuid7(),
    -- the user-facing name; a DAG's steps are definitions of their own named "<dag name>/<readable id>"
    name                         hatchet_resource_id                     NOT NULL,
    -- semver as the API sent it, normalized to a leading v
    version                      text                                    NOT NULL DEFAULT 'v0',
    -- the version runs resolve to: the most recently registered one, exactly one per root name
    is_latest                    boolean                                 NOT NULL DEFAULT true,
    -- bumped on every registration that changes the row; cache key for the scheduler
    -- of the registration request; an unchanged checksum skips the write
    checksum                     text                                    NOT NULL,

    -- execution. A DAG's action is its orchestrator's (repository.DAGOrchestratorActionId), held
    -- by the namespace's DAG operator; a DAG is otherwise a task definition like any other, and
    -- what makes it a DAG is its v2_dag_version row (section 11).
    action_id                    hatchet_key                             NOT NULL,
    -- the task runs on a worker's durable slot and keeps a durable log (invocations, spawned
    -- children, waits). DAGs are durable: their log holds their steps.
    is_durable                   boolean                                 NOT NULL DEFAULT false,
    queue                        hatchet_key,  -- NULL means action_id
    schedule_timeout             interval                                NOT NULL DEFAULT INTERVAL '5 minutes',
    execution_timeout            interval                                NOT NULL DEFAULT INTERVAL '60 seconds',
    retries                      integer                                 NOT NULL DEFAULT 0,
    retry_backoff_factor         double precision,
    retry_max_backoff            interval,
    default_priority             integer                                 NOT NULL DEFAULT 1 CHECK (default_priority BETWEEN 1 AND 3),
    sticky                       v2_sticky_strategy                      NOT NULL DEFAULT 'NONE',

    -- batching; batch_max_size IS NULL means the task is not batched
    batch_max_size               integer,
    batch_max_interval           interval,
    batch_group_key              text,         -- CEL over the input
    batch_group_max_runs         integer,
    batch_broadcast_output       boolean                                 NOT NULL DEFAULT false,

    -- idempotency
    idempotency_key_expression   text,         -- CEL over the input
    idempotency_key_ttl          interval,
    idempotency_method           v2_idempotency_method,

    -- event keys that trigger a run; mirrored into v2_task_version_event_trigger for the lookup path
    event_triggers               text[],
    -- opaque user data, never read by the engine
    input_schema                 jsonb,
    custom_user_data             jsonb,

    -- pause state; paused_at IS NOT NULL means paused
    paused_at                    timestamptz,
    paused_cron_behavior         v2_paused_queue_behavior,
    paused_scheduled_behavior    v2_paused_queue_behavior,
    paused_queue_ttl             interval,

    created_at                   timestamptz                             NOT NULL DEFAULT now(),
    updated_at                   timestamptz                             NOT NULL DEFAULT now(),
    deleted_at                   timestamptz,

    -- how many times the task may be taken off a worker that died, NULL for the server's limit
    max_reassignments            integer,

    CONSTRAINT v2_task_version_pkey PRIMARY KEY (id),
    CONSTRAINT v2_task_version_batch_check CHECK (
    batch_max_size               IS                                      NOT NULL
    OR                           (batch_max_interval IS                  NULL AND batch_group_key IS NULL AND batch_group_max_runs IS NULL AND NOT batch_broadcast_output)
    ),
    CONSTRAINT v2_task_version_idempotency_check CHECK (
    (idempotency_key_expression  IS NULL) = (idempotency_method IS NULL)
    AND                          (idempotency_key_ttl IS                 NULL OR idempotency_key_expression IS NOT NULL)
    ),
    CONSTRAINT v2_task_version_pause_check CHECK (
    (paused_at                   IS                                      NULL AND paused_cron_behavior IS NULL AND paused_scheduled_behavior IS NULL AND paused_queue_ttl IS NULL)
    OR                           (paused_at IS                           NOT NULL AND paused_cron_behavior IS NOT NULL AND paused_scheduled_behavior IS NOT NULL AND paused_queue_ttl IS NOT NULL)
    ),
    CONSTRAINT v2_task_version_topic_uuid7_check CHECK (v2_is_uuid7(topic_id))
) WITH (
    -- Registration rewrites the row in place; fillfactor leaves room for those updates to stay HOT.
    fillfactor = 80
);

-- query by name (trigger, cron, schedule, API run)
CREATE UNIQUE INDEX v2_task_version_latest_idx ON v2_task_version (tenant_id, namespace, name)
    WHERE is_latest AND deleted_at IS NULL;

-- query by name and version (registration)
CREATE UNIQUE INDEX v2_task_version_version_idx ON v2_task_version (tenant_id, namespace, name, version)
    WHERE deleted_at IS NULL;

-- `position` is the order of the concurrency strategies for a given version.
CREATE TABLE v2_task_version_concurrency (
    task_version_id       uuid                          NOT NULL,
    position              smallint                      NOT NULL,
    strategy              v2_concurrency_limit_strategy,
    expression            text,  -- CEL over the input: the group key
    max_runs              integer,
    max_runs_expression   text,  -- CEL over the input; NULL means max_runs applies
    shared_strategy_name  hatchet_resource_id,
    CONSTRAINT v2_task_version_concurrency_pkey PRIMARY KEY (task_version_id, position),
    CONSTRAINT v2_task_version_concurrency_check CHECK (
    shared_strategy_name  IS                            NOT NULL
    OR                    (strategy IS                  NOT NULL AND expression IS NOT NULL AND (max_runs IS NOT NULL OR max_runs_expression IS NOT NULL))
    )
);

CREATE TABLE v2_task_version_rate_limit (
    task_version_id      uuid        NOT NULL,
    key                  hatchet_key NOT NULL,
    key_expression       text,
    units                integer     NOT NULL DEFAULT 1,
    units_expression     text,
    limit_value          integer,  -- NULL: the v2_rate_limit row's limit applies
    limit_expression     text,     -- CEL over the input
    duration             text,     -- SECOND, MINUTE, HOUR, ...; NULL: the v2_rate_limit row's window applies
    duration_expression  text,     -- CEL over the input
    CONSTRAINT v2_task_version_rate_limit_pkey PRIMARY KEY (task_version_id, key)
);

CREATE TABLE v2_task_version_desired_worker_label (
    task_version_id  uuid                       NOT NULL,
    key              hatchet_resource_id        NOT NULL,
    str_value        text,
    int_value        integer,
    required         boolean                    NOT NULL,
    comparator       v2_worker_label_comparator NOT NULL,
    weight           integer                    NOT NULL,
    CONSTRAINT v2_task_version_desired_worker_label_pkey PRIMARY KEY (task_version_id, key),
    CONSTRAINT v2_task_version_desired_worker_label_value_check CHECK ((str_value IS NULL) <> (int_value IS NULL))
);

-- One row per slot type the task needs free on its worker, with the units of it. Every version has
-- at least one row: the SDKs send {default: 1} or {durable: 1} when the user declares nothing, and
-- registration writes the same when a client sends none. is_durable on the version is a separate
-- fact: the durable log, not the slot.
CREATE TABLE v2_task_version_slot_request (
    task_version_id  uuid                NOT NULL,
    slot_type        hatchet_resource_id NOT NULL,
    units            integer             NOT NULL,
    CONSTRAINT v2_task_version_slot_request_pkey PRIMARY KEY (task_version_id, slot_type),
    CONSTRAINT v2_task_version_slot_request_units_check CHECK (units > 0)
);

-- conditions, registered in v2_wait_condition on trigger
CREATE TABLE v2_task_version_wait_condition (
    task_version_id     uuid                                                NOT NULL,
    position            smallint                                            NOT NULL,
    kind                v2_task_version_wait_kind                           NOT NULL,
    readable_data_key   hatchet_key                                         NOT NULL,
    action              v2_wait_action                                      NOT NULL DEFAULT 'CREATE',
    or_group_id         uuid                                                NOT NULL,
    expression          text,                 -- CEL over the condition's data
    sleep_duration      interval,             -- SLEEP
    event_key           hatchet_key,          -- USER_EVENT
    parent_readable_id  hatchet_resource_id,  -- PARENT_OVERRIDE
    CONSTRAINT v2_task_version_wait_condition_pkey PRIMARY KEY (task_version_id, position),
    CONSTRAINT v2_task_version_wait_condition_kind_check CHECK (
    (kind               = 'SLEEP' AND sleep_duration IS                     NOT NULL)
    OR                  (kind = 'USER_EVENT' AND event_key IS               NOT NULL)
    OR                  (kind = 'PARENT_OVERRIDE' AND parent_readable_id IS NOT NULL)
    )
);

CREATE TABLE v2_task_version_event_trigger (
    tenant_id        uuid                NOT NULL,
    namespace        hatchet_resource_id NOT NULL,
    event_key        hatchet_key         NOT NULL,
    task_version_id  uuid                NOT NULL,
    CONSTRAINT v2_task_version_event_trigger_pkey PRIMARY KEY (tenant_id, namespace, event_key, task_version_id)
);

CREATE INDEX v2_task_version_event_trigger_task_version_idx ON v2_task_version_event_trigger (task_version_id);

-- Shared concurrency strategies, one per (tenant, namespace, name), referenced by
-- v2_task_version_concurrency.shared_strategy_name. Scoped to the namespace (not the tenant, as v1's
-- v1_tenant_concurrency was) because a limit is enforced by exactly one single-threaded scheduler and
-- the scheduler is per namespace.
CREATE TABLE v2_concurrency_strategy (
    tenant_id            uuid                          NOT NULL,
    namespace            hatchet_resource_id           NOT NULL,
    last_event_id        bigint                        NOT NULL,
    chunk_ranges         int8multirange                NOT NULL,
    name                 hatchet_resource_id           NOT NULL,
    -- the topic CONCURRENCY_STRATEGY_* events are on, a UUIDv7 minted by the writer that creates the
    -- row (the same batch appends the first event on it); this row is the mapping from the name to
    -- the topic, and the row is the topic's projection
    topic_id             uuid                          NOT NULL,
    strategy             v2_concurrency_limit_strategy NOT NULL,
    expression           text                          NOT NULL,
    max_runs             integer                       NOT NULL,
    max_runs_expression  text,
    created_at           timestamptz                   NOT NULL DEFAULT now(),
    updated_at           timestamptz                   NOT NULL DEFAULT now(),
    CONSTRAINT v2_concurrency_strategy_pkey PRIMARY KEY (tenant_id, namespace, name),
    CONSTRAINT v2_concurrency_strategy_topic_uuid7_check CHECK (v2_is_uuid7(topic_id))
);

-- -----------------------------------------------------------------------------------------------------
-- 5. Task and durable log views
-- -----------------------------------------------------------------------------------------------------

CREATE TYPE v2_run_active_status AS ENUM (
    'QUEUED',                  -- eligible for assignment
    'BLOCKED_BY_CONCURRENCY',  -- waiting on a concurrency slot
    'BLOCKED_BY_RATE_LIMIT',   -- waiting on a rate limit window
    'WAITING_FOR_RETRY',       -- waiting on retry_after
    'WAITING_FOR_CONDITIONS',  -- waiting on v2_wait_condition rows (user events, sleeps, parents)
    'PAUSED',                  -- the task version is paused (v2_task_version.paused_at)
    'ASSIGNED',                -- sent to a worker, not yet acked
    'RUNNING'                  -- acked by the worker
);

CREATE TYPE v2_run_final_status AS ENUM (
    'COMPLETED',
    'FAILED',
    'CANCELLED',
    'SKIPPED'
);

-- v2_active_runs are runs which are either queued or running. this is a high-churn table, lots of inserts and
-- deletes and thus a lot of autovacuum. payload data such as the input is stored in the corresponding TASK_CREATED
-- event.
CREATE TABLE v2_active_runs (
    tenant_id              uuid                 NOT NULL,
    tenant_namespace_id    bigint               NOT NULL,  -- v2_tenant_namespace.id (section header)
    last_event_id          bigint               NOT NULL,
    chunk_ranges           int8multirange       NOT NULL,
    id                     uuid                 NOT NULL,  -- UUIDv7; also the topic id
    task_version_id        uuid                 NOT NULL,
    status                 v2_run_active_status NOT NULL DEFAULT 'QUEUED',

    -- place in the spawn tree. root_task_id is what the API calls the run; for a single task it is
    -- the task itself, for a DAG step it is the orchestrator (or the orchestrator's root).
    root_task_id           uuid                 NOT NULL,
    parent_task_id         uuid,
    child_index            integer,
    child_key              hatchet_key,
    display_name           hatchet_key          NOT NULL,

    -- scheduling inputs, evaluated at insert and immutable afterwards. action_id and queue are
    -- snapshotted from the (mutable) version row so a queued task cannot move under the in-memory queue.
    action_id              hatchet_key,
    queue                  hatchet_key,
    priority               integer              NOT NULL DEFAULT 1 CHECK (priority BETWEEN 1 AND 3),
    sticky                 v2_sticky_strategy   NOT NULL DEFAULT 'NONE',
    desired_worker_id      uuid,
    desired_worker_labels  jsonb,
    -- evaluated v2_task_version_concurrency rows, in position order
    concurrency_keys       text[],
    -- parallel; NULL element: the row's static max_runs applies
    concurrency_max_runs   integer[],
    rate_limit_keys        text[],                         -- evaluated v2_task_version_rate_limit rows
    rate_limit_units       integer[],                      -- parallel to rate_limit_keys
    batch_key              hatchet_key,
    schedule_timeout_at    timestamptz          NOT NULL,
    idempotency_key        hatchet_key,
    triggering_event_id    uuid,
    -- the TASK_CREATED event, in the first chunk; holds or references the input
    created_event_id       bigint               NOT NULL,
    additional_metadata    jsonb,

    -- projected state; HOT updates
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
) WITH (
    fillfactor = 70,
    autovacuum_vacuum_scale_factor = 0.05,
    autovacuum_analyze_scale_factor = 0.05,
    autovacuum_vacuum_threshold = 50,
    autovacuum_analyze_threshold = 50,
    autovacuum_vacuum_cost_delay = 2,
    autovacuum_vacuum_cost_limit = 2000
);

-- index used for scanning the entire active runs table for a given namespace
CREATE INDEX v2_active_runs_tenant_namespace_idx ON v2_active_runs (tenant_namespace_id, id);

-- v2_finalized_runs is a range-partitioned table on the UUIDv7 id. the partitioning is used for quick
-- data deletion, but every lookup should be by the pkey which should arbitrarily prune to one partition.
-- runs move here after v2_active_runs, so this is a high-insert, low-churn table.
CREATE TABLE v2_finalized_runs (
    tenant_id            uuid                NOT NULL,
    tenant_namespace_id  bigint              NOT NULL,  -- v2_tenant_namespace.id, copied from the active row
    last_event_id        bigint              NOT NULL,
    chunk_ranges         int8multirange      NOT NULL,
    id                   uuid                NOT NULL,
    task_version_id      uuid                NOT NULL,
    status               v2_run_final_status NOT NULL,
    root_task_id         uuid                NOT NULL,
    parent_task_id       uuid,
    child_index          integer,
    child_key            hatchet_key,
    display_name         hatchet_key         NOT NULL,
    retry_count          integer             NOT NULL,
    worker_id            uuid,
    started_at           timestamptz,
    finalized_at         timestamptz         NOT NULL,
    error_message        text,
    created_event_id     bigint              NOT NULL,  -- the TASK_CREATED event, in the first chunk
    -- the final lifecycle event; holds or references the output
    finalized_event_id   bigint              NOT NULL,
    triggering_event_id  uuid,
    additional_metadata  jsonb,                         -- the run's list filters, kept from its active row
    CONSTRAINT v2_finalized_runs_pkey PRIMARY KEY (id),
    CONSTRAINT v2_finalized_runs_id_uuid7_check CHECK (v2_is_uuid7(id))
) PARTITION BY RANGE (id);

-- v2_durable_task tracks the invocation count and nodes for a currently running durable task.
-- when the durable task completes, these rows are deleted and the event history is referenced on v2_finalized_runs
-- instead.
-- v2 has no branch ids: node ids are monotonic across invocations and a fork is a new TASK_CREATED on
-- the same topic. snapshot and snapshot_event_id bound a replay (a resume reads only chunk ids at or
-- after snapshot_event_id); their writer is to come.
CREATE TABLE v2_durable_task (
    tenant_id               uuid           NOT NULL,
    tenant_namespace_id     bigint         NOT NULL,
    last_event_id           bigint         NOT NULL,
    chunk_ranges            int8multirange NOT NULL,
    task_id                 uuid           NOT NULL,
    invocation_count        integer        NOT NULL DEFAULT 0,
    latest_node_id          bigint         NOT NULL DEFAULT 0,
    latest_satisfied_order  bigint         NOT NULL DEFAULT 0,
    snapshot                jsonb,
    snapshot_event_id       bigint,
    CONSTRAINT v2_durable_task_pkey PRIMARY KEY (task_id),
    CONSTRAINT v2_durable_task_id_uuid7_check CHECK (v2_is_uuid7(task_id)),
    CONSTRAINT v2_durable_task_snapshot_check CHECK ((snapshot IS NULL) = (snapshot_event_id IS NULL))
) WITH (
    fillfactor = 70,
    autovacuum_vacuum_scale_factor = 0.05,
    autovacuum_analyze_scale_factor = 0.05,
    autovacuum_vacuum_threshold = 50,
    autovacuum_analyze_threshold = 50,
    autovacuum_vacuum_cost_delay = 2,
    autovacuum_vacuum_cost_limit = 2000
);

CREATE TYPE v2_wait_kind AS ENUM (
    'USER_EVENT',
    'SLEEP',
    'TASK_COMPLETION'
);

-- v2_wait_condition tracks what currently running tasks are waiting for. a row represents an unresolved OR
-- group: satisfied groups are an entry in the event log, and the scheduler aggregates satisfied entries
-- when all OR groups resolve.
CREATE TABLE v2_wait_condition (
    tenant_id            uuid                                              NOT NULL,
    tenant_namespace_id  bigint                                            NOT NULL,
    last_event_id        bigint                                            NOT NULL,
    chunk_ranges         int8multirange                                    NOT NULL,
    task_id              uuid                                              NOT NULL,  -- the waiting task
    id                   bigint                                            GENERATED ALWAYS AS IDENTITY,
    -- the durable log entry this resolves, if any
    durable_node_id      bigint,
    kind                 v2_wait_kind                                      NOT NULL,
    or_group_id          uuid                                              NOT NULL,
    action               v2_wait_action                                    NOT NULL DEFAULT 'QUEUE',
    readable_data_key    hatchet_key                                       NOT NULL,
    expression           text,
    event_key            hatchet_key,                                                 -- USER_EVENT
    wait_for_task_id     uuid,                                                        -- TASK_COMPLETION
    sleep_until          timestamptz,                                                 -- SLEEP
    registered_at        timestamptz                                       NOT NULL DEFAULT now(),
    CONSTRAINT v2_wait_condition_pkey PRIMARY KEY (task_id, id),
    CONSTRAINT v2_wait_condition_kind_check CHECK (
    (kind                = 'USER_EVENT' AND event_key IS                   NOT NULL)
    OR                   (kind = 'SLEEP' AND sleep_until IS                NOT NULL)
    OR                   (kind = 'TASK_COMPLETION' AND wait_for_task_id IS NOT NULL)
    )
) WITH (
    autovacuum_vacuum_scale_factor = 0.05,
    autovacuum_analyze_scale_factor = 0.05,
    autovacuum_vacuum_threshold = 50,
    autovacuum_analyze_threshold = 50,
    autovacuum_vacuum_cost_delay = 2,
    autovacuum_vacuum_cost_limit = 2000
);

CREATE INDEX v2_wait_condition_event_key_idx ON v2_wait_condition (tenant_namespace_id, event_key) WHERE kind = 'USER_EVENT';
CREATE INDEX v2_wait_condition_sleep_idx ON v2_wait_condition (tenant_namespace_id, sleep_until) WHERE kind = 'SLEEP';
CREATE INDEX v2_wait_condition_task_completion_idx ON v2_wait_condition (wait_for_task_id) WHERE kind = 'TASK_COMPLETION';
CREATE INDEX v2_wait_condition_tenant_namespace_idx ON v2_wait_condition (tenant_namespace_id, id);

-- -----------------------------------------------------------------------------------------------------
-- 5b. OLAP read table
-- -----------------------------------------------------------------------------------------------------

-- these are the filterable API statuses, derived from v2_run_active_status and v2_run_final_status
CREATE TYPE v2_olap_run_status AS ENUM (
    'QUEUED',
    'RUNNING',
    'COMPLETED',
    'FAILED',
    'CANCELLED'
);

-- v2_olap_run is a range-partitioned search index of all tenant runs. it doesn't store payloads, the columns
-- stored on this table are only used for the listing runs. readers can read this as a stale list or use
-- the last_event_id as a cursor to consume the event log from to get a transactionally-safe view of runs.
CREATE TABLE v2_olap_run (
    -- every list is one tenant's: the authorization filter of every query, not an index key
    tenant_id            uuid               NOT NULL,
    -- the chunk tables' key (the namespace is v2_tenant_namespace); the first column of every list index
    tenant_namespace_id  bigint             NOT NULL,
    -- the pointer: the writer applies only an event above it
    last_event_id        bigint             NOT NULL,
    -- the chunk of the TASK_CREATED event: the input, the root of the tree
    created_chunk_id     bigint             NOT NULL,
    -- the chunk of the final event: the output, the error; NULL while the run is live
    finalized_chunk_id   bigint,
    -- UUIDv7; the task id and topic; the sort key; since / until are id bounds
    id                   uuid               NOT NULL,
    -- workflow_ids; the display name through v2_task_version
    task_version_id      uuid               NOT NULL,
    -- only_tasks hides the DAG rows; the API's type
    is_dag               boolean            NOT NULL,
    -- a DAG's step: the DAG operator spawned it as one (the TASK_CREATED header's waiter is a DAG run); the metrics of 5c leave it out (its DAG run is the counted one, as in v1)
    is_step              boolean            NOT NULL,
    is_durable           boolean            NOT NULL,  -- the API's isDurable
    -- the default list shows the roots of the spawn tree (root_task_id = id in the header): a task, a DAG run, a spawned child; not a DAG's steps
    is_root              boolean            NOT NULL,
    -- statuses; the status and point metrics
    status               v2_olap_run_status NOT NULL DEFAULT 'QUEUED',
    -- parent_task_external_id; a DAG run's tasks; a fan-out parent's children
    parent_task_id       uuid,
    worker_id            uuid,                         -- worker_id (the task list)
    -- triggering_event_external_id; the events list's run summary
    triggering_event_id  uuid,
    -- the TASK_CREATED event, by primary key in created_chunk_id
    created_event_id     bigint             NOT NULL,
    -- the final lifecycle event, by primary key in finalized_chunk_id
    finalized_event_id   bigint,
    idempotency_key      hatchet_key,                  -- idempotency_keys
    -- additional_metadata (@>), and the document a listed row shows
    additional_metadata  jsonb,
    -- the first TASK_STARTED; shown, not filtered
    started_at           timestamptz,
    -- the final event's time; shown, not filtered
    finished_at          timestamptz,
    CONSTRAINT v2_olap_run_pkey PRIMARY KEY (id),
    CONSTRAINT v2_olap_run_id_uuid7_check CHECK (v2_is_uuid7(id))
) PARTITION BY RANGE (id);

CREATE INDEX v2_olap_run_namespace_idx ON v2_olap_run (tenant_namespace_id, id) INCLUDE (is_dag, is_root);
CREATE INDEX v2_olap_run_namespace_status_idx ON v2_olap_run (tenant_namespace_id, status, id) INCLUDE (is_dag, is_root);
CREATE INDEX v2_olap_run_namespace_version_idx ON v2_olap_run (tenant_namespace_id, task_version_id, id);
CREATE INDEX v2_olap_run_parent_idx ON v2_olap_run (parent_task_id, id) WHERE parent_task_id IS NOT NULL;
CREATE INDEX v2_olap_run_triggering_event_idx ON v2_olap_run (triggering_event_id) WHERE triggering_event_id IS NOT NULL;
CREATE INDEX v2_olap_run_namespace_idempotency_key_idx ON v2_olap_run (tenant_namespace_id, idempotency_key, id) WHERE idempotency_key IS NOT NULL;

-- additional_metadata @> filters; jsonb_path_ops is the smaller operator class and @>
-- is the only operator the filters use
CREATE INDEX v2_olap_run_additional_metadata_idx ON v2_olap_run USING gin (additional_metadata jsonb_path_ops);

-- v2_olap_event is a range-partitioned search index for user events. it also doesn't store payloads.
CREATE TABLE v2_olap_event (
    tenant_id            uuid        NOT NULL,
    tenant_namespace_id  bigint      NOT NULL,
    last_event_id        bigint      NOT NULL,
    chunk_id             bigint      NOT NULL,
    id                   uuid        NOT NULL,
    key                  hatchet_key NOT NULL,
    additional_metadata  jsonb,
    CONSTRAINT v2_olap_event_pkey PRIMARY KEY (id),
    CONSTRAINT v2_olap_event_id_uuid7_check CHECK (v2_is_uuid7(id))
) PARTITION BY RANGE (id);

CREATE INDEX v2_olap_event_namespace_idx ON v2_olap_event (tenant_namespace_id, id);
CREATE INDEX v2_olap_event_namespace_key_idx ON v2_olap_event (tenant_namespace_id, key, id);

-- additional_metadata @> filters; jsonb_path_ops is the smaller operator class and @>
-- is the only operator the filters use
CREATE INDEX v2_olap_event_additional_metadata_idx ON v2_olap_event USING gin (additional_metadata jsonb_path_ops);

-- -----------------------------------------------------------------------------------------------------
-- 5c. OLAP continuous aggregates
-- -----------------------------------------------------------------------------------------------------

CREATE TABLE v2_olap_run_minute (
    tenant_id            uuid        NOT NULL,
    tenant_namespace_id  bigint      NOT NULL,
    -- date_bin('1 minute', v2_uuid7_timestamp(run id), epoch)
    bucket               timestamptz NOT NULL,
    task_version_id      uuid        NOT NULL,
    is_step              boolean     NOT NULL,
    queued_count         bigint      NOT NULL DEFAULT 0,
    running_count        bigint      NOT NULL DEFAULT 0,
    completed_count      bigint      NOT NULL DEFAULT 0,
    failed_count         bigint      NOT NULL DEFAULT 0,
    cancelled_count      bigint      NOT NULL DEFAULT 0,
    -- the rows in EVICTED. v2_olap_run_status has no EVICTED yet (an evicted durable task reads RUNNING),
    -- so nothing writes this until it does
    evicted_count        bigint      NOT NULL DEFAULT 0,
    CONSTRAINT v2_olap_run_minute_pkey PRIMARY KEY (tenant_namespace_id, bucket, task_version_id, is_step)
) PARTITION BY RANGE (bucket);

-- deltas that get applied to the minute tables periodically. readers should union with v2_olap_run_minute
CREATE TABLE v2_olap_run_minute_delta (
    id                   bigint      GENERATED ALWAYS AS IDENTITY,
    tenant_id            uuid        NOT NULL,
    tenant_namespace_id  bigint      NOT NULL,
    bucket               timestamptz NOT NULL,
    task_version_id      uuid        NOT NULL,
    is_step              boolean     NOT NULL,
    queued_count         integer     NOT NULL DEFAULT 0,
    running_count        integer     NOT NULL DEFAULT 0,
    completed_count      integer     NOT NULL DEFAULT 0,
    failed_count         integer     NOT NULL DEFAULT 0,
    cancelled_count      integer     NOT NULL DEFAULT 0,
    evicted_count        integer     NOT NULL DEFAULT 0,
    CONSTRAINT v2_olap_run_minute_delta_pkey PRIMARY KEY (id)
) WITH (
    autovacuum_vacuum_scale_factor = 0,
    autovacuum_vacuum_threshold = 1000,
    autovacuum_analyze_scale_factor = 0,
    autovacuum_analyze_threshold = 1000,
    autovacuum_vacuum_cost_delay = 0
);

-- a read sums the unfolded deltas of its window beside the aggregate rows
CREATE INDEX v2_olap_run_minute_delta_namespace_idx ON v2_olap_run_minute_delta (tenant_namespace_id, bucket);

-- v2_olap_run_event_minute counts the status transitions of the task rows of v2_olap_run (NOT is_dag: a DAG
-- run's own transitions are not counted, its steps' are), in the minute of the run's creation, as v1 buckets
-- task events by task_inserted_at. a column is +1 for every transition into that status the writer applied:
-- queued is the creation and every requeue, running every assignment, completed / failed / cancelled the one
-- final event, evicted every eviction. counts only go up: a replay or a guarded no-op writes nothing and
-- nothing is subtracted. the billable runs of a window are completed + failed + cancelled.
CREATE TABLE v2_olap_run_event_minute (
    tenant_id            uuid        NOT NULL,
    tenant_namespace_id  bigint      NOT NULL,
    -- date_bin('1 minute', v2_uuid7_timestamp(run id), epoch)
    bucket               timestamptz NOT NULL,
    task_version_id      uuid        NOT NULL,
    is_step              boolean     NOT NULL,
    queued_count         bigint      NOT NULL DEFAULT 0,
    running_count        bigint      NOT NULL DEFAULT 0,
    completed_count      bigint      NOT NULL DEFAULT 0,
    failed_count         bigint      NOT NULL DEFAULT 0,
    cancelled_count      bigint      NOT NULL DEFAULT 0,
    evicted_count        bigint      NOT NULL DEFAULT 0,
    CONSTRAINT v2_olap_run_event_minute_pkey PRIMARY KEY (tenant_namespace_id, bucket, task_version_id, is_step)
) PARTITION BY RANGE (bucket);

-- deltas that get applied to v2_olap_run_event_minute periodically. readers should union with it
CREATE TABLE v2_olap_run_event_minute_delta (
    id                   bigint      GENERATED ALWAYS AS IDENTITY,
    tenant_id            uuid        NOT NULL,
    tenant_namespace_id  bigint      NOT NULL,
    bucket               timestamptz NOT NULL,
    task_version_id      uuid        NOT NULL,
    is_step              boolean     NOT NULL,
    queued_count         integer     NOT NULL DEFAULT 0,
    running_count        integer     NOT NULL DEFAULT 0,
    completed_count      integer     NOT NULL DEFAULT 0,
    failed_count         integer     NOT NULL DEFAULT 0,
    cancelled_count      integer     NOT NULL DEFAULT 0,
    evicted_count        integer     NOT NULL DEFAULT 0,
    CONSTRAINT v2_olap_run_event_minute_delta_pkey PRIMARY KEY (id)
) WITH (
    autovacuum_vacuum_scale_factor = 0,
    autovacuum_vacuum_threshold = 1000,
    autovacuum_analyze_scale_factor = 0,
    autovacuum_analyze_threshold = 1000,
    autovacuum_vacuum_cost_delay = 0
);

CREATE INDEX v2_olap_run_event_minute_delta_namespace_idx ON v2_olap_run_event_minute_delta (tenant_namespace_id, bucket);

-- v2_olap_event_minute counts the user events of v2_olap_event in the minute of their creation. +1 per event
-- row inserted; a replay writes nothing.
CREATE TABLE v2_olap_event_minute (
    tenant_id            uuid        NOT NULL,
    tenant_namespace_id  bigint      NOT NULL,
    -- date_bin('1 minute', v2_uuid7_timestamp(event id), epoch)
    bucket               timestamptz NOT NULL,
    event_count          bigint      NOT NULL DEFAULT 0,
    CONSTRAINT v2_olap_event_minute_pkey PRIMARY KEY (tenant_namespace_id, bucket)
) PARTITION BY RANGE (bucket);

-- deltas that get applied to v2_olap_event_minute periodically. readers should union with it
CREATE TABLE v2_olap_event_minute_delta (
    id                   bigint      GENERATED ALWAYS AS IDENTITY,
    tenant_id            uuid        NOT NULL,
    tenant_namespace_id  bigint      NOT NULL,
    bucket               timestamptz NOT NULL,
    event_count          integer     NOT NULL DEFAULT 0,
    CONSTRAINT v2_olap_event_minute_delta_pkey PRIMARY KEY (id)
) WITH (
    autovacuum_vacuum_scale_factor = 0,
    autovacuum_vacuum_threshold = 1000,
    autovacuum_analyze_scale_factor = 0,
    autovacuum_analyze_threshold = 1000,
    autovacuum_vacuum_cost_delay = 0
);

CREATE INDEX v2_olap_event_minute_delta_namespace_idx ON v2_olap_event_minute_delta (tenant_namespace_id, bucket);

-- v2_olap_stream_bytes_minute is the durable stream payload bytes a tenant published and was delivered, per
-- minute, on the tenant's default namespace (where a stream's events are). the stream service counts in
-- memory and each process adds its totals once per flush interval, in the minute of the flush, so there is
-- no delta table.
CREATE TABLE v2_olap_stream_bytes_minute (
    tenant_id            uuid        NOT NULL,
    tenant_namespace_id  bigint      NOT NULL,
    bucket               timestamptz NOT NULL,
    published_bytes      bigint      NOT NULL DEFAULT 0,
    delivered_bytes      bigint      NOT NULL DEFAULT 0,
    CONSTRAINT v2_olap_stream_bytes_minute_pkey PRIMARY KEY (tenant_namespace_id, bucket)
) PARTITION BY RANGE (bucket);

-- -----------------------------------------------------------------------------------------------------
-- 5d. Logs
-- -----------------------------------------------------------------------------------------------------

CREATE TYPE v2_log_line_level AS ENUM (
    'DEBUG',
    'INFO',
    'WARN',
    'ERROR'
);

-- v2_log_line is the lines a task logs through the SDK (PutLog). it is not a projection of the event log:
-- the ingest process inserts the lines directly, in batches, best effort. a batch that fails is logged
-- and dropped, nothing retries it and nothing points at it from the log. a line's time is its id.
CREATE TABLE v2_log_line (
    tenant_id            uuid              NOT NULL,  -- the authorization filter of every query
    -- v2_tenant_namespace.id; the first column of the tenant-wide index
    tenant_namespace_id  bigint            NOT NULL,
    task_id              uuid              NOT NULL,  -- the run the line belongs to
    task_version_id      uuid              NOT NULL,  -- the run's version: workflow_ids
    -- UUIDv7 minted at ingest: the line's time and the sort key; since / until are id bounds
    id                   uuid              NOT NULL,
    level                v2_log_line_level NOT NULL DEFAULT 'INFO',
    message              text              NOT NULL,
    metadata             jsonb,
    -- the task's retry count when the line was put; the API's attempt is retry_count + 1
    retry_count          integer           NOT NULL DEFAULT 0,
    CONSTRAINT v2_log_line_pkey PRIMARY KEY (id),
    CONSTRAINT v2_log_line_id_uuid7_check CHECK (v2_is_uuid7(id))
) PARTITION BY RANGE (id);

-- a task's page of lines, oldest or newest first, since / until as id bounds
CREATE INDEX v2_log_line_task_idx ON v2_log_line (task_id, id);
-- the tenant's logs page: the namespace's lines newest first (a tenant-wide page merges one range per
-- namespace, as the run list does). the level, search and version filters are predicates on the walk
-- of the window, not index columns: a page reads the lines of its window once, and a level column
-- would serve only the level-only filter.
CREATE INDEX v2_log_line_namespace_idx ON v2_log_line (tenant_namespace_id, id);

-- v2_log_line_minute counts a namespace's lines per level in the minute of their id, per task version.
-- +1 per line inserted, written by the insert statement itself. the logs point metrics read it when
-- their filters are levels and workflow ids, and count the table when they search or name tasks.
CREATE TABLE v2_log_line_minute (
    tenant_id            uuid        NOT NULL,
    tenant_namespace_id  bigint      NOT NULL,
    -- date_bin('1 minute', v2_uuid7_timestamp(line id), epoch)
    bucket               timestamptz NOT NULL,
    task_version_id      uuid        NOT NULL,
    debug_count          bigint      NOT NULL DEFAULT 0,
    info_count           bigint      NOT NULL DEFAULT 0,
    warn_count           bigint      NOT NULL DEFAULT 0,
    error_count          bigint      NOT NULL DEFAULT 0,
    CONSTRAINT v2_log_line_minute_pkey PRIMARY KEY (tenant_namespace_id, bucket, task_version_id)
) PARTITION BY RANGE (bucket);

-- deltas that get applied to v2_log_line_minute periodically. readers should union with it
CREATE TABLE v2_log_line_minute_delta (
    id                   bigint      GENERATED ALWAYS AS IDENTITY,
    tenant_id            uuid        NOT NULL,
    tenant_namespace_id  bigint      NOT NULL,
    bucket               timestamptz NOT NULL,
    task_version_id      uuid        NOT NULL,
    debug_count          integer     NOT NULL DEFAULT 0,
    info_count           integer     NOT NULL DEFAULT 0,
    warn_count           integer     NOT NULL DEFAULT 0,
    error_count          integer     NOT NULL DEFAULT 0,
    CONSTRAINT v2_log_line_minute_delta_pkey PRIMARY KEY (id)
) WITH (
    autovacuum_vacuum_scale_factor = 0,
    autovacuum_vacuum_threshold = 1000,
    autovacuum_analyze_scale_factor = 0,
    autovacuum_analyze_threshold = 1000,
    autovacuum_vacuum_cost_delay = 0
);

CREATE INDEX v2_log_line_minute_delta_namespace_idx ON v2_log_line_minute_delta (tenant_namespace_id, bucket);

-- -----------------------------------------------------------------------------------------------------
-- 5e. Traces
-- -----------------------------------------------------------------------------------------------------

CREATE TYPE v2_otel_span_kind AS ENUM (
    'UNSPECIFIED',
    'INTERNAL',
    'SERVER',
    'CLIENT',
    'PRODUCER',
    'CONSUMER'
);

CREATE TYPE v2_otel_status_code AS ENUM (
    'UNSET',
    'OK',
    'ERROR'
);

-- v2_otel_span is one span of a tenant's traces: the spans the SDKs export to the engine's OTLP endpoint,
-- and the engine's own spans of a run's lifecycle (hatchet.engine.*), which the OLAP writer derives from
-- the log after each batch it applies, with ids derived from the run id and attempt, so a replay writes
-- the same rows. spans are the tenant's, not a namespace's: an export carries a tenant alone. writes are
-- best effort and not guarded by a pointer: a duplicate is the conflict, a lost span stays lost. a span is
-- read by trace, found through the lookup below. range-partitioned by day on start_time, created and
-- dropped with the OLAP tables.
CREATE TABLE v2_otel_span (
    tenant_id            uuid                NOT NULL,
    trace_id             bytea               NOT NULL,                    -- 16 bytes
    span_id              bytea               NOT NULL,                    -- 8 bytes
    parent_span_id       bytea,                                           -- NULL on a root span
    name                 text                NOT NULL,
    kind                 v2_otel_span_kind   NOT NULL DEFAULT 'UNSPECIFIED',
    service_name         text                NOT NULL DEFAULT 'unknown',  -- the resource's service.name
    status_code          v2_otel_status_code NOT NULL DEFAULT 'UNSET',
    status_message       text,
    duration_ns          bigint              NOT NULL DEFAULT 0,
    resource_attributes  jsonb,
    span_attributes      jsonb,
    scope_name           text,
    scope_version        text,
    -- the task the span is about (hatchet.step_run_id)
    run_id               uuid,
    -- what the API calls the run: a step's DAG run, else the task itself
    workflow_run_id      uuid,
    attempt              integer             NOT NULL DEFAULT 0,
    start_time           timestamptz         NOT NULL,
    CONSTRAINT v2_otel_span_pkey PRIMARY KEY (tenant_id, trace_id, start_time, span_id)
) PARTITION BY RANGE (start_time);

-- v2_otel_trace_lookup finds a run's trace: one row per (run, attempt, trace) a span named, under the task
-- id and under the workflow run id. the read takes the highest attempt's newest trace. range-partitioned by
-- the run id's day, so a run's rows go with its day.
CREATE TABLE v2_otel_trace_lookup (
    tenant_id   uuid        NOT NULL,
    run_id      uuid        NOT NULL,  -- UUIDv7
    attempt     integer     NOT NULL,
    trace_id    bytea       NOT NULL,
    start_time  timestamptz NOT NULL,  -- the first span's start that named the trace
    CONSTRAINT v2_otel_trace_lookup_pkey PRIMARY KEY (run_id, attempt, trace_id),
    CONSTRAINT v2_otel_trace_lookup_run_id_uuid7_check CHECK (v2_is_uuid7(run_id))
) PARTITION BY RANGE (run_id);

-- -----------------------------------------------------------------------------------------------------
-- 6. Durable streams
-- -----------------------------------------------------------------------------------------------------
--
-- A durable stream is a topic (UUIDv7) whose events have kind STREAM_MESSAGE, and this view holds the
-- per-stream state. Messages are events, so retention, offload and replay are the chunk machinery,
-- with nothing stream-specific.
--
-- The producer constraints, and how the log satisfies each:
--
--   1. Offsets are contiguous per stream and become visible in order. Offsets are reserved from
--      last_offset under this row's lock, held until commit: a
--      publish batch runs UPDATE v2_durable_stream SET last_offset = last_offset + n ... RETURNING, then
--      appends n events whose payloads carry offsets last_offset+1 .. last_offset+n. Because the row
--      lock is held to commit, commits to one stream are serialized, so within a stream event id
--      order, offset order and commit order are the same thing. A subscriber paging on event id (the
--      primary key of the chunk tables) therefore never skips an event that commits later with a
--      smaller id. Streams are the one topic kind in v2 that serializes its writers; tasks do not
--      need this because a task's writers are already serialized by its scheduler.
--   2. Producer dedup. Each message carries (producer_id, producer_seq); v2_durable_stream_producer_cursor
--      keeps a producer's last stored seq, checked and advanced in the publish transaction, so a
--      retried publish is a no-op.
--   3. Reset. starting_offset is the offset a subscriber without a cursor starts after; a reset
--      sets it to last_offset.
--   4. Large payloads. A message body over the inline cap is written as a PAYLOAD event on the stream
--      topic ahead of the publish and the STREAM_MESSAGE event references it.
--   5. Reads. A subscriber at cursor c reads events with id > c on the chunks in chunk_ranges, which for
--      a live stream is an index range on the open chunk. A cursor into an expired chunk is a gap,
--      reported as such.
--   6. Placement. A stream lives on its namespace's partition, so all of its events share one
--      sequence and one id order; a namespace move is the only time a stream's events span partitions,
--      and chunk_ranges still locates every one of them.
--
-- Every publish updates this row (last_offset, last_published_at, last_event_id, maybe chunk_ranges), so
-- it is sized for HOT updates and vacuumed aggressively.
CREATE TABLE v2_durable_stream (
    tenant_id          uuid                NOT NULL,
    namespace          hatchet_resource_id NOT NULL,
    last_event_id      bigint              NOT NULL DEFAULT 0,
    chunk_ranges       int8multirange      NOT NULL DEFAULT '{}',
    topic_id           uuid                NOT NULL,  -- UUIDv7; the topic in the log
    name               hatchet_resource_id NOT NULL,  -- the user-facing stream name
    created_at         timestamptz         NOT NULL DEFAULT now(),
    last_published_at  timestamptz         NOT NULL DEFAULT now(),
    -- the last offset reserved; writers lock this row for the duration of the publish transaction
    last_offset        bigint              NOT NULL DEFAULT 0,
    -- subscribers without a cursor start after this offset
    starting_offset    bigint              NOT NULL DEFAULT 0,
    CONSTRAINT v2_stream_pkey PRIMARY KEY (topic_id),
    CONSTRAINT v2_stream_name_key UNIQUE (tenant_id, namespace, name),
    CONSTRAINT v2_stream_id_uuid7_check CHECK (v2_is_uuid7(topic_id))
) WITH (
    fillfactor = 70,
    autovacuum_vacuum_scale_factor = 0.05,
    autovacuum_analyze_scale_factor = 0.05,
    autovacuum_vacuum_threshold = 50,
    autovacuum_analyze_threshold = 50,
    autovacuum_vacuum_cost_delay = 2,
    autovacuum_vacuum_cost_limit = 2000
);

-- One row per (stream, producer) holding the producer's last stored seq. The row is updated in place
-- (it is written in the same transaction that already locks the stream row) and idle rows are deleted
-- by updated_at.
CREATE TABLE v2_durable_stream_producer_cursor (
    topic_id     uuid        NOT NULL,
    producer_id  text        NOT NULL,
    last_seq     bigint      NOT NULL,
    updated_at   timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT v2_durable_stream_producer_cursor_pkey PRIMARY KEY (topic_id, producer_id)
) WITH (fillfactor = 70);

CREATE INDEX v2_durable_stream_producer_cursor_idle_idx ON v2_durable_stream_producer_cursor (updated_at);


-- -----------------------------------------------------------------------------------------------------
-- 7. Triggers and tenant resources
-- -----------------------------------------------------------------------------------------------------

CREATE TYPE v2_trigger_method AS ENUM (
    'DEFAULT',
    'API'
);

-- v2_cron_triggers stores crons and when they'll fire next.
CREATE TABLE v2_cron_trigger (
    tenant_id            uuid                NOT NULL,
    namespace            hatchet_resource_id NOT NULL,
    -- log pointer: this row is the projection of topic_id's topic (CRON_PUT, CRON_TRIGGERED, ...)
    last_event_id        bigint              NOT NULL,
    chunk_ranges         int8multirange      NOT NULL,
    -- UUIDv4: copied from v1 at cutover, the public handle
    id                   uuid                NOT NULL,
    -- the cron's topic in the log, a UUIDv7 like every topic, minted by the writer that creates the row
    topic_id             uuid                NOT NULL DEFAULT v2_uuid7(),
    task_name            hatchet_resource_id NOT NULL,
    name                 hatchet_resource_id NOT NULL,  -- user-visible cron name
    cron                 text                NOT NULL,
    enabled              boolean             NOT NULL DEFAULT true,
    method               v2_trigger_method   NOT NULL DEFAULT 'DEFAULT',
    priority             integer             NOT NULL DEFAULT 1 CHECK (priority BETWEEN 1 AND 3),
    input                jsonb,
    additional_metadata  jsonb,
    -- next_trigger_at is the guard of a trigger (UPDATE ... WHERE next_trigger_at = the occurrence being
    -- triggered: zero rows refuses the batch, so a takeover cannot trigger an occurrence twice) and the
    -- dashboard's "next run"; not a scan key: no index covers it, so the per-trigger update stays HOT
    next_trigger_at      timestamptz         NOT NULL,
    last_triggered_at    timestamptz,
    created_at           timestamptz         NOT NULL DEFAULT now(),
    deleted_at           timestamptz,
    CONSTRAINT v2_cron_trigger_pkey PRIMARY KEY (id),
    CONSTRAINT v2_cron_trigger_topic_uuid7_check CHECK (v2_is_uuid7(topic_id))
) WITH (
    -- room for the per-trigger update of next_trigger_at / last_triggered_at to stay HOT
    fillfactor = 80
);

-- also the snapshot loader's read of a namespace's crons (leading columns tenant_id, namespace)
CREATE UNIQUE INDEX v2_cron_trigger_name_idx ON v2_cron_trigger (tenant_id, namespace, task_name, name) WHERE deleted_at IS NULL;

CREATE TABLE v2_scheduled_trigger (
    tenant_id            uuid                NOT NULL,
    namespace            hatchet_resource_id NOT NULL,
    -- log pointer: this row is the projection of topic_id's topic (SCHEDULE_PUT, SCHEDULE_TRIGGERED, ...)
    last_event_id        bigint              NOT NULL,
    chunk_ranges         int8multirange      NOT NULL,
    -- UUIDv4: copied from v1 at cutover, the public handle
    id                   uuid                NOT NULL,
    -- the schedule's topic in the log, a UUIDv7 like every topic, minted by the writer that creates the row
    topic_id             uuid                NOT NULL DEFAULT v2_uuid7(),
    task_name            hatchet_resource_id NOT NULL,
    trigger_at           timestamptz         NOT NULL,
    method               v2_trigger_method   NOT NULL DEFAULT 'DEFAULT',
    priority             integer             NOT NULL DEFAULT 1 CHECK (priority BETWEEN 1 AND 3),
    input                jsonb,
    additional_metadata  jsonb,
    parent_task_id       uuid,
    child_index          integer,
    child_key            hatchet_key,
    created_at           timestamptz         NOT NULL DEFAULT now(),
    CONSTRAINT v2_scheduled_trigger_pkey PRIMARY KEY (id),
    CONSTRAINT v2_scheduled_trigger_topic_uuid7_check CHECK (v2_is_uuid7(topic_id))
);

-- the snapshot loader's read of a namespace's pending schedules
CREATE INDEX v2_scheduled_trigger_tenant_namespace_idx ON v2_scheduled_trigger (tenant_id, namespace, id);

-- Declarative event filters, keyed by task name so they survive re-registration.
CREATE TABLE v2_event_filter (
    tenant_id       uuid                NOT NULL,
    namespace       hatchet_resource_id NOT NULL,
    -- log pointer: this row is the projection of topic_id's topic (FILTER_PUT, FILTER_DELETED)
    last_event_id   bigint              NOT NULL,
    chunk_ranges    int8multirange      NOT NULL,
    id              uuid                NOT NULL,  -- UUIDv4: copied from v1 at cutover, the public handle
    -- the filter's topic in the log, a UUIDv7 like every topic, minted by the writer that creates the row
    topic_id        uuid                NOT NULL DEFAULT v2_uuid7(),
    task_name       hatchet_resource_id NOT NULL,
    scope           text                NOT NULL,
    expression      text                NOT NULL,
    payload         jsonb               NOT NULL DEFAULT '{}'::jsonb,
    payload_hash    text                GENERATED ALWAYS AS (md5(payload::text)) STORED,
    is_declarative  boolean             NOT NULL DEFAULT false,
    created_at      timestamptz         NOT NULL DEFAULT now(),
    updated_at      timestamptz         NOT NULL DEFAULT now(),
    CONSTRAINT v2_event_filter_pkey PRIMARY KEY (id),
    CONSTRAINT v2_event_filter_topic_uuid7_check CHECK (v2_is_uuid7(topic_id))
);

-- expression is a CEL expression with no bound, the one column in the file that could carry an
-- index entry past the btree limit (2704 bytes), so the uniqueness is on its hash
CREATE UNIQUE INDEX v2_event_filter_unique_idx ON v2_event_filter (tenant_id, namespace, task_name, scope, md5(expression), payload_hash);
-- the match path: filters for (task, scope) when an event with that scope arrives
CREATE INDEX v2_event_filter_scope_idx ON v2_event_filter (tenant_id, namespace, task_name, scope);

-- Rate limit windows. The definition (limit_value, window_size, paused_until) is the projection of
-- RATE_LIMIT_* events on the key's topic (topic_id below). Admissions are not events of their own: a
-- TASK_ASSIGNED carries, per rate-limit key of the task, the units and the window it was admitted
-- into, and the assignment batch projects it here (value, window_start, last_event_id), so value is
-- a checkpoint of the admission events up to last_event_id, not a hot counter: a rebuild loads the
-- row and adds the units of every TASK_ASSIGNED after the pointer whose window is the current one.
-- Scoped to the namespace for the same reason as v2_concurrency_strategy.
CREATE TABLE v2_rate_limit (
    tenant_id      uuid                NOT NULL,
    namespace      hatchet_resource_id NOT NULL,
    last_event_id  bigint              NOT NULL,
    chunk_ranges   int8multirange      NOT NULL,
    key            hatchet_key         NOT NULL,
    -- the topic RATE_LIMIT_* events are on, a UUIDv7 minted by the writer that creates the row (the
    -- same batch appends the first event on it); this row is the mapping from the key to the topic
    topic_id       uuid                NOT NULL,
    limit_value    integer             NOT NULL,
    value          integer             NOT NULL,
    window_size    interval            NOT NULL,
    -- the start of the window value counts; an admission into a later window resets value
    window_start   timestamptz         NOT NULL DEFAULT now(),
    paused_until   timestamptz,
    CONSTRAINT v2_rate_limit_pkey PRIMARY KEY (tenant_id, namespace, key),
    CONSTRAINT v2_rate_limit_topic_uuid7_check CHECK (v2_is_uuid7(topic_id))
) WITH (fillfactor = 70);

-- Idempotency keys for task creation. Claimed in the TASK_CREATED transaction; expired rows are
-- deleted through the expires_at index.
CREATE TABLE v2_idempotency_key (
    tenant_id           uuid                NOT NULL,
    namespace           hatchet_resource_id NOT NULL,
    -- log pointer: the TASK_CREATED event (on the claiming task's topic) that claimed the key; a
    -- replay of that event is a no-op here
    last_event_id       bigint              NOT NULL,
    chunk_ranges        int8multirange      NOT NULL,
    key                 hatchet_key         NOT NULL,
    expires_at          timestamptz         NOT NULL,
    claimed_by_task_id  uuid,
    created_at          timestamptz         NOT NULL DEFAULT now(),
    CONSTRAINT v2_idempotency_key_pkey PRIMARY KEY (tenant_id, namespace, key)
);

-- eviction runs per owned namespace (the partition's roller sweeps the pairs placed on it), so the
-- index is keyed like the primary key
CREATE INDEX v2_idempotency_key_expires_at_idx ON v2_idempotency_key (tenant_id, namespace, expires_at);

-- -----------------------------------------------------------------------------------------------------
-- 8. Tenants, users and auth
-- -----------------------------------------------------------------------------------------------------

CREATE TYPE v2_tenant_member_role AS ENUM (
    'OWNER',
    'ADMIN',
    'MEMBER',
    'VIEWER'
);

CREATE TYPE v2_invite_link_status AS ENUM (
    'PENDING',
    'ACCEPTED',
    'REJECTED'
);

-- Having a row here is what opts a tenant into v2.
CREATE TABLE v2_tenant (
    id                   uuid                NOT NULL,
    created_at           timestamptz         NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at           timestamptz         NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_at           timestamptz,
    name                 text                NOT NULL,
    slug                 hatchet_resource_id NOT NULL,
    analytics_opt_out    boolean             NOT NULL DEFAULT false,
    alert_member_emails  boolean             NOT NULL DEFAULT true,

    CONSTRAINT v2_tenant_pkey PRIMARY KEY (id)
);

CREATE TABLE v2_user (
    id              uuid        NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at      timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_at      timestamptz,
    email           text        NOT NULL,
    email_verified  boolean     NOT NULL DEFAULT false,
    name            text,

    CONSTRAINT v2_user_pkey PRIMARY KEY (id)
);

CREATE TABLE v2_user_oauth (
    id                uuid        NOT NULL,
    created_at        timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at        timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    user_id           uuid        NOT NULL,
    provider          text        NOT NULL,
    provider_user_id  text        NOT NULL,
    expires_at        timestamptz,
    access_token      bytea       NOT NULL,
    refresh_token     bytea,

    CONSTRAINT v2_user_oauth_pkey PRIMARY KEY (id),
    CONSTRAINT v2_user_oauth_user_id_fkey FOREIGN KEY (user_id) REFERENCES v2_user (id) ON DELETE CASCADE ON UPDATE CASCADE
);

CREATE TABLE v2_user_password (
    user_id  uuid NOT NULL,
    hash     text NOT NULL,

    CONSTRAINT v2_user_password_pkey PRIMARY KEY (user_id),
    CONSTRAINT v2_user_password_user_id_fkey FOREIGN KEY (user_id) REFERENCES v2_user (id) ON DELETE CASCADE ON UPDATE CASCADE
);

CREATE TABLE v2_user_session (
    id          uuid        NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at  timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    user_id     uuid,
    data        jsonb,
    expires_at  timestamptz NOT NULL,

    CONSTRAINT v2_user_session_pkey PRIMARY KEY (id),
    CONSTRAINT v2_user_session_user_id_fkey FOREIGN KEY (user_id) REFERENCES v2_user (id) ON DELETE CASCADE ON UPDATE CASCADE
);

CREATE TABLE v2_tenant_member (
    id                 uuid                  NOT NULL,
    created_at         timestamptz           NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at         timestamptz           NOT NULL DEFAULT CURRENT_TIMESTAMP,
    tenant_id          uuid                  NOT NULL,
    user_id            uuid                  NOT NULL,
    role               v2_tenant_member_role NOT NULL,
    can_view_payloads  boolean               NOT NULL DEFAULT true,

    CONSTRAINT v2_tenant_member_pkey PRIMARY KEY (id),
    CONSTRAINT v2_tenant_member_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES v2_tenant (id) ON DELETE CASCADE ON UPDATE CASCADE,
    CONSTRAINT v2_tenant_member_user_id_fkey FOREIGN KEY (user_id) REFERENCES v2_user (id) ON DELETE CASCADE ON UPDATE CASCADE
);

CREATE TABLE v2_tenant_invite_link (
    id                 uuid                  NOT NULL,
    created_at         timestamptz           NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at         timestamptz           NOT NULL DEFAULT CURRENT_TIMESTAMP,
    tenant_id          uuid                  NOT NULL,
    inviter_email      text                  NOT NULL,
    invitee_email      text                  NOT NULL,
    expires            timestamptz           NOT NULL,
    status             v2_invite_link_status NOT NULL DEFAULT 'PENDING',
    role               v2_tenant_member_role NOT NULL DEFAULT 'OWNER',
    can_view_payloads  boolean               NOT NULL DEFAULT true,

    CONSTRAINT v2_tenant_invite_link_pkey PRIMARY KEY (id),
    CONSTRAINT v2_tenant_invite_link_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES v2_tenant (id) ON DELETE CASCADE ON UPDATE CASCADE
);

CREATE TABLE v2_api_token (
    id             uuid        NOT NULL,
    created_at     timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at     timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    expires_at     timestamptz,
    revoked        boolean     NOT NULL DEFAULT false,
    name           text,
    tenant_id      uuid,
    next_alert_at  timestamptz,
    internal       boolean     NOT NULL DEFAULT false,
    read_only      boolean     NOT NULL DEFAULT false,

    CONSTRAINT v2_api_token_pkey PRIMARY KEY (id),
    CONSTRAINT v2_api_token_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES v2_tenant (id) ON DELETE CASCADE ON UPDATE CASCADE
);

CREATE TABLE v2_security_check_ident (
    id  uuid NOT NULL,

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

CREATE TYPE v2_tenant_resource_limit_alert_type AS ENUM (
    'ALARM',
    'EXHAUSTED'
);

CREATE TYPE v2_incoming_webhook_auth_type AS ENUM (
    'BASIC',
    'API_KEY',
    'HMAC'
);

CREATE TYPE v2_incoming_webhook_hmac_algorithm AS ENUM (
    'SHA1',
    'SHA256',
    'SHA512',
    'MD5'
);

CREATE TYPE v2_incoming_webhook_hmac_encoding AS ENUM (
    'HEX',
    'BASE64',
    'BASE64URL'
);

-- Can add more sources in the future.
CREATE TYPE v2_incoming_webhook_source_name AS ENUM (
    'GENERIC',
    'GITHUB',
    'STRIPE',
    'SLACK',
    'LINEAR',
    'SVIX'
);

CREATE TABLE v2_tenant_alerting_settings (
    id                                   uuid        NOT NULL,
    created_at                           timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at                           timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_at                           timestamptz,
    tenant_id                            uuid        NOT NULL,
    max_frequency                        text        NOT NULL DEFAULT '1h',
    last_alerted_at                      timestamptz,
    enable_expiring_token_alerts         boolean     NOT NULL DEFAULT true,
    enable_workflow_run_failure_alerts   boolean     NOT NULL DEFAULT false,
    enable_tenant_resource_limit_alerts  boolean     NOT NULL DEFAULT true,

    CONSTRAINT v2_tenant_alerting_settings_pkey PRIMARY KEY (id),
    CONSTRAINT v2_tenant_alerting_settings_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES v2_tenant (id) ON DELETE CASCADE ON UPDATE CASCADE
);

CREATE TABLE v2_tenant_alert_email_group (
    id          uuid        NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at  timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_at  timestamptz,
    tenant_id   uuid        NOT NULL,
    emails      text        NOT NULL,

    CONSTRAINT v2_tenant_alert_email_group_pkey PRIMARY KEY (id),
    CONSTRAINT v2_tenant_alert_email_group_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES v2_tenant (id) ON DELETE CASCADE ON UPDATE CASCADE
);

CREATE TABLE v2_tenant_resource_limit (
    id                  uuid              NOT NULL,
    created_at          timestamptz       NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at          timestamptz       NOT NULL DEFAULT CURRENT_TIMESTAMP,
    resource            v2_limit_resource NOT NULL,
    tenant_id           uuid              NOT NULL,
    limit_value         integer           NOT NULL,
    alarm_value         integer,
    value               integer           NOT NULL DEFAULT 0,
    refill_window       text,
    last_refill         timestamptz       NOT NULL DEFAULT CURRENT_TIMESTAMP,
    custom_value_meter  boolean           NOT NULL DEFAULT false,

    CONSTRAINT v2_tenant_resource_limit_pkey PRIMARY KEY (id),
    CONSTRAINT v2_tenant_resource_limit_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES v2_tenant (id) ON DELETE CASCADE ON UPDATE CASCADE
);

CREATE TABLE v2_tenant_resource_limit_alert (
    id                 uuid                                NOT NULL,
    created_at         timestamptz                         NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at         timestamptz                         NOT NULL DEFAULT CURRENT_TIMESTAMP,
    resource_limit_id  uuid                                NOT NULL,
    tenant_id          uuid                                NOT NULL,
    resource           v2_limit_resource                   NOT NULL,
    alert_type         v2_tenant_resource_limit_alert_type NOT NULL,
    value              integer                             NOT NULL,
    limit_value        integer                             NOT NULL,

    CONSTRAINT v2_tenant_resource_limit_alert_pkey PRIMARY KEY (id),
    CONSTRAINT v2_tenant_resource_limit_alert_resource_limit_id_fkey FOREIGN KEY (resource_limit_id) REFERENCES v2_tenant_resource_limit (id) ON DELETE CASCADE ON UPDATE CASCADE,
    CONSTRAINT v2_tenant_resource_limit_alert_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES v2_tenant (id) ON DELETE CASCADE ON UPDATE CASCADE
);

CREATE TABLE v2_slack_app_webhook (
    id            uuid        NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at    timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_at    timestamptz,
    tenant_id     uuid        NOT NULL,
    team_id       text        NOT NULL,
    team_name     text        NOT NULL,
    channel_id    text        NOT NULL,
    channel_name  text        NOT NULL,
    webhook_url   bytea       NOT NULL,

    CONSTRAINT v2_slack_app_webhook_pkey PRIMARY KEY (id),
    CONSTRAINT v2_slack_app_webhook_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES v2_tenant (id) ON DELETE CASCADE ON UPDATE CASCADE
);

CREATE TABLE v2_sns_integration (
    id          uuid        NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at  timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    tenant_id   uuid        NOT NULL,
    topic_arn   text        NOT NULL,

    CONSTRAINT v2_sns_integration_pkey PRIMARY KEY (id),
    CONSTRAINT v2_sns_integration_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES v2_tenant (id) ON DELETE CASCADE ON UPDATE CASCADE
);

-- names are unique per (tenant, namespace)
CREATE TABLE v2_incoming_webhook (
    tenant_id                           uuid                                  NOT NULL,
    namespace                           hatchet_resource_id                   NOT NULL,

    -- names are unique within a tenant namespace
    name                                hatchet_resource_id                   NOT NULL,

    source_name                         v2_incoming_webhook_source_name       NOT NULL,

    -- CEL expression that creates an event key
    -- from the payload of the webhook
    event_key_expression                text                                  NOT NULL,
    scope_expression                    text,
    static_payload                      jsonb,
    return_event_as_response_payload    boolean                               NOT NULL DEFAULT true,

    auth_method                         v2_incoming_webhook_auth_type         NOT NULL,

    auth__basic__username               text,
    auth__basic__password               bytea,

    auth__api_key__header_name          text,
    auth__api_key__key                  bytea,

    auth__hmac__algorithm               v2_incoming_webhook_hmac_algorithm,
    auth__hmac__encoding                v2_incoming_webhook_hmac_encoding,
    auth__hmac__signature_header_name   text,
    auth__hmac__webhook_signing_secret  bytea,

    created_at                          timestamptz                           NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at                          timestamptz                           NOT NULL DEFAULT CURRENT_TIMESTAMP,

    CONSTRAINT v2_incoming_webhook_pkey PRIMARY KEY (tenant_id, namespace, name),
    CONSTRAINT v2_incoming_webhook_auth_check CHECK (
    (
    auth_method                         = 'BASIC'
    AND                                 (
    auth__basic__username               IS                                    NOT NULL
    AND                                 auth__basic__password IS              NOT NULL
    )
    )
    OR
    (
    auth_method                         = 'API_KEY'
    AND                                 (
    auth__api_key__header_name          IS                                    NOT NULL
    AND                                 auth__api_key__key IS                 NOT NULL
    )
    )
    OR
    (
    auth_method                         = 'HMAC'
    AND                                 (
    auth__hmac__algorithm               IS                                    NOT NULL
    AND                                 auth__hmac__encoding IS               NOT NULL
    AND                                 auth__hmac__signature_header_name IS  NOT NULL
    AND                                 auth__hmac__webhook_signing_secret IS NOT NULL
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

-- v2_worker.language is NULL when the SDK is unknown
CREATE TYPE v2_worker_sdks AS ENUM (
    'GO',
    'PYTHON',
    'TYPESCRIPT',
    'RUBY'
);

-- v2_worker is an event-sourced view of a worker. heartbeat updates are HOT while is_active updates are not,
-- which allows heartbeats to be written efficiently and often but with fast filtering for the status.
CREATE TABLE v2_worker (
    tenant_id              uuid                NOT NULL,
    namespace              hatchet_resource_id NOT NULL,
    last_event_id          bigint              NOT NULL,
    chunk_ranges           int8multirange      NOT NULL,
    -- id is a UUIDv4 for migration compatibility
    id                     uuid                NOT NULL,
    topic_id               uuid                NOT NULL DEFAULT v2_uuid7(),
    created_at             timestamptz         NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at             timestamptz         NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_at             timestamptz,
    name                   hatchet_resource_id NOT NULL,
    -- the DISPATCHER process where the worker is connected on the task listener stream
    process_id             uuid,
    -- the DISPATCHER process where the worker is connected on the durable task stream
    durable_process_id     uuid,
    is_active              boolean             NOT NULL DEFAULT false,
    operator_id            uuid,
    language               v2_worker_sdks,
    language_version       text,
    os                     text,
    runtime_extra          text,
    sdk_version            text,
    -- the set of actions registered for this worker, used for speedups on the scheduler
    action_hash            bytea,
    -- count of the worker's v2_worker_action rows, read only for operator workers.
    operator_action_count  integer             NOT NULL DEFAULT 0,
    -- in-process operator workers are exempt, wire-registered ones are metered
    is_exempt_from_limits  boolean             NOT NULL DEFAULT false,
    -- a paused worker continues draining runs but is not assigned new work
    is_paused              boolean             NOT NULL DEFAULT false,

    CONSTRAINT v2_worker_pkey PRIMARY KEY (id),
    CONSTRAINT v2_worker_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES v2_tenant (id) ON DELETE CASCADE ON UPDATE CASCADE,
    CONSTRAINT v2_worker_topic_uuid7_check CHECK (v2_is_uuid7(topic_id))
) WITH (fillfactor = 80);

-- One row per (worker, action).
CREATE TABLE v2_worker_action (
    tenant_id  uuid                NOT NULL,
    namespace  hatchet_resource_id NOT NULL,
    worker_id  uuid                NOT NULL,
    action_id  hatchet_key         NOT NULL,

    CONSTRAINT v2_worker_action_pkey PRIMARY KEY (tenant_id, namespace, worker_id, action_id),
    CONSTRAINT v2_worker_action_worker_id_fkey FOREIGN KEY (worker_id) REFERENCES v2_worker (id) ON DELETE CASCADE ON UPDATE CASCADE
);

CREATE TABLE v2_worker_label (
    tenant_id   uuid                NOT NULL,
    namespace   hatchet_resource_id NOT NULL,
    id          bigint              GENERATED ALWAYS AS IDENTITY,
    created_at  timestamptz         NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at  timestamptz         NOT NULL DEFAULT CURRENT_TIMESTAMP,
    worker_id   uuid                NOT NULL,
    key         hatchet_resource_id NOT NULL,
    str_value   text,
    int_value   integer,

    CONSTRAINT v2_worker_label_pkey PRIMARY KEY (id),
    CONSTRAINT v2_worker_label_worker_id_fkey FOREIGN KEY (worker_id) REFERENCES v2_worker (id) ON DELETE CASCADE ON UPDATE CASCADE,
    CONSTRAINT v2_worker_label_value_check CHECK ((str_value IS NULL) <> (int_value IS NULL))
);

-- per-worker config for arbitrary slot types: the one source of a worker's capacity (there is no
-- max_runs on the worker row; the default slot is a row like any other). A worker may advertise 0
-- of a type it does not run (slots=0 on a durable-only worker), so the check excludes negatives only.
CREATE TABLE v2_worker_slot_config (
    tenant_id   uuid                NOT NULL,
    namespace   hatchet_resource_id NOT NULL,
    worker_id   uuid                NOT NULL,
    slot_type   hatchet_resource_id NOT NULL,
    max_units   integer             NOT NULL,
    created_at  timestamptz         NOT NULL DEFAULT now(),
    updated_at  timestamptz         NOT NULL DEFAULT now(),

    CONSTRAINT v2_worker_slot_config_pkey PRIMARY KEY (tenant_id, namespace, worker_id, slot_type),
    CONSTRAINT v2_worker_slot_config_worker_id_fkey FOREIGN KEY (worker_id) REFERENCES v2_worker (id) ON DELETE CASCADE ON UPDATE CASCADE,
    CONSTRAINT v2_worker_slot_config_max_units_check CHECK (max_units >= 0)
);

CREATE INDEX v2_worker_tenant_id_namespace_action_hash_idx ON v2_worker (tenant_id, namespace, action_hash);

CREATE INDEX v2_worker_tenant_id_namespace_operator_id_idx ON v2_worker (tenant_id, namespace, operator_id);

CREATE INDEX v2_worker_tenant_id_namespace_operator_id_active_idx ON v2_worker (tenant_id, namespace, operator_id) WHERE is_active AND operator_id IS NOT NULL;

-- the workers a dispatcher process owns, for deactivating them when it is gone
CREATE INDEX v2_worker_process_id_idx ON v2_worker (process_id) WHERE process_id IS NOT NULL;

-- used to track down inactive workers
CREATE INDEX v2_worker_inactive_updated_at_idx ON v2_worker (updated_at) WHERE NOT is_active;

CREATE INDEX v2_worker_action_tenant_id_namespace_action_id_idx ON v2_worker_action (tenant_id, namespace, action_id);

CREATE INDEX v2_worker_action_worker_id_idx ON v2_worker_action (worker_id);

CREATE UNIQUE INDEX v2_worker_label_worker_id_key_key ON v2_worker_label (worker_id, key);

CREATE INDEX v2_worker_slot_config_worker_id_idx ON v2_worker_slot_config (worker_id);


-- -----------------------------------------------------------------------------------------------------
-- 11. Operators: contract, serverless, sandbox
-- -----------------------------------------------------------------------------------------------------

-- INTERNAL operators are managed via the hatchet engine (like the DAG operator) while EXTERNAL operators
-- are registered via the gRPC operator service contract
CREATE TYPE v2_operator_kind AS ENUM (
    'INTERNAL',
    'EXTERNAL'
);

CREATE TYPE v2_serverless_endpoint_kind AS ENUM (
    'GENERIC_HTTP',
    'CLOUDFLARE_WORKERS',
    'VERCEL'
);

CREATE TYPE v2_serverless_endpoint_event_kind AS ENUM (
    'HEALTHCHECK_FAILED',
    'UNHEALTHY',
    'HEALTHY',
    'CATALOG_REGISTERED',
    'CATALOG_REJECTED',
    'DELIVERY_FAILED'
);

CREATE TYPE v2_sandbox_provider_kind AS ENUM (
    'DAYTONA',
    'E2B',
    'ARCHIL',
    'FREESTYLE',
    'MODAL',
    'VERCEL'
);

CREATE TYPE v2_sandbox_status AS ENUM (
    'CREATING',
    'RUNNING',
    'DESTROYED',
    'FAILED'
);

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

CREATE TABLE v2_operator (
    id          uuid                NOT NULL DEFAULT gen_random_uuid(),
    tenant_id   uuid                NOT NULL,
    namespace   hatchet_resource_id NOT NULL,
    name        hatchet_resource_id NOT NULL,
    kind        v2_operator_kind    NOT NULL,
    created_at  timestamptz         NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at  timestamptz         NOT NULL DEFAULT CURRENT_TIMESTAMP,

    CONSTRAINT v2_operator_pkey PRIMARY KEY (id)
);

-- the DAG configuration used by the DAG operator to create an execution path.
CREATE TABLE v2_dag_version (
    task_version_id  uuid                NOT NULL,
    tenant_id        uuid                NOT NULL,
    namespace        hatchet_resource_id NOT NULL,
    created_at       timestamptz         NOT NULL DEFAULT now(),
    updated_at       timestamptz         NOT NULL DEFAULT now(),
    CONSTRAINT v2_dag_version_pkey PRIMARY KEY (task_version_id)
);

CREATE TABLE v2_dag_step (
    dag_task_version_id  uuid                NOT NULL,
    readable_id          hatchet_resource_id NOT NULL,
    task_version_id      uuid                NOT NULL,
    position             smallint            NOT NULL,
    parent_readable_ids  text[]              NOT NULL DEFAULT '{}',
    is_on_failure        boolean             NOT NULL DEFAULT false,
    CONSTRAINT v2_dag_step_pkey PRIMARY KEY (dag_task_version_id, readable_id),
    CONSTRAINT v2_dag_step_on_failure_check CHECK (NOT is_on_failure OR parent_readable_ids = '{}')
);

-- at most one on-failure step per DAG version
CREATE UNIQUE INDEX v2_dag_step_on_failure_idx ON v2_dag_step (dag_task_version_id) WHERE is_on_failure;
CREATE INDEX v2_dag_step_task_version_idx ON v2_dag_step (task_version_id);

-- Namespace-scoped serverless endpoints, containing configuration given by the user.
CREATE TABLE v2_serverless_endpoint (
    id                       uuid                        NOT NULL DEFAULT gen_random_uuid(),
    tenant_id                uuid                        NOT NULL,
    namespace                hatchet_resource_id         NOT NULL,
    name                     hatchet_resource_id         NOT NULL,
    kind                     v2_serverless_endpoint_kind NOT NULL DEFAULT 'CLOUDFLARE_WORKERS',
    healthcheck_url          text                        NOT NULL,
    trigger_url              text                        NOT NULL,
    signing_secret_enc       text                        NOT NULL,
    request_timeout_seconds  integer                     NOT NULL DEFAULT 300,
    poll_interval_seconds    integer                     NOT NULL DEFAULT 30,
    inline_wait_budget_ms    integer                     NOT NULL DEFAULT 5000,
    labels                   jsonb                       NOT NULL DEFAULT '{}'::jsonb,
    enabled                  boolean                     NOT NULL DEFAULT true,
    -- hashtext(id::text) % endpoint_partition_count, set on insert
    endpoint_partition       integer                     NOT NULL DEFAULT 0,
    -- status, written on transitions only
    healthy                  boolean,
    status_error             text,
    status_changed_at        timestamptz,
    -- the action ids the endpoint's last accepted healthcheck declared, as registered with the
    -- engine; written by the owner on healthcheck change. Several endpoints of a tenant may
    -- declare the same action; each then serves it, like several workers would.
    registered_actions       text[]                      NOT NULL DEFAULT '{}',
    created_at               timestamptz                 NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at               timestamptz                 NOT NULL DEFAULT CURRENT_TIMESTAMP,
    -- the subset of registered_actions whose task asked for an invocation websocket
    stream_actions           text[]                      NOT NULL DEFAULT '{}',
    -- whether the endpoint's last accepted healthcheck said it accepts the durable websocket
    -- protocol; durable tasks are left out of registered_actions when it did not, and a
    -- durable assignment that still reaches the endpoint is refused before it is dialed
    durable_supported        boolean                     NOT NULL DEFAULT false,
    -- Set by the delete API together with updated_at, so the routing caches' incremental
    -- refresh sees the deletion through the version index and drops the endpoint; every other
    -- read filters deleted rows out. The operator purges the rows after a grace period.
    deleted_at               timestamptz,

    CONSTRAINT v2_serverless_endpoint_pkey PRIMARY KEY (id)
);

-- v2_serverless_endpoint_event are events used for debugging serverless operators via the API and
-- dashboard.
CREATE TABLE v2_serverless_endpoint_event (
    id           bigint                            GENERATED ALWAYS AS IDENTITY,
    tenant_id    uuid                              NOT NULL,
    endpoint_id  uuid                              NOT NULL,
    created_at   timestamptz                       NOT NULL DEFAULT CURRENT_TIMESTAMP,
    kind         v2_serverless_endpoint_event_kind NOT NULL,
    message      text                              NOT NULL,
    details      jsonb                             NOT NULL DEFAULT '{}'::jsonb,
    -- also serves an endpoint's events newest first, scanned backward
    CONSTRAINT v2_serverless_endpoint_event_pkey PRIMARY KEY (tenant_id, endpoint_id, created_at, id)
) PARTITION BY RANGE(created_at);

CREATE TABLE v2_serverless_tenant (
    tenant_id                 uuid    NOT NULL,
    -- > 1 splits a hot tenant across processes
    endpoint_partition_count  integer NOT NULL DEFAULT 1,

    CONSTRAINT v2_serverless_tenant_pkey PRIMARY KEY (tenant_id)
);

-- The owning process is a v2_process row (out of process: random per start; in-engine: the
-- dispatcher's process id).
-- Lease unit (tenant, partition). One row per unit, created by the API with the tenant's first
-- endpoint (and per partition when endpoint_partition_count grows). process_id NULL = unowned.
-- Owner liveness is resolved through v2_process (a NULL expiry defers to the owning process's
-- session), so holding a unit costs zero writes.
CREATE TABLE v2_serverless_lease (
    tenant_id           uuid        NOT NULL,
    endpoint_partition  integer     NOT NULL DEFAULT 0,
    -- liveness via v2_process
    process_id          uuid,
    claimed_at          timestamptz,
    -- maintained by the API on endpoint create/delete; fair-share weight
    endpoint_count      integer     NOT NULL DEFAULT 0,

    CONSTRAINT v2_serverless_lease_pkey PRIMARY KEY (tenant_id, endpoint_partition)
);

CREATE TABLE v2_sandbox_provider (
    id                    uuid                     NOT NULL DEFAULT gen_random_uuid(),
    tenant_id             uuid                     NOT NULL,
    name                  text                     NOT NULL,
    kind                  v2_sandbox_provider_kind NOT NULL,
    api_key_enc           text                     NOT NULL,
    config                jsonb                    NOT NULL DEFAULT '{}'::jsonb,
    default_template      text,
    max_idle_ttl_seconds  integer                  NOT NULL DEFAULT 900,
    labels                jsonb                    NOT NULL DEFAULT '{}'::jsonb,
    enabled               boolean                  NOT NULL DEFAULT true,
    provider_partition    integer                  NOT NULL DEFAULT 0,
    healthy               boolean,
    status_error          text,
    status_changed_at     timestamptz,
    created_at            timestamptz              NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at            timestamptz              NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_at            timestamptz,

    CONSTRAINT v2_sandbox_provider_pkey PRIMARY KEY (id)
);

CREATE TABLE v2_sandbox (
    id                  text              NOT NULL,
    tenant_id           uuid              NOT NULL,
    provider_id         uuid              NOT NULL,
    external_id         text,
    template            text,
    status              v2_sandbox_status NOT NULL DEFAULT 'CREATING',
    status_error        text,
    metadata            jsonb             NOT NULL DEFAULT '{}'::jsonb,
    idle_ttl_ms         bigint            NOT NULL DEFAULT 0,
    latest_snapshot_id  text,
    created_at          timestamptz       NOT NULL DEFAULT CURRENT_TIMESTAMP,
    last_used_at        timestamptz,
    deleted_at          timestamptz,

    CONSTRAINT v2_sandbox_pkey PRIMARY KEY (tenant_id, id)
);

CREATE TABLE v2_sandbox_snapshot (
    id           text        NOT NULL,
    tenant_id    uuid        NOT NULL,
    sandbox_id   text        NOT NULL,
    parent_id    text,
    external_id  text        NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,

    CONSTRAINT v2_sandbox_snapshot_pkey PRIMARY KEY (tenant_id, id)
);

CREATE TABLE v2_sandbox_turn (
    run_id            text        NOT NULL,
    tenant_id         uuid        NOT NULL,
    sandbox_id        text        NOT NULL,
    prev_snapshot_id  text,
    result            jsonb       NOT NULL,
    created_at        timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,

    CONSTRAINT v2_sandbox_turn_pkey PRIMARY KEY (tenant_id, run_id)
);

-- Partitioned by day like the other core tables.
CREATE TABLE v2_sandbox_event (
    id           bigint                GENERATED ALWAYS AS IDENTITY,
    tenant_id    uuid                  NOT NULL,
    provider_id  uuid                  NOT NULL,
    sandbox_id   text,
    created_at   timestamptz           NOT NULL DEFAULT CURRENT_TIMESTAMP,
    kind         v2_sandbox_event_kind NOT NULL,
    message      text                  NOT NULL,
    details      jsonb                 NOT NULL DEFAULT '{}'::jsonb,

    CONSTRAINT v2_sandbox_event_pkey PRIMARY KEY (tenant_id, provider_id, created_at, id)
) PARTITION BY RANGE(created_at);

CREATE TABLE v2_sandbox_tenant (
    tenant_id                 uuid    NOT NULL,
    provider_partition_count  integer NOT NULL DEFAULT 1,

    CONSTRAINT v2_sandbox_tenant_pkey PRIMARY KEY (tenant_id)
);

-- Same lease-unit shape as v2_serverless_lease, keyed by (tenant, provider partition).
-- process_id NULL = unowned,
-- owner liveness resolved through v2_process so holding a unit costs zero writes.
CREATE TABLE v2_sandbox_lease (
    tenant_id           uuid        NOT NULL,
    provider_partition  integer     NOT NULL DEFAULT 0,
    -- liveness via v2_process
    process_id          uuid,
    claimed_at          timestamptz,
    provider_count      integer     NOT NULL DEFAULT 0,

    CONSTRAINT v2_sandbox_lease_pkey PRIMARY KEY (tenant_id, provider_partition)
);

-- kind stays in the key so the namespace's INTERNAL operator (named "default") and an EXTERNAL
-- operator a user names the same do not collide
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

CREATE TABLE v2_tenant_entitlement (
    tenant_id                           uuid        NOT NULL,

    audit_logs                          boolean     NOT NULL DEFAULT false,

    prometheus_metrics                  boolean     NOT NULL DEFAULT false,

    -- Opts the tenant into AND-semantics additional_metadata filters backed by
    -- the GIN indexes on the OLAP runs/tasks tables (jsonb @> containment).
    strict_additional_metadata_filters  boolean     NOT NULL DEFAULT false,

    durable_streams                     boolean     NOT NULL DEFAULT false,

    -- Gates the serverless operator: endpoint creation over the API and the operator's lease
    -- claims both require it.
    serverless_operator                 boolean     NOT NULL DEFAULT false,

    sandbox_operator                    boolean     NOT NULL DEFAULT false,

    created_at                          timestamptz NOT NULL DEFAULT now(),
    updated_at                          timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT v2_tenant_entitlement_pkey PRIMARY KEY (tenant_id),
    CONSTRAINT v2_tenant_entitlement_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES v2_tenant (id) ON DELETE CASCADE ON UPDATE CASCADE
);

-- Per-tenant allocated resource counts. A tenant's count is its row here plus
-- its rows in v2_tenant_allocated_resource_count_delta. Only compaction writes
-- this table, so a cron, schedule, or webhook write never waits on a count row.
CREATE TABLE v2_tenant_allocated_resource_count (
    tenant_id            uuid   NOT NULL,
    cron_count           bigint NOT NULL DEFAULT 0,
    scheduled_run_count  bigint NOT NULL DEFAULT 0,
    webhook_count        bigint NOT NULL DEFAULT 0,

    CONSTRAINT v2_tenant_allocated_resource_count_pkey PRIMARY KEY (tenant_id)
);

-- Changes not yet folded into v2_tenant_allocated_resource_count. A write appends
-- its change in its own transaction. Compaction adds a batch of these onto the
-- count rows and deletes them in one statement.
CREATE TABLE v2_tenant_allocated_resource_count_delta (
    id                   bigint GENERATED ALWAYS AS IDENTITY,
    tenant_id            uuid   NOT NULL,
    cron_count           bigint NOT NULL DEFAULT 0,
    scheduled_run_count  bigint NOT NULL DEFAULT 0,
    webhook_count        bigint NOT NULL DEFAULT 0,

    CONSTRAINT v2_tenant_allocated_resource_count_delta_pkey PRIMARY KEY (id)
);

CREATE INDEX v2_tenant_allocated_resource_count_delta_tenant_id_idx ON v2_tenant_allocated_resource_count_delta (tenant_id);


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
CREATE OR REPLACE FUNCTION v2_lock_task(p_tenant_id uuid, p_task_id uuid, p_statuses v2_run_active_status[] DEFAULT NULL, p_attempt integer DEFAULT NULL) RETURNS void
    LANGUAGE plpgsql AS
$$
DECLARE
    v_status v2_run_active_status;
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
    FROM v2_durable_task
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
