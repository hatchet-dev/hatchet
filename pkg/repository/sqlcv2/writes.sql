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
    (t.retry_count + t.internal_retry_count)::integer AS attempt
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

-- name: DeleteWaitNode :batchexec
-- A satisfied wait's conditions, all of them.
DELETE FROM
    v2_wait_condition
WHERE
    task_id = @task_id::uuid
    AND durable_node_id = @node_id::bigint;

-- name: AssignTasksGuarded :batchmany
-- The scheduler's TASK_ASSIGNED for every plain assignment of a pass, guarded in SQL, in one
-- statement: the inputs are parallel arrays, one element per assignment. Each assignment holds only
-- while its task is still QUEUED on the attempt the decision was made for (and, durable, still has
-- its log); the others write nothing and are left out of the result. The write locks the rows
-- earlier in the same batch, so the guard reads them as this transaction holds them. One row per
-- assignment written, in event id order, with what the dispatch message needs of the run row and,
-- for a durable task, the invocation this assignment starts and where its log stands.
--
-- The event ids are taken from the partition's sequence up front (one per input, in input order), so
-- that every later step joins the input to a table by primary key and never one CTE to another: a
-- join of two CTEs is planned as a nested loop over materialized rows, quadratic in the pass. The
-- durable log's row is read before this statement's own update of it, which adds exactly one to
-- invocation_count and changes nothing else the message carries, so the message gets the read value
-- plus one (zero for a task that is not durable: the caller knows which are). The statements of one pass are planned once each, whatever the pass carries.
WITH input AS (
    -- a task decided twice in one pass is assigned once, on its first decision
    SELECT DISTINCT ON (u.id)
        u.id,
        u.attempt,
        u.worker_id,
        u.timeout_at,
        u.is_durable,
        u.payload,
        u.event_id
    FROM (
        SELECT
            unnest(@ids::uuid[]) AS id,
            unnest(@attempts::integer[]) AS attempt,
            unnest(@worker_ids::uuid[]) AS worker_id,
            unnest(@timeout_ats::timestamptz[]) AS timeout_at,
            unnest(@is_durables::boolean[]) AS is_durable,
            unnest(@payloads::bytea[]) AS payload,
            nextval((@event_sequence::text)::regclass) AS event_id
    ) u
    ORDER BY
        u.id, u.event_id
), guarded AS (
    SELECT
        i.id,
        i.worker_id,
        i.timeout_at,
        i.is_durable,
        i.payload,
        i.event_id,
        COALESCE(d.invocation_count + 1, 0)::integer AS invocation_count,
        COALESCE(d.latest_node_id, 0)::bigint AS latest_node_id,
        COALESCE(d.latest_satisfied_order, 0)::bigint AS latest_satisfied_order
    FROM
        input i
    JOIN
        v2_active_runs t ON t.id = i.id
    LEFT JOIN
        v2_durable_task d ON i.is_durable AND d.task_id = i.id AND d.tenant_id = @tenant_id::uuid
    WHERE
        t.tenant_id = @tenant_id::uuid
        AND t.status = 'QUEUED'
        AND t.retry_count + t.internal_retry_count = i.attempt
        AND (NOT i.is_durable OR d.task_id IS NOT NULL)
), e AS (
    INSERT INTO v2_stream_event (
        tenant_namespace_id,
        topic_id,
        id,
        kind,
        payload
    )
    SELECT
        @tenant_namespace_id::bigint,
        g.id,
        g.event_id,
        @kind::smallint,
        g.payload
    FROM
        guarded g
), invocation AS (
    UPDATE
        v2_durable_task d
    SET
        invocation_count = d.invocation_count + 1,
        last_event_id = g.event_id,
        chunk_ranges = v2_append_chunk(d.chunk_ranges, @chunk_id::bigint)
    FROM
        guarded g
    WHERE
        d.task_id = g.id
        AND g.is_durable
)
UPDATE
    v2_active_runs t
SET
    status = 'ASSIGNED',
    worker_id = g.worker_id,
    assigned_at = now(),
    timeout_at = g.timeout_at,
    last_event_id = g.event_id,
    chunk_ranges = v2_append_chunk(t.chunk_ranges, @chunk_id::bigint)
FROM
    guarded g
WHERE
    t.id = g.id
RETURNING
    g.event_id,
    now()::timestamptz AS inserted_at,
    t.id,
    t.task_version_id,
    t.root_task_id,
    t.parent_task_id,
    t.child_index,
    t.child_key,
    t.display_name,
    t.action_id,
    t.priority,
    t.additional_metadata,
    t.triggering_event_id,
    g.invocation_count,
    g.latest_node_id,
    g.latest_satisfied_order;

-- name: ReadInlineInputs :batchmany
-- The inputs of the tasks assigned in a pass that are small enough to ride in their dispatch
-- messages: each task's TASK_CREATED event, read by its key from the chunk that holds it, one
-- statement per chunk the pass's tasks were created in. A task whose input is larger is left out
-- and the dispatcher reads it from the log. The lateral read with its LIMIT keeps the plan one
-- index probe per key, whatever the planner estimates of the chunk's size.
SELECT
    k.topic_id::uuid AS topic_id,
    e.payload
FROM (
    SELECT
        unnest(@topic_ids::uuid[]) AS topic_id,
        unnest(@event_ids::bigint[]) AS event_id
) k
JOIN LATERAL (
    SELECT
        payload
    FROM
        v2_stream_event
    WHERE
        tenant_namespace_id = @tenant_namespace_id::bigint
        AND topic_id = k.topic_id
        AND id = k.event_id
    LIMIT 1
) e ON true
WHERE
    octet_length(e.payload) <= @max_inline_input::integer;
