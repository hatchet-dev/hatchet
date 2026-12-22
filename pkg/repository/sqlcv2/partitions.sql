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

-- name: AssertPartitionOwner :batchexec
-- Raises V2P01 if the process no longer owns the partition at the given generation,
-- and locks the partition row FOR SHARE for the rest of the transaction.
SELECT
    v2_assert_partition_owner(@partition_id::smallint, @process_id::uuid, @generation::bigint);
