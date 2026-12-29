-- The first round trip of every write (pkg/repository/v2/write.go): the rows the write's ops
-- touch, locked in one fixed order (workers, active runs, finalized runs, durable logs; by id
-- within each) and read for the ops' guards. Every writer locks in this order, so two writes never
-- wait on each other in a cycle. Locking a row before the write takes event ids from the partition
-- sequence is also what gives a topic its ids in commit order.

-- name: LockWorkersForWrite :batchmany
-- topic_id is what the ops append on: every worker event names the topic, never the id.
SELECT
    id,
    topic_id,
    process_id,
    durable_process_id,
    is_active,
    is_paused,
    operator_id
FROM
    v2_worker
WHERE
    tenant_id = @tenant_id::uuid
    AND id = ANY(@ids::uuid[])
ORDER BY
    id
FOR UPDATE;

-- name: LockActiveRunsForWrite :batchmany
-- The runs named, and the DAG run of each DAG step named in dag_steps whose first step has not
-- started yet: a step's start writes its run's row (MarkDAGRunStepStarted). The ids are resolved
-- first so that each row is found by its primary key, not by a scan of the tenant's runs.
WITH keys AS (
    SELECT
        unnest(@ids::uuid[]) AS id,
        true AS named
    UNION ALL
    SELECT
        s.parent_task_id,
        false
    FROM
        v2_active_runs s
    WHERE
        s.id = ANY(@dag_steps::uuid[])
        AND EXISTS (SELECT 1 FROM v2_dag_step ds WHERE ds.task_version_id = s.task_version_id)
), k AS (
    SELECT
        id,
        bool_or(named) AS named
    FROM
        keys
    GROUP BY
        id
)
SELECT
    t.id,
    t.status,
    (t.retry_count + t.internal_retry_count)::integer AS attempt,
    (t.idempotency_key IS NOT NULL)::boolean AS has_idempotency_key
FROM
    v2_active_runs t
JOIN
    k ON k.id = t.id
WHERE
    t.tenant_id = @tenant_id::uuid
    AND (k.named OR t.first_step_started_at IS NULL)
ORDER BY
    t.id
FOR UPDATE OF t;

-- name: LockFinalizedRunsForWrite :batchmany
SELECT
    id
FROM
    v2_finalized_runs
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
    latest_node_id,
    latest_satisfied_order
FROM
    v2_durable_task
WHERE
    tenant_id = @tenant_id::uuid
    AND task_id = ANY(@task_ids::uuid[])
ORDER BY
    task_id
FOR UPDATE;

-- name: ListWaitNodesForWrite :batchmany
-- The waits among (task_ids[i], node_ids[i]) that still have conditions. Their task's durable log
-- row, locked just before, is what every writer of a task's waits locks first.
SELECT DISTINCT
    w.task_id,
    w.durable_node_id
FROM
    v2_wait_condition w
WHERE
    (w.task_id, w.durable_node_id) IN (
        SELECT
            unnest(@task_ids::uuid[]),
            unnest(@node_ids::bigint[])
    );

-- name: UpdateActiveTaskAssigned :batchexec
-- Projection of TASK_ASSIGNED.
UPDATE
    v2_active_runs
SET
    status = 'ASSIGNED',
    worker_id = @worker_id::uuid,
    assigned_at = now(),
    timeout_at = sqlc.narg('timeout_at')::timestamptz,
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    id = @id::uuid;

-- name: UpdateDurableTaskInvocationStarted :batchexec
-- Projection of a durable task's TASK_ASSIGNED on its log row: the assignment starts its next
-- invocation.
UPDATE
    v2_durable_task
SET
    invocation_count = invocation_count + 1,
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    task_id = @task_id::uuid;

-- name: UpdateActiveTaskRequeued :batchexec
-- Projection of the scheduler's TASK_REQUEUED: the task is queued again on its next attempt.
UPDATE
    v2_active_runs
SET
    status = 'QUEUED',
    worker_id = NULL,
    assigned_at = NULL,
    internal_retry_count = internal_retry_count + 1,
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    id = @id::uuid;

-- name: UpdateActiveTaskEvicted :batchexec
-- Projection of TASK_EVICTED: the durable task gave up its worker and slot while it waits.
UPDATE
    v2_active_runs
SET
    status = 'EVICTED',
    worker_id = NULL,
    assigned_at = NULL,
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    id = @id::uuid;

-- name: UpdateActiveTaskRestored :batchexec
-- Projection of the TASK_REQUEUED that restores an evicted task: queued on its next attempt. The
-- attempt is retry_count + internal_retry_count, so the latter moves; the scheduler does not count
-- a restore as a reassignment, though one loaded from this row after a restart does.
UPDATE
    v2_active_runs
SET
    status = 'QUEUED',
    worker_id = NULL,
    assigned_at = NULL,
    internal_retry_count = internal_retry_count + 1,
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    id = @id::uuid;

-- name: UpdateActiveTaskPointer :batchexec
-- Projection of an event that changes nothing on the row but its pointer (TASK_ASSIGNMENT_LOST).
UPDATE
    v2_active_runs
SET
    last_event_id = currval((@event_sequence::text)::regclass),
    chunk_ranges = v2_append_chunk(chunk_ranges, @chunk_id::bigint)
WHERE
    id = @id::uuid;

-- name: MarkWaitConditionMatched :batchexec
-- Projection of WAIT_CONDITION_MATCHED: the user event that satisfied a condition of a wait still
-- open, recorded on the condition so a scheduler loading the rows has the or-group satisfied. A
-- group satisfied already keeps its first match.
UPDATE
    v2_wait_condition
SET
    matched_chunk_id = @matched_chunk_id::bigint,
    matched_topic_id = @matched_topic_id::uuid,
    matched_event_id = @matched_event_id::bigint
WHERE
    task_id = @task_id::uuid
    AND id = (
        SELECT
            min(c.id)
        FROM
            v2_wait_condition c
        WHERE
            c.task_id = @task_id::uuid
            AND c.durable_node_id = @node_id::bigint
            AND c.or_group_id = @or_group_id::uuid
            AND c.kind = 'USER_EVENT'
            AND c.action = @action::v2_wait_action
            AND c.readable_data_key = @readable_data_key::text
            AND c.event_key = @event_key::text
    )
    AND NOT EXISTS (
        SELECT
            1
        FROM
            v2_wait_condition g
        WHERE
            g.task_id = @task_id::uuid
            AND g.durable_node_id = @node_id::bigint
            AND g.or_group_id = @or_group_id::uuid
            AND g.matched_event_id IS NOT NULL
    );

-- name: DeleteWaitNode :batchexec
-- A satisfied wait's conditions, all of them.
DELETE FROM
    v2_wait_condition
WHERE
    task_id = @task_id::uuid
    AND durable_node_id = @node_id::bigint;
