-- name: HeartbeatProcess :exec
SELECT
    v2_heartbeat_process(@process_id::uuid, @kind::v2_process_kind, @ttl::interval);

-- name: DeleteProcess :exec
DELETE FROM
    v2_process
WHERE
    process_id = @process_id::uuid;

-- name: DeleteExpiredProcesses :one
-- Garbage collection of the rows crashed processes leave behind (a graceful stop deletes its own
-- row); the partitions they still owned are released by the ON DELETE SET NULL. The cutoff is well
-- behind the lease, so a paused process that is still alive renews before it is swept. It is taken
-- from the database clock, the clock v2_heartbeat_process writes the leases with.
SELECT
    v2_delete_expired_processes(now() - @expired_for::interval);
