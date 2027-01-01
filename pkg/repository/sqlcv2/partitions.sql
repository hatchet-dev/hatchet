-- name: HeartbeatProcess :exec
SELECT
    v2_heartbeat_process(@process_id::uuid, @kind::v2_process_kind, @ttl::interval);

-- name: DeleteProcess :exec
DELETE FROM
    v2_process
WHERE
    process_id = @process_id::uuid;

-- name: ClaimPartitions :many
-- Renews the scheduler's lease, claims unowned or expired partitions up to its fair share,
-- and returns all partitions it owns afterward.
SELECT
    c.partition_id::smallint AS partition_id,
    c.generation::bigint AS generation
FROM
    v2_claim_partitions(@process_id::uuid, @ttl::interval) c;

-- name: ReleasePartitions :one
SELECT
    v2_release_partitions(@process_id::uuid);

-- name: ReleaseSomePartitions :one
SELECT
    v2_release_partitions(@process_id::uuid, @partition_ids::smallint[]);

-- name: DeleteExpiredProcesses :one
-- Deletes process rows expired for at least expired_for on the database clock
-- (the same clock v2_heartbeat_process uses). Owned partitions are released via ON DELETE SET NULL.
SELECT
    v2_delete_expired_processes(now() - @expired_for::interval);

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
    tenant_id,
    namespace,
    partition_id
FROM
    v2_tenant_namespace
WHERE
    partition_id = ANY(@partition_ids::smallint[])
    AND state = 'ACTIVE';

-- name: AssignNamespace :one
SELECT v2_assign_namespace(@tenant_id::uuid, @namespace::text)::smallint AS partition_id;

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
SELECT
    v2_seal_chunks(@partition_ids::smallint[], @grace::interval)::bigint;

-- name: OldestClosingChunkAge :one
SELECT
    COALESCE(EXTRACT(EPOCH FROM now() - min(closed_at)), 0)::double precision AS seconds
FROM
    v2_stream_chunk
WHERE
    state = 'CLOSING';

-- name: CreateFinalizedRunPartition :one
SELECT
    create_v2_range_partition('v2_finalized_runs', @target_date::date);

-- name: TryFinalizedRunPartitionLock :one
SELECT pg_try_advisory_lock(@key::bigint);

-- name: ListFinalizedRunPartitionsBefore :many
-- Lists v2_finalized_runs day tables strictly before the given date, including already-detached ones.
-- Orders pending-detach partitions first because Postgres allows only one pending detach per parent table.
SELECT
    c.relname::text AS name,
    (i.inhrelid IS NOT NULL)::boolean AS attached,
    COALESCE(i.inhdetachpending, FALSE)::boolean AS detach_pending
FROM
    pg_catalog.pg_class c
LEFT JOIN
    pg_catalog.pg_inherits i ON i.inhrelid = c.oid
WHERE
    c.relkind = 'r'
    AND pg_catalog.pg_table_is_visible(c.oid)
    AND c.relname ~ '^v2_finalized_runs_[0-9]{8}$'
    AND c.relname < 'v2_finalized_runs_' || to_char(@before::date, 'YYYYMMDD')
ORDER BY
    detach_pending DESC,
    c.relname;

-- name: AssertPartitionOwner :batchexec
-- Raises V2P01 if the process no longer owns the partition at the given generation,
-- and locks the partition row FOR SHARE for the rest of the transaction.
SELECT
    v2_assert_partition_owner(@partition_id::smallint, @process_id::uuid, @generation::bigint);
