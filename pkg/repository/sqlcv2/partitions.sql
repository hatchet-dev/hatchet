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

-- name: CountLiveSchedulers :one
SELECT
    count(*)
FROM
    v2_process
WHERE
    kind = 'SCHEDULER'
    AND expires_at > now();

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
