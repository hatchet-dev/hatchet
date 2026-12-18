-- The scheduler's cursor reads of its namespaces' event logs (event-sourced scheduler design 3.3 and
-- 4.4, rev 6, as validated by the tail POC: hack/v2tail/cmd/nskey, the per-namespace reader batched
-- per partition). Like log.sql, the reads here are written against the v2_stream_event TEMPLATE
-- table and rewritten to a chunk's table by a chunk-bound DBTX; every read names its namespace, goes
-- through v2_stream_event_tenant_namespace_idx (tenant_namespace_id, id), and projects the header only (the framing
-- length, then that many bytes), never the body. There is no partition-wide read of the log. The two
-- bounds of a poll (pg_current_snapshot() before the reads, pg_current_xact_id() after them) take no
-- parameter and are queued by the repository as plain statements of the same batch.

-- name: ReadNewNamespaceEvents :batchmany
-- The namespace's rows above its read position, one page at most: the read that moves readPos.
SELECT
    id,
    tenant_namespace_id,
    topic_id,
    kind,
    inserted_at,
    substring(payload FROM 5 FOR (get_byte(payload, 0) << 24) | (get_byte(payload, 1) << 16) | (get_byte(payload, 2) << 8) | get_byte(payload, 3))::bytea AS header
FROM
    v2_stream_event
WHERE
    tenant_namespace_id = @tenant_namespace_id::bigint
    AND id > @after_id::bigint
ORDER BY
    id
LIMIT @page::integer;

-- name: ReadNamespaceEventRange :batchmany
-- The ids of the namespace's rows in (after_id, through_id]: the re-read of the window between the
-- applied and the read position, where a late committer's rows land. One range, never a list of
-- ids. Ids only: nearly every row of the window was delivered by its wake-up already, so the reader
-- compares the ids with what it has seen and fetches the few it has not (ReadNamespaceEventsByID);
-- reading the window in full rows cost twice the stream in rows under load.
SELECT
    id
FROM
    v2_stream_event
WHERE
    tenant_namespace_id = @tenant_namespace_id::bigint
    AND id > @after_id::bigint
    AND id <= @through_id::bigint
ORDER BY
    id;

-- name: ReadNamespaceEventsByID :batchmany
-- The namespace's rows with the given ids, in id order: the rows of the window the re-read found
-- that no wake-up delivered.
SELECT
    id,
    tenant_namespace_id,
    topic_id,
    kind,
    inserted_at,
    substring(payload FROM 5 FOR (get_byte(payload, 0) << 24) | (get_byte(payload, 1) << 16) | (get_byte(payload, 2) << 8) | get_byte(payload, 3))::bytea AS header
FROM
    v2_stream_event
WHERE
    tenant_namespace_id = @tenant_namespace_id::bigint
    AND id = ANY(@ids::bigint[])
ORDER BY
    id;

-- name: ListTailChunks :batchmany
-- The chunks a poll's reads cover: the partition's open chunk and the closing ones, whose ids
-- interleave for the sealing grace. Read last in a poll, for the next poll's reads.
SELECT
    id
FROM
    v2_stream_chunk
WHERE
    partition_id = @partition_id::smallint
    AND state IN ('OPEN', 'CLOSING')
ORDER BY
    id;
