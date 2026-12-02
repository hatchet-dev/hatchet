-- name: GetAndLockLogFilesWithBranchPoints :many
WITH inputs AS (
    SELECT
        UNNEST(@durableTaskIds::BIGINT[]) AS durable_task_id,
        UNNEST(@durableTaskInsertedAts::TIMESTAMPTZ[]) AS durable_task_inserted_at,
        UNNEST(@tenantIds::UUID[]) AS tenant_id
)

SELECT
    sqlc.embed(lf),
    bp.*
FROM v1_durable_event_log_file lf
JOIN inputs i ON (lf.durable_task_id, lf.durable_task_inserted_at, lf.tenant_id) = (i.durable_task_id, i.durable_task_inserted_at, i.tenant_id)
LEFT JOIN v1_durable_event_log_branch_point bp
    ON (bp.durable_task_id, bp.durable_task_inserted_at, bp.tenant_id) = (lf.durable_task_id, lf.durable_task_inserted_at, lf.tenant_id)
    AND bp.durable_task_inserted_at >= @minDurableTaskInsertedAt::TIMESTAMPTZ
    AND bp.durable_task_inserted_at <= @maxDurableTaskInsertedAt::TIMESTAMPTZ
WHERE lf.durable_task_inserted_at >= @minDurableTaskInsertedAt::TIMESTAMPTZ
    AND lf.durable_task_inserted_at <= @maxDurableTaskInsertedAt::TIMESTAMPTZ
ORDER BY lf.durable_task_id, lf.durable_task_inserted_at
FOR UPDATE OF lf
;

-- name: IncrementLogFileInvocationCounts :many
WITH inputs AS (
    SELECT
        UNNEST(@durableTaskIds::BIGINT[]) AS durable_task_id,
        UNNEST(@durableTaskInsertedAts::TIMESTAMPTZ[]) AS durable_task_inserted_at,
        UNNEST(@tenantIds::UUID[]) AS tenant_id
)

INSERT INTO v1_durable_event_log_file (
    tenant_id,
    durable_task_id,
    durable_task_inserted_at,
    latest_invocation_count,
    latest_inserted_at,
    latest_node_id,
    latest_branch_id
)
SELECT
    tenant_id,
    durable_task_id,
    durable_task_inserted_at,
    1,
    NOW(),
    0,
    1
FROM inputs
-- note: consistent lock ordering with batched ingestion, which locks multiple log files per transaction
ORDER BY durable_task_id, durable_task_inserted_at
ON CONFLICT (durable_task_id, durable_task_inserted_at) DO UPDATE
SET
    latest_invocation_count = v1_durable_event_log_file.latest_invocation_count + 1,
    latest_node_id = 0
RETURNING v1_durable_event_log_file.*
;

-- name: UpdateLogFile :one
UPDATE v1_durable_event_log_file
SET
    -- important: need `GREATEST` here to avoid moving the `latest_node_id` backwards in the case of child spawning with
    -- a child_key set, which, if the child was cached, would not create a new log entry and thus not move the latest node forward
    latest_node_id = GREATEST(v1_durable_event_log_file.latest_node_id, COALESCE(sqlc.narg('nodeId')::BIGINT, v1_durable_event_log_file.latest_node_id)),
    latest_invocation_count = COALESCE(sqlc.narg('invocationCount')::INTEGER, v1_durable_event_log_file.latest_invocation_count),
    latest_branch_id = COALESCE(sqlc.narg('branchId')::BIGINT, v1_durable_event_log_file.latest_branch_id),
    latest_satisfied_order = COALESCE(sqlc.narg('latestSatisfiedOrder')::BIGINT, v1_durable_event_log_file.latest_satisfied_order)
WHERE durable_task_id = @durableTaskId::BIGINT
  AND durable_task_inserted_at = @durableTaskInsertedAt::TIMESTAMPTZ
RETURNING *;

-- name: UpdateLogFileLatestNodeIds :exec
WITH inputs AS (
    SELECT
        UNNEST(@durableTaskIds::BIGINT[]) AS durable_task_id,
        UNNEST(@durableTaskInsertedAts::TIMESTAMPTZ[]) AS durable_task_inserted_at,
        UNNEST(@nodeIds::BIGINT[]) AS node_id
)

UPDATE v1_durable_event_log_file lf
SET
    -- important: need `GREATEST` here to avoid moving the `latest_node_id` backwards in the case of child spawning with
    -- a child_key set, which, if the child was cached, would not create a new log entry and thus not move the latest node forward
    latest_node_id = GREATEST(lf.latest_node_id, i.node_id)
FROM inputs i
WHERE (lf.durable_task_id, lf.durable_task_inserted_at) = (i.durable_task_id, i.durable_task_inserted_at)
    AND lf.durable_task_inserted_at >= @minDurableTaskInsertedAt::TIMESTAMPTZ
    AND lf.durable_task_inserted_at <= @maxDurableTaskInsertedAt::TIMESTAMPTZ
;

-- name: CreateDurableEventLogBranchPoint :exec
INSERT INTO v1_durable_event_log_branch_point (
    tenant_id,
    durable_task_id,
    durable_task_inserted_at,
    first_node_id_in_new_branch,
    parent_branch_id,
    next_branch_id,
    replay_child_external_ids
)
VALUES (
    @tenantId::UUID,
    @durableTaskId::BIGINT,
    @durableTaskInsertedAt::TIMESTAMPTZ,
    @firstNodeIdInNewBranch::BIGINT,
    @parentBranchId::BIGINT,
    @nextBranchId::BIGINT,
    sqlc.narg('replayChildExternalIds')::UUID[]
)
RETURNING *
;

-- name: GetDurableEventLogEntry :one
SELECT *
FROM v1_durable_event_log_entry
WHERE durable_task_id = @durableTaskId::BIGINT
  AND durable_task_inserted_at = @durableTaskInsertedAt::TIMESTAMPTZ
  AND branch_id = @branchId::BIGINT
  AND node_id = @nodeId::BIGINT;


-- name: ListDurableEventLogEntriesBeforeNode :many
SELECT *
FROM v1_durable_event_log_entry
WHERE durable_task_id = @durableTaskId::BIGINT
  AND durable_task_inserted_at = @durableTaskInsertedAt::TIMESTAMPTZ
  AND tenant_id = @tenantId::UUID
  AND node_id < @nodeId::BIGINT
ORDER BY node_id ASC, branch_id ASC;

-- name: ResetSatisfiedOrdersForNewBranch :one
WITH input AS (
    SELECT
        UNNEST(@keptNodeIds::BIGINT[]) AS node_id,
        UNNEST(@keptBranchIds::BIGINT[]) AS branch_id
), renumbered AS (
    SELECT
        e.node_id,
        e.branch_id,
        -- this "compacts" the satisfied orders we're going to keep, so they're contiguous and start at 1
        -- so that when the replay occurs, we don't end up with a gap causing us to hang. for instance, if we had
        -- nodes 1, 2, and 3 with satisfied orders 3, 4, and 1, the satisfied orders would be renumbered to 2, 3, and 1
        -- (in order of the nodes) so we never would hang waiting for order 2 to appear when it never would.
        -- there's a bit more explanation of this in this PR description: https://github.com/hatchet-dev/hatchet/pull/5265
        ROW_NUMBER() OVER (ORDER BY e.satisfied_order ASC) AS satisfied_order
    FROM v1_durable_event_log_entry e
    JOIN input i ON (i.node_id, i.branch_id) = (e.node_id, e.branch_id)
    WHERE e.durable_task_id = @durableTaskId::BIGINT
      AND e.durable_task_inserted_at = @durableTaskInsertedAt::TIMESTAMPTZ
      AND e.satisfied_order IS NOT NULL
), updated AS (
    UPDATE v1_durable_event_log_entry e
    SET satisfied_order = (
        SELECT r.satisfied_order
        FROM renumbered r
        WHERE (r.node_id, r.branch_id) = (e.node_id, e.branch_id)
    )
    WHERE e.durable_task_id = @durableTaskId::BIGINT
      AND e.durable_task_inserted_at = @durableTaskInsertedAt::TIMESTAMPTZ
      AND e.satisfied_order IS NOT NULL
    RETURNING e.satisfied_order
)

SELECT COALESCE(MAX(satisfied_order), 0)::BIGINT AS latest_satisfied_order
FROM updated;

-- name: UpdateDurableEventLogEntriesSatisfied :many
WITH inputs AS (
    SELECT
        UNNEST(@durableTaskIds::BIGINT[]) AS durable_task_id,
        UNNEST(@durableTaskInsertedAts::TIMESTAMPTZ[]) AS durable_task_inserted_at,
        UNNEST(@nodeIds::BIGINT[]) AS node_id,
        UNNEST(@branchIds::BIGINT[]) AS branch_id,
        UNNEST(@childTaskIsFailures::BOOLEAN[]) AS child_task_is_failure,
        UNNEST(@childTaskErrorMessages::TEXT[]) AS child_task_error_message,
        UNNEST(@satisfiedKeys::JSONB[]) AS satisfied_keys
), satisfied_orders_to_apply AS (
    SELECT
        e.durable_task_id,
        e.durable_task_inserted_at,
        e.branch_id,
        e.node_id,
        llf.latest_satisfied_order + ROW_NUMBER() OVER (
            PARTITION BY e.durable_task_id, e.durable_task_inserted_at
            ORDER BY e.branch_id ASC, e.node_id ASC
        ) AS satisfied_order
    FROM v1_durable_event_log_entry e
    JOIN v1_durable_event_log_file llf USING (durable_task_id, durable_task_inserted_at)
    WHERE
        e.satisfied_order IS NULL
        AND e.durable_task_inserted_at >= @minDurableTaskInsertedAt::TIMESTAMPTZ
        AND e.durable_task_inserted_at <= @maxDurableTaskInsertedAt::TIMESTAMPTZ
        AND llf.durable_task_inserted_at >= @minDurableTaskInsertedAt::TIMESTAMPTZ
        AND llf.durable_task_inserted_at <= @maxDurableTaskInsertedAt::TIMESTAMPTZ
        AND (durable_task_id, durable_task_inserted_at, branch_id, node_id) IN (
            SELECT durable_task_id, durable_task_inserted_at, branch_id, node_id
            FROM inputs
        )
        -- an entry past a fork on its branch is never replayed again, so giving it a
        -- satisfied_order would leave a permanent gap for the live branch to wait on
        AND NOT EXISTS (
            SELECT 1
            FROM v1_durable_event_log_branch_point bp
            WHERE bp.durable_task_id = e.durable_task_id
              AND bp.durable_task_inserted_at = e.durable_task_inserted_at
              AND bp.durable_task_inserted_at >= @minDurableTaskInsertedAt::TIMESTAMPTZ
              AND bp.durable_task_inserted_at <= @maxDurableTaskInsertedAt::TIMESTAMPTZ
              AND bp.parent_branch_id = e.branch_id
              AND bp.first_node_id_in_new_branch <= e.node_id
        )
), updated AS (
    UPDATE v1_durable_event_log_entry e
    SET
        is_satisfied = true,
        satisfied_at = COALESCE(e.satisfied_at, NOW()),
        satisfied_order = COALESCE(e.satisfied_order, so.satisfied_order),
        child_task_is_failure = inputs.child_task_is_failure,
        child_task_error_message = CASE WHEN inputs.child_task_is_failure THEN NULLIF(inputs.child_task_error_message, '') ELSE NULL END,
        satisfied_keys = CASE
            WHEN e.kind = 'WAIT_FOR' AND inputs.satisfied_keys IS NOT NULL
                THEN ARRAY(SELECT jsonb_array_elements_text(inputs.satisfied_keys))
            ELSE e.satisfied_keys
        END
    FROM inputs
    LEFT JOIN satisfied_orders_to_apply so USING(durable_task_id, durable_task_inserted_at, branch_id, node_id)
    WHERE e.durable_task_id = inputs.durable_task_id
      AND e.durable_task_inserted_at = inputs.durable_task_inserted_at
      AND e.node_id = inputs.node_id
      AND e.branch_id = inputs.branch_id
      AND e.durable_task_inserted_at >= @minDurableTaskInsertedAt::TIMESTAMPTZ
      AND e.durable_task_inserted_at <= @maxDurableTaskInsertedAt::TIMESTAMPTZ
    RETURNING e.*
), max_satisfied_orders_to_apply AS (
    SELECT durable_task_id, durable_task_inserted_at, MAX(satisfied_order) AS satisfied_order
    FROM satisfied_orders_to_apply
    GROUP BY durable_task_id, durable_task_inserted_at
), log_file_updates AS (
    UPDATE v1_durable_event_log_file lf
    SET latest_satisfied_order = GREATEST(lf.latest_satisfied_order, so.satisfied_order)
    FROM max_satisfied_orders_to_apply so
    WHERE (lf.durable_task_id, lf.durable_task_inserted_at) = (so.durable_task_id, so.durable_task_inserted_at)
      AND lf.durable_task_inserted_at >= @minDurableTaskInsertedAt::TIMESTAMPTZ
      AND lf.durable_task_inserted_at <= @maxDurableTaskInsertedAt::TIMESTAMPTZ
)

SELECT updated.*, llf.latest_invocation_count AS invocation_count
FROM updated
JOIN v1_durable_event_log_file llf ON (llf.durable_task_id, llf.durable_task_inserted_at) = (updated.durable_task_id, updated.durable_task_inserted_at)
WHERE llf.durable_task_inserted_at >= @minDurableTaskInsertedAt::TIMESTAMPTZ
    AND llf.durable_task_inserted_at <= @maxDurableTaskInsertedAt::TIMESTAMPTZ
;

-- name: ListSatisfiedEntries :many
WITH inputs AS MATERIALIZED (
    SELECT
        UNNEST(@taskExternalIds::UUID[]) AS external_id,
        UNNEST(@nodeIds::BIGINT[]) AS node_id,
        UNNEST(@branchIds::BIGINT[]) AS branch_id
), tasks AS MATERIALIZED (
    SELECT
        i.external_id AS external_id,
        i.node_id AS node_id,
        i.branch_id AS branch_id,
        lt.task_id,
        lt.inserted_at
    FROM inputs i
    JOIN v1_lookup_table lt ON lt.external_id = i.external_id
    WHERE
        lt.tenant_id = @tenantId::UUID
        AND lt.inserted_at >= @minTaskInsertedAt::TIMESTAMPTZ
        AND lt.inserted_at <= @maxTaskInsertedAt::TIMESTAMPTZ
), satisfied_entries AS MATERIALIZED (
    SELECT
        e.*,
        t.external_id::UUID AS task_external_id
    FROM tasks t
    JOIN v1_durable_event_log_entry e
        ON e.durable_task_id = t.task_id
        AND e.durable_task_inserted_at = t.inserted_at
        AND e.branch_id = t.branch_id
        AND e.node_id = t.node_id
    WHERE
        e.is_satisfied
        AND e.durable_task_inserted_at >= @minTaskInsertedAt::TIMESTAMPTZ
        AND e.durable_task_inserted_at <= @maxTaskInsertedAt::TIMESTAMPTZ
)

SELECT
    s.*,
    lf.latest_invocation_count AS invocation_count
FROM satisfied_entries s
JOIN v1_durable_event_log_file lf ON (lf.durable_task_id, lf.durable_task_inserted_at) = (s.durable_task_id, s.durable_task_inserted_at)
WHERE
    lf.durable_task_inserted_at >= @minTaskInsertedAt::TIMESTAMPTZ
    AND lf.durable_task_inserted_at <= @maxTaskInsertedAt::TIMESTAMPTZ
;

-- name: MarkDurableEventLogEntrySatisfied :one
UPDATE v1_durable_event_log_entry
SET
    is_satisfied = true,
    satisfied_at = COALESCE(satisfied_at, NOW())
WHERE durable_task_id = @durableTaskId::BIGINT
  AND durable_task_inserted_at = @durableTaskInsertedAt::TIMESTAMPTZ
  AND branch_id = @branchId::BIGINT
  AND node_id = @nodeId::BIGINT
RETURNING *
;


-- name: BulkGetDurableEventLogEntriesAfterLatestNode :many
-- IMPORTANT: must run after the log file rows are locked in the same transaction.
WITH inputs AS (
    SELECT
        UNNEST(@durableTaskIds::BIGINT[]) AS durable_task_id,
        UNNEST(@durableTaskInsertedAts::TIMESTAMPTZ[]) AS durable_task_inserted_at,
        UNNEST(@entryCounts::BIGINT[]) AS entry_count
), branches AS (
    SELECT
        lf.durable_task_id,
        lf.durable_task_inserted_at,
        lf.latest_node_id,
        lf.latest_invocation_count,
        i.entry_count,
        lf.latest_branch_id AS branch_id
    FROM inputs i
    JOIN v1_durable_event_log_file lf
        ON (lf.durable_task_id, lf.durable_task_inserted_at) = (i.durable_task_id, i.durable_task_inserted_at)
    WHERE lf.durable_task_inserted_at >= @minDurableTaskInsertedAt::TIMESTAMPTZ
        AND lf.durable_task_inserted_at <= @maxDurableTaskInsertedAt::TIMESTAMPTZ

    UNION

    SELECT
        lf.durable_task_id,
        lf.durable_task_inserted_at,
        lf.latest_node_id,
        lf.latest_invocation_count,
        i.entry_count,
        bp.parent_branch_id AS branch_id
    FROM inputs i
    JOIN v1_durable_event_log_file lf
        ON (lf.durable_task_id, lf.durable_task_inserted_at) = (i.durable_task_id, i.durable_task_inserted_at)
    JOIN v1_durable_event_log_branch_point bp
        ON (bp.durable_task_id, bp.durable_task_inserted_at) = (lf.durable_task_id, lf.durable_task_inserted_at)
    WHERE lf.durable_task_inserted_at >= @minDurableTaskInsertedAt::TIMESTAMPTZ
        AND lf.durable_task_inserted_at <= @maxDurableTaskInsertedAt::TIMESTAMPTZ
        AND bp.durable_task_inserted_at >= @minDurableTaskInsertedAt::TIMESTAMPTZ
        AND bp.durable_task_inserted_at <= @maxDurableTaskInsertedAt::TIMESTAMPTZ
)
SELECT e.*, b.latest_invocation_count AS invocation_count
FROM branches b
JOIN v1_durable_event_log_entry e
    ON (e.durable_task_id, e.durable_task_inserted_at, e.branch_id) = (b.durable_task_id, b.durable_task_inserted_at, b.branch_id)
    AND e.node_id > b.latest_node_id
    AND e.node_id <= b.latest_node_id + b.entry_count
WHERE e.durable_task_inserted_at >= @minDurableTaskInsertedAt::TIMESTAMPTZ
    AND e.durable_task_inserted_at <= @maxDurableTaskInsertedAt::TIMESTAMPTZ;

-- name: BulkGetDurableEventLogEntries :many
WITH inputs AS (
    SELECT
        UNNEST(@durableTaskIds::BIGINT[]) AS durable_task_id,
        UNNEST(@durableTaskInsertedAts::TIMESTAMPTZ[]) AS durable_task_inserted_at,
        UNNEST(@branchIds::BIGINT[]) AS branch_id,
        UNNEST(@nodeIds::BIGINT[]) AS node_id
)
SELECT e.*, lf.latest_invocation_count AS invocation_count
FROM v1_durable_event_log_entry e
JOIN inputs i
    ON (e.durable_task_id, e.durable_task_inserted_at, e.branch_id, e.node_id) = (i.durable_task_id, i.durable_task_inserted_at, i.branch_id, i.node_id)
JOIN v1_durable_event_log_file lf ON (lf.durable_task_id, lf.durable_task_inserted_at) = (e.durable_task_id, e.durable_task_inserted_at)
WHERE e.durable_task_inserted_at >= @minDurableTaskInsertedAt::TIMESTAMPTZ
    AND e.durable_task_inserted_at <= @maxDurableTaskInsertedAt::TIMESTAMPTZ
    AND lf.durable_task_inserted_at >= @minDurableTaskInsertedAt::TIMESTAMPTZ
    AND lf.durable_task_inserted_at <= @maxDurableTaskInsertedAt::TIMESTAMPTZ;

-- name: GetDurableEventLogEntriesByChildTaskExternalIds :many
SELECT e.*, lf.latest_invocation_count AS invocation_count
FROM v1_durable_event_log_entry e
JOIN v1_durable_event_log_file lf ON (lf.durable_task_id, lf.durable_task_inserted_at) = (e.durable_task_id, e.durable_task_inserted_at)
WHERE
    e.durable_task_id = @durableTaskId::BIGINT
    AND e.durable_task_inserted_at = @durableTaskInsertedAt::TIMESTAMPTZ
    AND e.child_task_external_id = ANY(@childTaskExternalIds::UUID[])
ORDER BY e.child_task_external_id, e.node_id ASC;

-- name: BulkCreateDurableEventLogEntries :many
WITH inputs AS (
    SELECT
        UNNEST(@tenantIds::UUID[]) AS tenant_id,
        UNNEST(@externalIds::UUID[]) AS external_id,
        UNNEST(@childTaskExternalIds::UUID[]) AS child_task_external_id,
        UNNEST(@durableTaskIds::BIGINT[]) AS durable_task_id,
        UNNEST(@durableTaskInsertedAts::TIMESTAMPTZ[]) AS durable_task_inserted_at,
        UNNEST(@kinds::text[]) AS kind,
        UNNEST(@nodeIds::BIGINT[]) AS node_id,
        UNNEST(@branchIds::BIGINT[]) AS branch_id,
        UNNEST(@idempotencyKeys::BYTEA[]) AS idempotency_key,
        UNNEST(@idempotencyKeysIgnoringInputKeyOrder::BYTEA[]) AS idempotency_key_ignoring_input_key_order,
        UNNEST(@isSatisfieds::BOOLEAN[]) AS is_satisfied,
        UNNEST(@isTriggereds::BOOLEAN[]) AS is_triggered,
        UNNEST(@userMessages::TEXT[]) AS user_message,
        UNNEST(@waitDatas::TEXT[]) AS wait_data
), ordered_inputs AS (
    -- a RUN entry created already satisfied (a skipped or cancelled DAG step) takes its place in
    -- the satisfaction order here, since nothing will satisfy it later
    SELECT
        i.*,
        CASE WHEN i.is_satisfied AND i.kind = 'RUN' THEN
            lf.latest_satisfied_order + ROW_NUMBER() OVER (
                PARTITION BY i.durable_task_id, i.durable_task_inserted_at, (i.is_satisfied AND i.kind = 'RUN')
                ORDER BY i.branch_id ASC, i.node_id ASC
            )
        END AS satisfied_order
    FROM inputs i
    JOIN v1_durable_event_log_file lf ON (lf.durable_task_id, lf.durable_task_inserted_at) = (i.durable_task_id, i.durable_task_inserted_at)
    WHERE lf.durable_task_inserted_at >= @minDurableTaskInsertedAt::TIMESTAMPTZ
      AND lf.durable_task_inserted_at <= @maxDurableTaskInsertedAt::TIMESTAMPTZ
), inserts AS (
    INSERT INTO v1_durable_event_log_entry (
        tenant_id,
        external_id,
        child_task_external_id,
        durable_task_id,
        durable_task_inserted_at,
        inserted_at,
        kind,
        node_id,
        branch_id,
        idempotency_key,
        idempotency_key_ignoring_input_key_order,
        is_satisfied,
        satisfied_at,
        satisfied_order,
        user_message,
        wait_data,
        -- !!IMPORTANT: `triggered_at` has a `DEFAULT CURRENT_TIMESTAMP`, so it is written explicitly: NULL
        -- for an entry whose run the trigger path still has to spawn, NOW() for an entry whose child
        -- already exists (an in-place replay)
        triggered_at
    )
    SELECT
        i.tenant_id,
        i.external_id,
        NULLIF(i.child_task_external_id, '00000000-0000-0000-0000-000000000000'::UUID),
        i.durable_task_id,
        i.durable_task_inserted_at,
        NOW(),
        i.kind::v1_durable_event_log_kind,
        i.node_id,
        i.branch_id,
        i.idempotency_key,
        i.idempotency_key_ignoring_input_key_order,
        i.is_satisfied,
        CASE WHEN i.satisfied_order IS NOT NULL THEN NOW() END,
        i.satisfied_order,
        NULLIF(i.user_message, ''),
        NULLIF(i.wait_data, '')::JSONB,
        CASE WHEN i.is_triggered THEN NOW() END
    FROM ordered_inputs i
    ON CONFLICT (durable_task_id, durable_task_inserted_at, branch_id, node_id) DO NOTHING
    RETURNING *
), log_file_updates AS (
    UPDATE v1_durable_event_log_file lf
    SET latest_satisfied_order = GREATEST(lf.latest_satisfied_order, so.satisfied_order)
    FROM (
        SELECT durable_task_id, durable_task_inserted_at, MAX(satisfied_order) AS satisfied_order
        FROM inserts
        WHERE satisfied_order IS NOT NULL
        GROUP BY durable_task_id, durable_task_inserted_at
    ) so
    WHERE (lf.durable_task_id, lf.durable_task_inserted_at) = (so.durable_task_id, so.durable_task_inserted_at)
      AND lf.durable_task_inserted_at >= @minDurableTaskInsertedAt::TIMESTAMPTZ
      AND lf.durable_task_inserted_at <= @maxDurableTaskInsertedAt::TIMESTAMPTZ
)

SELECT i.*, lf.latest_invocation_count AS invocation_count
FROM inserts i
JOIN v1_durable_event_log_file lf ON (lf.durable_task_id, lf.durable_task_inserted_at) = (i.durable_task_id, i.durable_task_inserted_at)
WHERE lf.durable_task_inserted_at >= @minDurableTaskInsertedAt::TIMESTAMPTZ
    AND lf.durable_task_inserted_at <= @maxDurableTaskInsertedAt::TIMESTAMPTZ
;

-- name: GetDurableTaskLogFiles :many
WITH inputs AS (
    SELECT
        UNNEST(@durableTaskIds::BIGINT[]) AS durable_task_id,
        UNNEST(@durableTaskInsertedAts::TIMESTAMPTZ[]) AS durable_task_inserted_at,
        UNNEST(@tenantIds::UUID[]) AS tenant_id
)

SELECT *
FROM v1_durable_event_log_file lf
WHERE (lf.durable_task_id, lf.durable_task_inserted_at, lf.tenant_id) IN (
    SELECT durable_task_id, durable_task_inserted_at, tenant_id
    FROM inputs
)
    AND lf.durable_task_inserted_at >= @minDurableTaskInsertedAt::TIMESTAMPTZ
    AND lf.durable_task_inserted_at <= @maxDurableTaskInsertedAt::TIMESTAMPTZ
;

-- name: ClaimDurableEventLogEntriesForTrigger :many
WITH inputs AS (
    SELECT
        UNNEST((SELECT @nodeIds::BIGINT[])) AS node_id,
        UNNEST((SELECT @branchIds::BIGINT[])) AS branch_id,
        UNNEST((SELECT @durableTaskIds::BIGINT[])) AS durable_task_id,
        UNNEST((SELECT @durableTaskInsertedAts::TIMESTAMPTZ[])) AS durable_task_inserted_at
), cancelled_durable_tasks AS MATERIALIZED (
    -- a durable task whose current retry is cancelled must not spawn new work. Earlier retries'
    -- events don't count, so a replayed task triggers its entries again.
    -- MATERIALIZED runs the lookup once per task rather than once per entry.
    SELECT
        t.id,
        t.inserted_at
    FROM
        v1_task t
    WHERE
        (t.id, t.inserted_at) IN (
            SELECT durable_task_id, durable_task_inserted_at
            FROM inputs
        )
        AND t.inserted_at >= @minDurableTaskInsertedAt::TIMESTAMPTZ
        AND t.inserted_at <= @maxDurableTaskInsertedAt::TIMESTAMPTZ
        -- a cancellation deletes the v1_task_runtime, so a task which still has one for its current
        -- retry, running or evicted, is not cancelled. The v1_task_event lookup reads every event of
        -- the task, one or more per child it spawned, so it only runs for tasks without a runtime.
        AND NOT EXISTS (
            SELECT 1
            FROM v1_task_runtime tr
            WHERE tr.task_id = t.id
                AND tr.task_inserted_at = t.inserted_at
                AND tr.retry_count = t.retry_count
        )
        AND EXISTS (
            SELECT 1
            FROM v1_task_event te
            WHERE te.task_id = t.id
                AND te.task_inserted_at = t.inserted_at
                AND te.task_inserted_at >= @minDurableTaskInsertedAt::TIMESTAMPTZ
                AND te.task_inserted_at <= @maxDurableTaskInsertedAt::TIMESTAMPTZ
                AND te.retry_count = t.retry_count
                AND te.event_type = 'CANCELLED'
        )
), to_claim AS (
    SELECT
        e.durable_task_id,
        e.durable_task_inserted_at,
        e.branch_id,
        e.node_id
    FROM
        v1_durable_event_log_entry e
    JOIN
        inputs i ON e.durable_task_id = i.durable_task_id
            AND e.durable_task_inserted_at = i.durable_task_inserted_at
            AND e.node_id = i.node_id
            AND e.branch_id = i.branch_id
    WHERE
        e.triggered_at IS NULL
        AND NOT EXISTS (
            SELECT 1
            FROM cancelled_durable_tasks c
            WHERE c.id = e.durable_task_id
                AND c.inserted_at = e.durable_task_inserted_at
        )
        AND e.durable_task_inserted_at >= @minDurableTaskInsertedAt::TIMESTAMPTZ
        AND e.durable_task_inserted_at <= @maxDurableTaskInsertedAt::TIMESTAMPTZ
    ORDER BY e.durable_task_id, e.durable_task_inserted_at, e.branch_id, e.node_id
    FOR UPDATE
)

UPDATE v1_durable_event_log_entry e
SET triggered_at = NOW()
FROM to_claim c
WHERE e.durable_task_id = c.durable_task_id
  AND e.durable_task_inserted_at = c.durable_task_inserted_at
  AND e.branch_id = c.branch_id
  AND e.node_id = c.node_id
  AND e.durable_task_inserted_at >= @minDurableTaskInsertedAt::TIMESTAMPTZ
  AND e.durable_task_inserted_at <= @maxDurableTaskInsertedAt::TIMESTAMPTZ
RETURNING e.*
;

-- name: ListDurableEventLogForTask :many
SELECT e.*, t.external_id AS durable_task_external_id, t.display_name AS durable_task_display_name
FROM v1_durable_event_log_entry e
JOIN v1_task t ON (t.id, t.inserted_at) = (e.durable_task_id, e.durable_task_inserted_at)
WHERE e.durable_task_id = @durableTaskId::BIGINT
  AND e.durable_task_inserted_at = @durableTaskInsertedAt::TIMESTAMPTZ
  AND e.tenant_id = @tenantId::UUID
ORDER BY e.branch_id ASC, e.node_id ASC
OFFSET @eventLogOffset::BIGINT
LIMIT @eventLogLimit::BIGINT
;

-- name: BulkUpsertDurableChildSignalCreatedEvents :many
-- IMPORTANT: must run after the log file rows are locked in the same transaction, so that the
-- invocation count it checks cannot change before commit.
WITH input AS (
    SELECT
        UNNEST(@tenantIds::UUID[]) AS tenant_id,
        UNNEST(@durableTaskIds::BIGINT[]) AS task_id,
        UNNEST(@durableTaskInsertedAts::TIMESTAMPTZ[]) AS task_inserted_at,
        UNNEST(@eventKeys::TEXT[]) AS event_key,
        UNNEST(@childExternalIds::UUID[]) AS child_external_id,
        UNNEST(@invocationCounts::INTEGER[]) AS invocation_count
)

INSERT INTO v1_task_event (
    tenant_id,
    task_id,
    task_inserted_at,
    retry_count,
    event_type,
    event_key,
    child_external_id
)
SELECT
    i.tenant_id,
    i.task_id,
    i.task_inserted_at,
    -1,
    'SIGNAL_CREATED',
    i.event_key,
    i.child_external_id
FROM input i
JOIN v1_durable_event_log_file lf
    ON (lf.durable_task_id, lf.durable_task_inserted_at, lf.tenant_id) = (i.task_id, i.task_inserted_at, i.tenant_id)
    AND lf.latest_invocation_count = i.invocation_count
WHERE lf.durable_task_inserted_at >= @minDurableTaskInsertedAt::TIMESTAMPTZ
    AND lf.durable_task_inserted_at <= @maxDurableTaskInsertedAt::TIMESTAMPTZ
ON CONFLICT (tenant_id, task_id, task_inserted_at, event_type, event_key) WHERE event_key IS NOT NULL
DO UPDATE SET child_external_id = COALESCE(v1_task_event.child_external_id, EXCLUDED.child_external_id)
RETURNING
    v1_task_event.task_id,
    v1_task_event.event_key,
    v1_task_event.child_external_id
;

-- name: ListUnsatisfiedRunEntriesForChildTaskExternalIds :many
WITH inputs AS (
    SELECT
        UNNEST(@durableTaskIds::BIGINT[]) AS durable_task_id,
        UNNEST(@durableTaskInsertedAts::TIMESTAMPTZ[]) AS durable_task_inserted_at,
        UNNEST(@childTaskExternalIds::UUID[]) AS child_task_external_id
)

SELECT
    durable_task_id,
    durable_task_inserted_at,
    branch_id,
    node_id,
    child_task_external_id
FROM v1_durable_event_log_entry
WHERE
    kind = 'RUN'
    AND NOT is_satisfied
    AND durable_task_inserted_at >= @minDurableTaskInsertedAt::TIMESTAMPTZ
    AND durable_task_inserted_at <= @maxDurableTaskInsertedAt::TIMESTAMPTZ
    AND (durable_task_id, durable_task_inserted_at, child_task_external_id) IN (
        SELECT durable_task_id, durable_task_inserted_at, child_task_external_id
        FROM inputs
    )
;

-- name: ListDurableEventLogBranchPoints :many
SELECT parent_branch_id, next_branch_id, first_node_id_in_new_branch, inserted_at
FROM v1_durable_event_log_branch_point
WHERE durable_task_id = @durableTaskId::BIGINT
  AND durable_task_inserted_at = @durableTaskInsertedAt::TIMESTAMPTZ
  AND tenant_id = @tenantId::UUID
ORDER BY next_branch_id ASC
;

-- name: ListDurableEventLogStages :many
-- Collapses the log of one branch into stages so the dashboard never has to page through every
-- checkpoint. Entries are stored under the branch they were first seen on, so the caller passes
-- the branch's path as node ranges, one per ancestor branch.
WITH path AS (
    SELECT
        UNNEST(@pathBranchIds::BIGINT[]) AS branch_id,
        UNNEST(@pathFromNodeIds::BIGINT[]) AS from_node,
        -- Exclusive upper bound; the selected branch passes MaxInt64 since it is open-ended.
        UNNEST(@pathToNodeIds::BIGINT[]) AS to_node
), entries AS (
    SELECT e.*
    FROM v1_durable_event_log_entry e
    JOIN path p
        ON e.branch_id = p.branch_id
        AND e.node_id >= p.from_node
        AND e.node_id < p.to_node
    WHERE e.durable_task_id = @durableTaskId::BIGINT
      AND e.durable_task_inserted_at = @durableTaskInsertedAt::TIMESTAMPTZ
      AND e.tenant_id = @tenantId::UUID
), marked AS (
    -- An entry inserted at or after everything before it was satisfied can only exist because
    -- the code awaited all of it, so it opens a new stage. An unsatisfied entry counts as
    -- satisfied at infinity: anything written while it runs was spawned alongside it, so a fresh
    -- batch stays one stage before any child finishes. The cost is that a child spawned without
    -- being awaited holds the checkpoints after it in its stage until it finishes.
    -- A memo's value is computed in the worker, which moves on before the engine stamps the memo
    -- satisfied, so the next checkpoint can be inserted first; its insert time stands in instead.
    -- The cost is that a memo gathered alongside a spawn splits from it, which is rare.
    SELECT
        e.*,
        CASE
            WHEN e.inserted_at >= MAX(
                CASE
                    WHEN e.kind = 'MEMO' THEN e.inserted_at
                    ELSE COALESCE(e.satisfied_at, 'infinity'::TIMESTAMPTZ)
                END
            ) OVER (
                ORDER BY e.node_id ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING
            ) THEN 1
            ELSE 0
        END AS starts_stage
    FROM entries e
), staged AS (
    SELECT
        m.*,
        SUM(m.starts_stage) OVER (ORDER BY m.node_id)::BIGINT AS stage_idx
    FROM marked m
), boundaries AS (
    -- A run_many reaches the engine as several requests (the Python SDK sends chunks of 100), each
    -- with its own inserted_at, so a batch is a run of consecutive RUN entries for one workflow.
    -- The SDK holds its send lock across all chunks of a call, so a gathered spawn can't land in
    -- between. Two back-to-back calls for the same workflow merge, which the log can't tell apart
    -- from chunking. Waits and memos always stand alone since each one is its own await.
    SELECT
        s.*,
        CASE
            WHEN s.kind = 'RUN'
                AND LAG(s.kind) OVER w = 'RUN'
                AND LAG(s.stage_idx) OVER w = s.stage_idx
                AND LAG(s.wait_data->'conditions'->0->>'workflowName') OVER w
                    IS NOT DISTINCT FROM s.wait_data->'conditions'->0->>'workflowName'
            THEN 0
            ELSE 1
        END AS starts_group
    FROM staged s
    WINDOW w AS (ORDER BY s.node_id)
), islanded AS (
    SELECT
        b.*,
        SUM(b.starts_group) OVER (ORDER BY b.node_id)::BIGINT AS group_idx
    FROM boundaries b
), grouped AS (
    SELECT
        s.stage_idx,
        s.kind,
        MIN(s.node_id)::BIGINT AS first_node_id,
        MAX(s.node_id)::BIGINT AS last_node_id,
        COUNT(*)::BIGINT AS entry_count,
        COUNT(*) FILTER (WHERE s.is_satisfied)::BIGINT AS satisfied_count,
        COUNT(*) FILTER (WHERE s.child_task_is_failure)::BIGINT AS failed_count,
        MIN(s.inserted_at)::TIMESTAMPTZ AS inserted_at,
        MIN(s.satisfied_at)::TIMESTAMPTZ AS first_satisfied_at,
        PERCENTILE_DISC(0.5) WITHIN GROUP (ORDER BY s.satisfied_at)::TIMESTAMPTZ AS median_satisfied_at,
        MAX(s.satisfied_at)::TIMESTAMPTZ AS last_satisfied_at,
        COALESCE(s.wait_data->'conditions'->0->>'workflowName', '')::TEXT AS workflow_name,
        COALESCE((ARRAY_AGG(s.user_message ORDER BY s.node_id))[1], '')::TEXT AS user_message,
        (ARRAY_AGG(s.wait_data ORDER BY s.node_id))[1]::JSONB AS wait_data,
        COALESCE((ARRAY_AGG(s.child_task_external_id ORDER BY s.node_id))[1], '00000000-0000-0000-0000-000000000000')::UUID AS child_task_external_id,
        COALESCE((ARRAY_AGG(s.child_task_error_message ORDER BY s.node_id) FILTER (WHERE s.child_task_is_failure))[1], '')::TEXT AS child_task_error_message
    FROM islanded s
    GROUP BY
        s.stage_idx,
        s.group_idx,
        s.kind,
        s.wait_data->'conditions'->0->>'workflowName'
)
SELECT
    g.stage_idx,
    g.kind,
    g.first_node_id,
    g.last_node_id,
    g.entry_count,
    g.satisfied_count,
    g.failed_count,
    g.inserted_at,
    g.first_satisfied_at,
    g.median_satisfied_at,
    g.last_satisfied_at,
    g.workflow_name,
    g.user_message,
    g.wait_data,
    g.child_task_external_id,
    g.child_task_error_message,
    (SELECT COALESCE(MAX(stage_idx) + 1, 0) FROM staged)::BIGINT AS total_stages
FROM grouped g
WHERE g.stage_idx >= @stageOffset::BIGINT
  AND g.stage_idx < @stageEnd::BIGINT
ORDER BY g.stage_idx ASC, g.first_node_id ASC
;
