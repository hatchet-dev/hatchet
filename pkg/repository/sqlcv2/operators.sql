-- name: EnsureOperator :exec
INSERT INTO v2_operator (
    tenant_id,
    namespace,
    name,
    kind
) VALUES (
    @tenant_id::uuid,
    @namespace::text,
    @name::text,
    @kind::v2_operator_kind
) ON CONFLICT (tenant_id, namespace, name, kind) DO NOTHING;

-- name: GetOperator :one
SELECT
    *
FROM
    v2_operator
WHERE
    id = @id::uuid;

-- name: ListDAGOperators :many
-- The INTERNAL operator rows (the DAG operators) of the tenants that are not deleted. Every process
-- hosts every one of them, each with a worker of its own.
SELECT
    o.*
FROM
    v2_operator o
JOIN
    v2_tenant t ON t.id = o.tenant_id
WHERE
    o.kind = 'INTERNAL'
    AND t.deleted_at IS NULL
ORDER BY
    o.id;

-- name: ListDAGActions :many
-- The orchestrator actions of the namespace's DAGs, whose runs the DAG operator runs: every live
-- version's, since runs of an older version are still the operator's.
SELECT DISTINCT
    v.action_id
FROM
    v2_dag_version d
JOIN
    v2_task_version v ON v.id = d.task_version_id
WHERE
    d.tenant_id = @tenant_id::uuid
    AND d.namespace = @namespace::text
    AND v.deleted_at IS NULL;

-- name: CountOperatorActions :one
SELECT
    COUNT(*)
FROM
    v2_worker_action a
JOIN
    v2_worker w ON w.id = a.worker_id
WHERE
    w.tenant_id = @tenant_id::uuid
    AND w.operator_id = @operator_id::uuid;

-- name: ReleaseDeadOperatorWorkerActions :execrows
-- The actions of the operator's workers that are down, other than keep_worker_id's. The worker
-- rows are locked first, in id order, as every writer of a worker's child rows does (the
-- scheduler's retention sweep deletes a down worker's actions through its row's cascade), so two
-- deleters of the same actions take the parent before its children and never wait on each other's
-- child rows.
WITH dead AS (
    SELECT
        w.id
    FROM
        v2_worker w
    WHERE
        w.tenant_id = @tenant_id::uuid
        AND w.operator_id = @operator_id::uuid
        AND w.id <> @keep_worker_id::uuid
        AND NOT w.is_active
    ORDER BY
        w.id
    FOR UPDATE
)
DELETE FROM
    v2_worker_action a
USING
    dead
WHERE
    a.worker_id = dead.id;
