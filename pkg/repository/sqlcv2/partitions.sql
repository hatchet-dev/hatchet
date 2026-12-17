-- name: HeartbeatProcess :exec
SELECT
    v2_heartbeat_process(@process_id::uuid, @kind::v2_process_kind, @ttl::interval);

-- name: DeleteProcess :exec
DELETE FROM
    v2_process
WHERE
    process_id = @process_id::uuid;

-- name: ClaimPartitions :many
-- Renews the scheduler's lease, claims its fair share and lists every partition it holds afterwards,
-- in one statement.
SELECT
    c.partition_id::smallint AS partition_id,
    c.generation::bigint AS generation
FROM
    v2_claim_partitions(@process_id::uuid, @ttl::interval) c;

-- name: ReleasePartitions :one
SELECT
    v2_release_partitions(@process_id::uuid);

-- name: ReleaseSomePartitions :one
-- Cooperative rebalance: an owner above its fair share hands partitions back.
SELECT
    v2_release_partitions(@process_id::uuid, @partition_ids::smallint[]);

-- name: DeleteExpiredProcesses :one
-- Garbage collection of the rows crashed processes leave behind (a graceful stop deletes its own
-- row); the partitions they still owned are released by the ON DELETE SET NULL. The cutoff is well
-- behind the lease, so a paused process that is still alive renews before it is swept.
SELECT
    v2_delete_expired_processes(@expired_before::timestamptz);

-- name: CountLiveSchedulers :one
SELECT
    count(*)
FROM
    v2_process
WHERE
    kind = 'SCHEDULER'
    AND expires_at > now();

-- name: ListPartitions :many
SELECT
    id,
    active_chunk_id,
    owner_process_id
FROM
    v2_partition
ORDER BY
    id;

-- name: ListTenantPartitions :many
SELECT
    id,
    tenant_id,
    namespace,
    partition_id,
    state
FROM
    v2_tenant_namespace;

-- name: ListNamespacesOnPartitions :many
SELECT
    id,
    tenant_id,
    namespace,
    partition_id
FROM
    v2_tenant_namespace
WHERE
    partition_id = ANY(@partition_ids::smallint[])
    AND state = 'ACTIVE'
ORDER BY
    last_active_at DESC;

-- name: ListNamespaceStarts :many
-- Where a new owner starts each namespace's cursor: the position the namespace's PRIMARY rows hold
-- (the predecessor's; a namespace with none starts a bounded distance below the partition
-- sequence's last_value, which the caller reads in the same snapshot).
SELECT
    tp.id AS tenant_namespace_id,
    max(c.applied_event_id)::bigint AS applied_event_id
FROM
    v2_namespace_consumer c
JOIN
    v2_tenant_namespace tp ON tp.tenant_id = c.tenant_id AND tp.namespace = c.namespace
WHERE
    tp.partition_id = @partition_id::smallint
    AND c.role = 'PRIMARY'
    AND c.applied_event_id IS NOT NULL
GROUP BY
    tp.id;

-- name: UpsertNamespaceConsumer :batchexec
-- The consumer's row, inserted at its first checkpoint, in the batch that writes it; its position
-- moves through CheckpointNamespace.
INSERT INTO v2_namespace_consumer (
    tenant_id,
    namespace,
    process_id,
    role
) VALUES (
    @tenant_id::uuid,
    @namespace::text,
    @process_id::uuid,
    @role::v2_consumer_role
) ON CONFLICT (tenant_id, namespace, process_id) DO NOTHING;

-- name: CheckpointNamespace :batchexec
-- The namespace's own applied position, one row per namespace. Fenced by the function: an PRIMARY row
-- is written only by the owner of the namespace's partition.
SELECT
    v2_checkpoint_namespace(@tenant_id::uuid, @namespace::text, @process_id::uuid, @event_id::bigint);

-- name: DeleteDeadNamespaceConsumers :exec
-- The rows of processes that are gone, on the partitions this process owns: a takeover has read
-- its predecessor's position by the time its owner runs this. CONSUMER rows are left to the OLAP
-- writers (DeleteDeadOLAPNamespaceConsumers): their successor may start later than this tick.
DELETE FROM
    v2_namespace_consumer c
USING
    v2_tenant_namespace tp
WHERE
    tp.tenant_id = c.tenant_id
    AND tp.namespace = c.namespace
    AND tp.partition_id = ANY(@partition_ids::smallint[])
    AND c.role <> 'CONSUMER'
    AND NOT EXISTS (
        SELECT 1
        FROM v2_process p
        WHERE
            p.process_id = c.process_id
            AND p.expires_at > now()
    );

-- name: DeleteNamespaceConsumers :exec
-- A process's own rows on the partitions it releases.
DELETE FROM
    v2_namespace_consumer c
USING
    v2_tenant_namespace tp
WHERE
    tp.tenant_id = c.tenant_id
    AND tp.namespace = c.namespace
    AND tp.partition_id = ANY(@partition_ids::smallint[])
    AND c.process_id = @process_id::uuid;

-- name: ListLiveProcessesOfKind :many
-- The live processes of one kind, in process id order: the OLAP writers divide the namespaces
-- between themselves by their position in this list.
SELECT
    process_id
FROM
    v2_process
WHERE
    kind = @kind::v2_process_kind
    AND expires_at > now()
ORDER BY
    process_id;

-- name: ListOLAPNamespaceStarts :many
-- Where an OLAP writer starts each namespace's cursor on a partition: the position the
-- namespace's CONSUMER rows hold (a predecessor's, live or dead). ListNamespaceStarts for role CONSUMER.
SELECT
    tp.id AS tenant_namespace_id,
    max(c.applied_event_id)::bigint AS applied_event_id
FROM
    v2_namespace_consumer c
JOIN
    v2_tenant_namespace tp ON tp.tenant_id = c.tenant_id AND tp.namespace = c.namespace
WHERE
    tp.partition_id = @partition_id::smallint
    AND c.role = 'CONSUMER'
    AND c.applied_event_id IS NOT NULL
GROUP BY
    tp.id;

-- name: DeleteDeadOLAPNamespaceConsumers :exec
-- The CONSUMER rows of processes that are gone, for the namespaces this writer follows: it has read
-- their positions by the time it runs this.
DELETE FROM
    v2_namespace_consumer c
USING
    v2_tenant_namespace tp
WHERE
    tp.tenant_id = c.tenant_id
    AND tp.namespace = c.namespace
    AND tp.id = ANY(@tenant_namespace_ids::bigint[])
    AND c.role = 'CONSUMER'
    AND NOT EXISTS (
        SELECT 1
        FROM v2_process p
        WHERE
            p.process_id = c.process_id
            AND p.expires_at > now()
    );

-- name: ListUnplacedTenants :many
-- v2 tenants whose default namespace has no partition yet. Placement is the scheduler's job.
SELECT
    t.id
FROM
    v2_tenant t
WHERE
    t.deleted_at IS NULL
    AND NOT EXISTS (
        SELECT 1
        FROM v2_tenant_namespace tp
        WHERE tp.tenant_id = t.id AND tp.namespace = @namespace::text
    );

-- name: AssignNamespace :one
SELECT
    v2_assign_namespace(@tenant_id::uuid, @namespace::text)::smallint AS partition_id;

-- name: ActivateNextChunk :one
SELECT
    v2_activate_next_chunk(@partition_id::smallint)::bigint AS chunk_id;

-- name: GetOpenChunk :one
SELECT
    c.id,
    c.first_event_id,
    c.opened_at
FROM
    v2_partition p
JOIN
    v2_stream_chunk c ON c.id = p.active_chunk_id
WHERE
    p.id = @partition_id::smallint;

-- name: SealChunks :many
-- Seals the partitions' closing chunks past the grace period; returns the sealed chunk ids.
SELECT
    v2_seal_chunks(@partition_ids::smallint[], @grace::interval)::bigint;

-- name: OldestClosingChunkAge :one
-- Seconds the oldest CLOSING chunk of any partition has waited for its seal; zero when there is none.
SELECT
    COALESCE(EXTRACT(EPOCH FROM now() - min(closed_at)), 0)::double precision AS seconds
FROM
    v2_stream_chunk
WHERE
    state = 'CLOSING';

-- name: CreateFinalizedPartition :one
SELECT
    create_v2_uuid7_range_partition('v2_finalized_runs', @target_date::date);

-- name: CreateOlapEventPartition :one
SELECT
    create_v2_uuid7_range_partition('v2_olap_event', @target_date::date);

-- name: AssertPartitionOwner :batchexec
-- Fencing: aborts the batch it rides in when the process no longer holds the partition under the
-- generation its claim gave it.
SELECT
    v2_assert_partition_owner(@partition_id::smallint, @process_id::uuid, @generation::bigint);

-- name: ListRetainedChunksFrom :many
-- The partition's chunks whose Postgres copy may hold an event with id above @after_id: the last
-- chunk activated at or below it, the one before it (a writer that cached the previous chunk commits
-- into it through the seal grace, so ids interleave across one roll and that chunk can hold ids above
-- the next chunk's first; chunk ids are consecutive within a partition), and every later one still in
-- Postgres. An OLAP writer starting from a checkpoint reads these, not only the open and closing
-- ones: what it missed may be sealed.
SELECT
    c.id
FROM
    v2_stream_chunk c
WHERE
    c.partition_id = @partition_id::smallint
    AND c.state IN ('OPEN', 'CLOSING', 'SEALED', 'UPLOADED')
    AND c.id + 1 >= COALESCE((
        SELECT max(o.id)
        FROM v2_stream_chunk o
        WHERE
            o.partition_id = @partition_id::smallint
            AND o.state IN ('OPEN', 'CLOSING', 'SEALED', 'UPLOADED')
            AND o.first_event_id <= @after_id::bigint
    ), 0)
ORDER BY
    c.id;

-- name: OldestRetainedEventID :one
-- The position below which the partition's log is no longer in Postgres: where a consumer with no
-- checkpoint starts, so that it projects everything still retained.
SELECT
    COALESCE(min(first_event_id), 0)::bigint AS oldest
FROM
    v2_stream_chunk
WHERE
    partition_id = @partition_id::smallint
    AND state IN ('OPEN', 'CLOSING', 'SEALED', 'UPLOADED')
    AND first_event_id IS NOT NULL;
