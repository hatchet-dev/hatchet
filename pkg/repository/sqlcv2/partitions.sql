-- name: HeartbeatProcess :exec
SELECT
    v2_heartbeat_process(@process_id::uuid, @kind::v2_process_kind, @ttl::interval);

-- name: DeleteProcess :exec
DELETE FROM
    v2_process
WHERE
    process_id = @process_id::uuid;

-- name: ClaimPartitions :many
-- Renews the scheduler's lease and claims its fair share, in one transaction.
SELECT
    v2_claim_partitions(@process_id::uuid, @ttl::interval)::smallint AS partition_id;

-- name: ReleasePartitions :one
SELECT
    v2_release_partitions(@process_id::uuid);

-- name: ReleaseSomePartitions :one
-- Cooperative rebalance: an owner above its fair share hands partitions back.
SELECT
    v2_release_partitions(@process_id::uuid, @partition_ids::smallint[]);

-- name: CountLiveSchedulers :one
SELECT
    count(*)
FROM
    v2_process
WHERE
    kind = 'SCHEDULER'
    AND expires_at > now();

-- name: ListOwnedPartitions :many
SELECT
    id,
    active_chunk_id,
    generation
FROM
    v2_partition
WHERE
    owner_process_id = @process_id::uuid
ORDER BY
    id;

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

-- name: ListChunksToSeal :many
-- Closing chunks past the grace period.
SELECT
    id
FROM
    v2_stream_chunk
WHERE
    partition_id = ANY(@partition_ids::smallint[])
    AND state = 'CLOSING'
    AND closed_at <= now() - @grace::interval
ORDER BY
    id;

-- name: SealChunk :one
SELECT
    v2_seal_chunk(@chunk_id::bigint, @grace::interval)::boolean;

-- name: CreateFinalizedPartition :one
SELECT
    create_v2_uuid7_range_partition('v2_finalized_runs', @target_date::date);

-- name: AssertPartitionOwner :batchexec
-- Fencing: aborts the batch it rides in when the process no longer holds the partition under the
-- generation its claim gave it.
SELECT
    v2_assert_partition_owner(@partition_id::smallint, @process_id::uuid, @generation::bigint);

-- name: ListLiveProcesses :many
-- The gRPC processes that can still deliver to their workers.
SELECT
    process_id
FROM
    v2_process
WHERE
    kind = 'DISPATCHER'
    AND expires_at > now();
