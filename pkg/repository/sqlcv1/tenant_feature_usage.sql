-- name: CountTenantFeatureUsage :many
WITH latest_versions AS (
    SELECT DISTINCT ON (w."id")
        w."tenantId" AS tenant_id,
        w."id" AS workflow_id,
        v."id" AS version_id
    FROM "Workflow" w
    JOIN "WorkflowVersion" v ON v."workflowId" = w."id"
    WHERE
        w."tenantId" = ANY(@tenantIds::uuid[])
        AND w."deletedAt" IS NULL
        AND w."name" NOT IN ('hatchet-bulk-cancel', 'hatchet-bulk-replay')
        AND v."deletedAt" IS NULL
    ORDER BY w."id", v."order" DESC
),
version_step_counts AS (
    SELECT
        lv.tenant_id,
        lv.version_id,
        COUNT(*) AS step_count,
        COUNT(*) FILTER (WHERE s."isDurable") AS durable_step_count
    FROM latest_versions lv
    JOIN "Job" j ON j."workflowVersionId" = lv.version_id
    JOIN "Step" s ON s."jobId" = j."id"
    WHERE
        j."deletedAt" IS NULL
        AND s."deletedAt" IS NULL
        AND NOT s."isDagOrchestrator"
    GROUP BY lv.tenant_id, lv.version_id
),
workflow_kinds AS (
    SELECT
        tenant_id,
        COUNT(*) FILTER (WHERE step_count > 1) AS dag_count,
        COUNT(*) FILTER (WHERE step_count = 1) AS standalone_task_count,
        SUM(durable_step_count) AS durable_task_count
    FROM version_step_counts
    GROUP BY tenant_id
),
workflow_concurrency_counts AS (
    SELECT lv.tenant_id, COUNT(*) AS strategy_count
    FROM latest_versions lv
    JOIN v1_workflow_concurrency wc ON (wc.workflow_id, wc.workflow_version_id) = (lv.workflow_id, lv.version_id)
    GROUP BY lv.tenant_id
),
task_concurrency_counts AS (
    SELECT lv.tenant_id, COUNT(*) AS strategy_count
    FROM latest_versions lv
    JOIN v1_step_concurrency sc ON (sc.workflow_id, sc.workflow_version_id) = (lv.workflow_id, lv.version_id)
    WHERE
        sc.parent_strategy_id IS NULL
        AND sc.tenant_strategy_id IS NULL
    GROUP BY lv.tenant_id
),
tenant_concurrency_counts AS (
    SELECT tenant_id, COUNT(*) AS strategy_count
    FROM v1_tenant_concurrency
    WHERE tenant_id = ANY(@tenantIds::uuid[])
    GROUP BY tenant_id
),
filter_counts AS (
    SELECT tenant_id, COUNT(*) AS filter_count
    FROM v1_filter
    WHERE tenant_id = ANY(@tenantIds::uuid[])
    GROUP BY tenant_id
),
sandbox_provider_counts AS (
    SELECT tenant_id, COUNT(*) AS provider_count
    FROM v1_sandbox_provider
    WHERE
        tenant_id = ANY(@tenantIds::uuid[])
        AND deleted_at IS NULL
    GROUP BY tenant_id
),
sandbox_counts AS (
    SELECT tenant_id, COUNT(*) AS sandbox_count
    FROM v1_sandbox
    WHERE
        tenant_id = ANY(@tenantIds::uuid[])
        AND deleted_at IS NULL
    GROUP BY tenant_id
),
serverless_endpoint_counts AS (
    SELECT tenant_id, COUNT(*) AS endpoint_count
    FROM v1_serverless_endpoint
    WHERE
        tenant_id = ANY(@tenantIds::uuid[])
        AND deleted_at IS NULL
    GROUP BY tenant_id
),
stream_topic_counts AS (
    SELECT tenant_id, COUNT(*) AS topic_count
    FROM v1_stream_topic
    WHERE tenant_id = ANY(@tenantIds::uuid[])
    GROUP BY tenant_id
),
active_workers AS (
    SELECT
        "tenantId" AS tenant_id,
        COUNT(*) AS worker_count,
        array_agg(DISTINCT "language"::text ORDER BY "language"::text) FILTER (WHERE "language" IS NOT NULL) AS sdk_languages
    FROM "Worker"
    WHERE
        "tenantId" = ANY(@tenantIds::uuid[])
        AND "lastHeartbeatAt" >= NOW() - INTERVAL '1 day'
    GROUP BY "tenantId"
)

SELECT
    t.tenant_id::uuid AS tenant_id,
    COALESCE(wk.dag_count, 0)::bigint AS dag_count,
    COALESCE(wk.standalone_task_count, 0)::bigint AS standalone_task_count,
    COALESCE(wk.durable_task_count, 0)::bigint AS durable_task_count,
    COALESCE(wc.strategy_count, 0)::bigint AS workflow_concurrency_strategy_count,
    COALESCE(tc.strategy_count, 0)::bigint AS task_concurrency_strategy_count,
    COALESCE(tnc.strategy_count, 0)::bigint AS tenant_concurrency_strategy_count,
    COALESCE(f.filter_count, 0)::bigint AS filter_count,
    COALESCE(sp.provider_count, 0)::bigint AS sandbox_provider_count,
    COALESCE(sc.sandbox_count, 0)::bigint AS sandbox_count,
    COALESCE(se.endpoint_count, 0)::bigint AS serverless_endpoint_count,
    COALESCE(st.topic_count, 0)::bigint AS stream_topic_count,
    COALESCE(aw.worker_count, 0)::bigint AS active_worker_count,
    COALESCE(aw.sdk_languages, '{}')::text[] AS worker_sdk_languages
FROM unnest(@tenantIds::uuid[]) AS t(tenant_id)
LEFT JOIN workflow_kinds wk ON wk.tenant_id = t.tenant_id
LEFT JOIN workflow_concurrency_counts wc ON wc.tenant_id = t.tenant_id
LEFT JOIN task_concurrency_counts tc ON tc.tenant_id = t.tenant_id
LEFT JOIN tenant_concurrency_counts tnc ON tnc.tenant_id = t.tenant_id
LEFT JOIN filter_counts f ON f.tenant_id = t.tenant_id
LEFT JOIN sandbox_provider_counts sp ON sp.tenant_id = t.tenant_id
LEFT JOIN sandbox_counts sc ON sc.tenant_id = t.tenant_id
LEFT JOIN serverless_endpoint_counts se ON se.tenant_id = t.tenant_id
LEFT JOIN stream_topic_counts st ON st.tenant_id = t.tenant_id
LEFT JOIN active_workers aw ON aw.tenant_id = t.tenant_id
WHERE
    wk.tenant_id IS NOT NULL
    OR wc.tenant_id IS NOT NULL
    OR tc.tenant_id IS NOT NULL
    OR tnc.tenant_id IS NOT NULL
    OR f.tenant_id IS NOT NULL
    OR sp.tenant_id IS NOT NULL
    OR sc.tenant_id IS NOT NULL
    OR se.tenant_id IS NOT NULL
    OR st.tenant_id IS NOT NULL
    OR aw.tenant_id IS NOT NULL;
