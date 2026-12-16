-- name: EnsureOperator :exec
INSERT INTO v2_operator (
    tenant_id,
    namespace,
    name,
    kind,
    leasing_manager,
    config
) VALUES (
    @tenant_id::uuid,
    @namespace::text,
    @name::text,
    @kind::v2_operator_kind,
    @leasing_manager::v2_operator_leasing_manager,
    '{}'::jsonb
) ON CONFLICT (tenant_id, namespace, name, kind) DO NOTHING;

-- name: GetOperator :one
SELECT
    *
FROM
    v2_operator
WHERE
    id = @id::uuid;

-- name: ListDAGOperators :many
-- The DAG operator rows of the tenants that are not deleted. Every process hosts every one of
-- them, each with a worker of its own.
SELECT
    o.*
FROM
    v2_operator o
JOIN
    v2_tenant t ON t.id = o.tenant_id
WHERE
    o.kind = 'DAG'
    AND o.leasing_manager = 'DISPATCHER'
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
-- The actions of the operator's workers that are down, other than keep_worker_id's.
DELETE FROM
    v2_worker_action a
USING
    v2_worker w
WHERE
    w.id = a.worker_id
    AND w.tenant_id = @tenant_id::uuid
    AND w.operator_id = @operator_id::uuid
    AND w.id <> @keep_worker_id::uuid
    AND NOT w.is_active;
