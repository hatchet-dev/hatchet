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
-- behind the lease, so a paused process that is still alive renews before it is swept. It is taken
-- from the database clock, the clock v2_heartbeat_process writes the leases with.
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

-- name: AssertPartitionOwner :batchexec
-- Fencing: aborts the batch it rides in when the process no longer holds the partition under the
-- generation its claim gave it.
SELECT
    v2_assert_partition_owner(@partition_id::smallint, @process_id::uuid, @generation::bigint);
