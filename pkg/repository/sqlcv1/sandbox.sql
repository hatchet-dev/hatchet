
-- name: HasSandboxEntitlement :one
SELECT EXISTS (
    SELECT 1 FROM tenant_entitlement te
    WHERE te.tenant_id = @tenantId::UUID AND te.sandbox_operator
)::BOOLEAN AS entitled;

-- name: CreateSandboxProvider :one
INSERT INTO v1_sandbox_provider (
    id,
    tenant_id,
    name,
    kind,
    api_key_enc,
    config,
    default_template,
    max_idle_ttl_seconds,
    labels,
    enabled,
    provider_partition
) VALUES (
    @id::UUID,
    @tenantId::UUID,
    @name::TEXT,
    @kind::v1_sandbox_provider_kind,
    @apiKeyEnc::TEXT,
    @config::JSONB,
    sqlc.narg('defaultTemplate')::TEXT,
    @maxIdleTtlSeconds::INT,
    @labels::JSONB,
    @enabled::BOOLEAN,
    (abs(hashtext((@id::UUID)::text)::bigint) % @partitionCount::INT)::INT
)
RETURNING *;

-- name: GetSandboxProvider :one
SELECT *
FROM v1_sandbox_provider
WHERE tenant_id = @tenantId::UUID AND id = @id::UUID AND deleted_at IS NULL;

-- name: GetSandboxProviderById :one
SELECT *
FROM v1_sandbox_provider
WHERE id = @id::UUID AND deleted_at IS NULL;

-- name: ListSandboxProviders :many
SELECT *
FROM v1_sandbox_provider
WHERE tenant_id = @tenantId::UUID AND deleted_at IS NULL
ORDER BY created_at DESC, id DESC
LIMIT @providerLimit::BIGINT
OFFSET @providerOffset::BIGINT;

-- name: CountSandboxProviders :one
SELECT COUNT(*)
FROM v1_sandbox_provider
WHERE tenant_id = @tenantId::UUID AND deleted_at IS NULL;

-- name: UpdateSandboxProvider :one
UPDATE v1_sandbox_provider
SET
    name = COALESCE(sqlc.narg('name')::TEXT, name),
    api_key_enc = COALESCE(sqlc.narg('apiKeyEnc')::TEXT, api_key_enc),
    config = COALESCE(sqlc.narg('config')::JSONB, config),
    default_template = NULLIF(COALESCE(sqlc.narg('defaultTemplate')::TEXT, default_template), ''),
    max_idle_ttl_seconds = COALESCE(sqlc.narg('maxIdleTtlSeconds')::INT, max_idle_ttl_seconds),
    labels = COALESCE(sqlc.narg('labels')::JSONB, labels),
    enabled = COALESCE(sqlc.narg('enabled')::BOOLEAN, enabled),
    updated_at = NOW()
WHERE tenant_id = @tenantId::UUID AND id = @id::UUID AND deleted_at IS NULL
RETURNING *;

-- name: DeleteSandboxProvider :one
UPDATE v1_sandbox_provider
SET deleted_at = NOW(), updated_at = NOW()
WHERE tenant_id = @tenantId::UUID AND id = @id::UUID AND deleted_at IS NULL
RETURNING *;

-- name: PurgeDeletedSandboxProviders :execrows
DELETE FROM v1_sandbox_provider
WHERE deleted_at < @cutoff::TIMESTAMPTZ;

-- name: ListSandboxProvidersForUnits :many
SELECT p.*
FROM v1_sandbox_provider p
JOIN (
    SELECT
        unnest(@tenantIds::UUID[]) AS tenant_id,
        unnest(@partitions::INT[]) AS provider_partition
) AS u ON p.tenant_id = u.tenant_id AND p.provider_partition = u.provider_partition
WHERE p.deleted_at IS NULL
ORDER BY p.tenant_id, p.id;

-- name: UpdateSandboxProviderStatus :exec
UPDATE v1_sandbox_provider
SET healthy = @healthy::BOOLEAN,
    status_error = sqlc.narg('statusError')::TEXT,
    status_changed_at = CASE WHEN healthy IS DISTINCT FROM @healthy::BOOLEAN THEN NOW() ELSE status_changed_at END
WHERE id = @id::UUID;

-- name: UpsertSandboxTenant :one
INSERT INTO v1_sandbox_tenant (tenant_id, provider_partition_count)
VALUES (@tenantId::UUID, @providerPartitionCount::INT)
ON CONFLICT (tenant_id) DO UPDATE SET tenant_id = EXCLUDED.tenant_id
RETURNING *;

-- name: UpsertSandboxProcess :exec
INSERT INTO v1_sandbox_process (process_id, expires_at, unit_count, provider_count, hostname, version)
VALUES (
    @processId::UUID,
    now() + @ttl::interval,
    @unitCount::INT,
    @providerCount::INT,
    sqlc.narg('hostname')::TEXT,
    sqlc.narg('version')::TEXT
)
ON CONFLICT (process_id) DO UPDATE SET
    expires_at = EXCLUDED.expires_at,
    unit_count = EXCLUDED.unit_count,
    provider_count = EXCLUDED.provider_count;

-- name: ListSandboxProcesses :many
SELECT
    sqlc.embed(p),
    (p.expires_at < now())::BOOLEAN AS expired
FROM v1_sandbox_process p
ORDER BY p.process_id;

-- name: DeleteExpiredSandboxProcesses :one
WITH deleted AS (
    DELETE FROM v1_sandbox_process
    WHERE expires_at < @cutoff::TIMESTAMPTZ
    RETURNING process_id
), released AS (
    UPDATE v1_sandbox_lease l
    SET process_id = NULL, claimed_at = NULL
    FROM deleted d
    WHERE l.process_id = d.process_id
    RETURNING l.tenant_id
)
SELECT
    (SELECT COUNT(*) FROM deleted)::BIGINT AS deleted_processes,
    (SELECT COUNT(*) FROM released)::BIGINT AS released_units;

-- name: DeleteSandboxProcess :exec
WITH released AS (
    UPDATE v1_sandbox_lease
    SET process_id = NULL, claimed_at = NULL
    WHERE process_id = @processId::UUID
    RETURNING tenant_id
)
DELETE FROM v1_sandbox_process
WHERE process_id = @processId::UUID;

-- name: InsertSandboxLeaseIfAbsent :exec
INSERT INTO v1_sandbox_lease (tenant_id, provider_partition)
VALUES (@tenantId::UUID, @partition::INT)
ON CONFLICT (tenant_id, provider_partition) DO NOTHING;

-- name: ClaimSandboxLeases :many
WITH unowned AS (
    SELECT l.tenant_id, l.provider_partition
    FROM v1_sandbox_lease l
    WHERE
        l.process_id IS NULL
        AND l.provider_count > 0
        AND (l.tenant_id, l.provider_partition) > (@afterTenantId::UUID, @afterPartition::INT)
        AND EXISTS (SELECT 1 FROM tenant_entitlement te WHERE te.tenant_id = l.tenant_id AND te.sandbox_operator)
    ORDER BY l.tenant_id, l.provider_partition
    LIMIT @claimLimit::INT
    FOR UPDATE SKIP LOCKED
), abandoned AS (
    SELECT a.tenant_id, a.provider_partition
    FROM v1_sandbox_process p
    CROSS JOIN LATERAL (
        SELECT l.tenant_id, l.provider_partition
        FROM v1_sandbox_lease l
        WHERE
            l.process_id = p.process_id
            AND l.provider_count > 0
            AND EXISTS (SELECT 1 FROM tenant_entitlement te WHERE te.tenant_id = l.tenant_id AND te.sandbox_operator)
        ORDER BY l.tenant_id, l.provider_partition
        LIMIT @claimLimit::INT
        FOR UPDATE SKIP LOCKED
    ) a
    WHERE p.expires_at < now()
    LIMIT @claimLimit::INT
), claimable AS (
    SELECT tenant_id, provider_partition FROM unowned
    UNION ALL
    SELECT tenant_id, provider_partition FROM abandoned
    LIMIT @claimLimit::INT
)
UPDATE v1_sandbox_lease l
SET process_id = @processId::UUID, claimed_at = now()
FROM claimable c
WHERE
    l.tenant_id = c.tenant_id
    AND l.provider_partition = c.provider_partition
    AND EXISTS (SELECT 1 FROM v1_sandbox_process me WHERE me.process_id = @processId::UUID AND me.expires_at >= now())
RETURNING l.tenant_id, l.provider_partition, l.provider_count;

-- name: ShedSandboxLeases :many
UPDATE v1_sandbox_lease l
SET process_id = NULL, claimed_at = NULL
FROM (
    SELECT
        unnest(@tenantIds::UUID[]) AS tenant_id,
        unnest(@partitions::INT[]) AS provider_partition
) AS u
WHERE
    l.tenant_id = u.tenant_id
    AND l.provider_partition = u.provider_partition
    AND l.process_id = @processId::UUID
RETURNING l.tenant_id, l.provider_partition, l.provider_count;

-- name: ReleaseUnentitledSandboxLeases :many
UPDATE v1_sandbox_lease l
SET process_id = NULL, claimed_at = NULL
WHERE
    l.process_id = @processId::UUID
    AND NOT EXISTS (SELECT 1 FROM tenant_entitlement te WHERE te.tenant_id = l.tenant_id AND te.sandbox_operator)
RETURNING l.tenant_id, l.provider_partition, l.provider_count;

-- name: ReleaseAllSandboxLeases :execrows
UPDATE v1_sandbox_lease
SET process_id = NULL, claimed_at = NULL
WHERE process_id = @processId::UUID;

-- name: ListOwnedSandboxLeases :many
SELECT *
FROM v1_sandbox_lease
WHERE process_id = @processId::UUID
ORDER BY tenant_id, provider_partition;

-- name: CountClaimableSandboxLeases :one
WITH unowned AS (
    SELECT COUNT(*) AS n, COALESCE(SUM(u.provider_count), 0) AS w
    FROM (
        SELECT l.provider_count
        FROM v1_sandbox_lease l
        WHERE
            l.process_id IS NULL
            AND l.provider_count > 0
            AND EXISTS (SELECT 1 FROM tenant_entitlement te WHERE te.tenant_id = l.tenant_id AND te.sandbox_operator)
        LIMIT @countLimit::BIGINT
    ) u
), abandoned AS (
    SELECT COUNT(*) AS n, COALESCE(SUM(o.provider_count), 0) AS w
    FROM (
        SELECT a.provider_count
        FROM v1_sandbox_process p
        CROSS JOIN LATERAL (
            SELECT l.provider_count
            FROM v1_sandbox_lease l
            WHERE
                l.process_id = p.process_id
                AND l.provider_count > 0
                AND EXISTS (SELECT 1 FROM tenant_entitlement te WHERE te.tenant_id = l.tenant_id AND te.sandbox_operator)
            LIMIT @countLimit::BIGINT
        ) a
        WHERE p.expires_at < now()
        LIMIT @countLimit::BIGINT
    ) o
)
SELECT
    (unowned.n + abandoned.n)::BIGINT AS unit_count,
    (unowned.w + abandoned.w)::BIGINT AS provider_count
FROM unowned, abandoned;

-- name: IncrementSandboxLeaseProviderCount :exec
UPDATE v1_sandbox_lease
SET provider_count = provider_count + @delta::INT
WHERE tenant_id = @tenantId::UUID AND provider_partition = @partition::INT;

-- name: CreateSandbox :one
INSERT INTO v1_sandbox (id, tenant_id, provider_id, template, metadata, idle_ttl_ms, latest_snapshot_id, egress)
VALUES (@id::TEXT, @tenantId::UUID, @providerId::UUID, sqlc.narg('template')::TEXT, @metadata::JSONB, @idleTtlMs::BIGINT, sqlc.narg('latestSnapshotId')::TEXT, sqlc.narg('egress')::JSONB)
RETURNING *;

-- name: LockTenantSandboxes :exec
SELECT pg_advisory_xact_lock(hashtext(@tenantId::text)::bigint);

-- name: CountOtherActiveSandboxes :one
SELECT count(*)
FROM v1_sandbox
WHERE tenant_id = @tenantId::UUID AND id <> @id::TEXT AND deleted_at IS NULL AND status IN ('CREATING', 'RUNNING');

-- name: SetSandboxCreating :exec
UPDATE v1_sandbox
SET status = 'CREATING', status_error = NULL, last_used_at = NOW()
WHERE tenant_id = @tenantId::UUID AND id = @id::TEXT;

-- name: GetSandbox :one
SELECT *
FROM v1_sandbox
WHERE tenant_id = @tenantId::UUID AND id = @id::TEXT AND deleted_at IS NULL;

-- name: ListSandboxes :many
SELECT *
FROM v1_sandbox
WHERE
    tenant_id = @tenantId::UUID
    AND deleted_at IS NULL
    AND (sqlc.narg('id')::TEXT IS NULL OR id = sqlc.narg('id')::TEXT)
    AND (sqlc.narg('metadata')::JSONB IS NULL OR metadata @> sqlc.narg('metadata')::JSONB)
ORDER BY created_at DESC, id DESC
LIMIT 1000;

-- name: SetSandboxInstance :exec
UPDATE v1_sandbox
SET
    external_id = sqlc.narg('externalId')::TEXT,
    status = @status::v1_sandbox_status,
    status_error = sqlc.narg('statusError')::TEXT,
    last_used_at = NOW()
WHERE tenant_id = @tenantId::UUID AND id = @id::TEXT;

-- name: SetSandboxLatestSnapshot :exec
UPDATE v1_sandbox
SET latest_snapshot_id = @snapshotId::TEXT, last_used_at = NOW()
WHERE tenant_id = @tenantId::UUID AND id = @id::TEXT;

-- name: SetSandboxEgress :exec
UPDATE v1_sandbox
SET egress = sqlc.narg('egress')::JSONB
WHERE tenant_id = @tenantId::UUID AND id = @id::TEXT;

-- name: SetSandboxRunToken :exec
UPDATE v1_sandbox
SET run_token_id = @runTokenId::UUID
WHERE tenant_id = @tenantId::UUID AND id = @id::TEXT;

-- name: TouchSandbox :exec
UPDATE v1_sandbox
SET last_used_at = NOW()
WHERE tenant_id = @tenantId::UUID AND id = @id::TEXT;

-- name: InsertSandboxSnapshot :one
INSERT INTO v1_sandbox_snapshot (id, tenant_id, sandbox_id, parent_id, external_id)
VALUES (@id::TEXT, @tenantId::UUID, @sandboxId::TEXT, sqlc.narg('parentId')::TEXT, @externalId::TEXT)
ON CONFLICT (tenant_id, id) DO UPDATE SET external_id = EXCLUDED.external_id, parent_id = EXCLUDED.parent_id
RETURNING *;

-- name: GetSandboxIncludingDeleted :one
SELECT *
FROM v1_sandbox
WHERE tenant_id = @tenantId::UUID AND id = @id::TEXT;

-- name: ListUnreferencedSandboxSnapshots :many
SELECT snap.*
FROM v1_sandbox_snapshot snap
WHERE snap.tenant_id = @tenantId::UUID AND snap.sandbox_id = @sandboxId::TEXT
    AND NOT EXISTS (
        SELECT 1 FROM v1_sandbox s
        WHERE s.tenant_id = snap.tenant_id AND s.latest_snapshot_id = snap.id AND s.id <> snap.sandbox_id AND s.deleted_at IS NULL
    )
ORDER BY snap.created_at ASC;

-- name: DeleteUnreferencedSandboxSnapshots :exec
DELETE FROM v1_sandbox_snapshot snap
WHERE snap.tenant_id = @tenantId::UUID AND snap.sandbox_id = @sandboxId::TEXT
    AND NOT EXISTS (
        SELECT 1 FROM v1_sandbox s
        WHERE s.tenant_id = snap.tenant_id AND s.latest_snapshot_id = snap.id AND s.id <> snap.sandbox_id AND s.deleted_at IS NULL
    );

-- name: SoftDeleteSandbox :exec
UPDATE v1_sandbox
SET deleted_at = NOW(), status = 'DESTROYED', external_id = NULL, latest_snapshot_id = NULL, last_used_at = NOW()
WHERE tenant_id = @tenantId::UUID AND id = @id::TEXT;

-- name: DeleteSandboxSnapshotsOfProvider :exec
DELETE FROM v1_sandbox_snapshot snap
USING v1_sandbox s
WHERE s.tenant_id = snap.tenant_id AND s.id = snap.sandbox_id
    AND s.tenant_id = @tenantId::UUID AND s.provider_id = @providerId::UUID;

-- name: SoftDeleteSandboxesOfProvider :execrows
UPDATE v1_sandbox
SET deleted_at = NOW(), status = 'DESTROYED', external_id = NULL, latest_snapshot_id = NULL, last_used_at = NOW()
WHERE tenant_id = @tenantId::UUID AND provider_id = @providerId::UUID AND deleted_at IS NULL;

-- name: GetSandboxSnapshot :one
SELECT *
FROM v1_sandbox_snapshot
WHERE tenant_id = @tenantId::UUID AND id = @id::TEXT;

-- name: GetSandboxTurn :one
SELECT *
FROM v1_sandbox_turn
WHERE tenant_id = @tenantId::UUID AND run_id = @runId::TEXT;

-- name: PutSandboxTurn :exec
INSERT INTO v1_sandbox_turn (run_id, tenant_id, sandbox_id, prev_snapshot_id, result)
VALUES (@runId::TEXT, @tenantId::UUID, @sandboxId::TEXT, sqlc.narg('prevSnapshotId')::TEXT, @result::JSONB)
ON CONFLICT (tenant_id, run_id) DO UPDATE SET result = EXCLUDED.result, prev_snapshot_id = EXCLUDED.prev_snapshot_id;

-- name: PruneSandboxTurns :execrows
DELETE FROM v1_sandbox_turn
WHERE created_at < @cutoff::TIMESTAMPTZ;

-- name: InsertSandboxEvent :exec
INSERT INTO v1_sandbox_event (tenant_id, provider_id, sandbox_id, kind, message, details)
VALUES (@tenantId::UUID, @providerId::UUID, sqlc.narg('sandboxId')::TEXT, @kind::v1_sandbox_event_kind, @message::TEXT, @details::JSONB);

-- name: ListSandboxEvents :many
SELECT *
FROM v1_sandbox_event
WHERE
    tenant_id = @tenantId::UUID
    AND provider_id = @providerId::UUID
    AND created_at >= @retentionStart::TIMESTAMPTZ
    AND (sqlc.narg('since')::TIMESTAMPTZ IS NULL OR created_at > sqlc.narg('since')::TIMESTAMPTZ)
ORDER BY created_at DESC, id DESC
LIMIT @eventLimit::BIGINT;
