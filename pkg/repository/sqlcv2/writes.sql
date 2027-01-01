-- The first round trip of every write (pkg/repository/v2/write.go): the rows the write's ops
-- touch, locked in one fixed order (workers, active runs, durable logs; by id within each) and
-- read for the ops' guards. Every writer locks in this order, so two writes never wait on each
-- other in a cycle. Locking a row before the write takes event ids from the partition sequence is
-- also what gives a topic its ids in commit order.

-- name: LockWorkersForWrite :batchmany
-- topic_id is what the ops append on: every worker event names the topic, never the id.
SELECT
    id,
    topic_id,
    process_id,
    durable_process_id,
    is_active
FROM
    v2_worker
WHERE
    tenant_id = @tenant_id::uuid
    AND id = ANY(@ids::uuid[])
ORDER BY
    id
FOR UPDATE;

-- name: LockActiveRunsForWrite :batchmany
SELECT
    id,
    status,
    (retry_count + internal_retry_count)::integer AS attempt,
    (idempotency_key IS NOT NULL)::boolean AS has_idempotency_key
FROM
    v2_active_runs
WHERE
    tenant_id = @tenant_id::uuid
    AND id = ANY(@ids::uuid[])
ORDER BY
    id
FOR UPDATE;

-- name: LockDurableLogsForWrite :batchmany
SELECT
    task_id,
    invocation_count,
    latest_node_id
FROM
    v2_durable_task
WHERE
    tenant_id = @tenant_id::uuid
    AND task_id = ANY(@task_ids::uuid[])
ORDER BY
    task_id
FOR UPDATE;
