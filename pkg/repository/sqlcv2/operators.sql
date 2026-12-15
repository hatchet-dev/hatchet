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

-- name: ListDAGNames :many
-- The names of the namespace's DAGs, whose runs the DAG operator runs.
SELECT DISTINCT
    name
FROM
    v2_task_version
WHERE
    tenant_id = @tenant_id::uuid
    AND namespace = @namespace::text
    AND kind = 'DAG'
    AND parent_task_version_id IS NULL
    AND is_latest
    AND deleted_at IS NULL;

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
