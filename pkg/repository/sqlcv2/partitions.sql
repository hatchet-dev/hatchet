-- name: HeartbeatProcess :exec
SELECT
    v2_heartbeat_process(@process_id::uuid, @kind::v2_process_kind, @ttl::interval);

-- name: DeleteProcess :exec
DELETE FROM
    v2_process
WHERE
    process_id = @process_id::uuid;

-- name: DeleteExpiredProcesses :one
-- Deletes process rows expired for at least expired_for on the database clock
-- (the same clock v2_heartbeat_process uses). Owned partitions are released via ON DELETE SET NULL.
SELECT
    v2_delete_expired_processes(now() - @expired_for::interval);
