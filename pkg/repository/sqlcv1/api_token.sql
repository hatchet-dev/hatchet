-- name: GetAPITokenById :one
SELECT
    *
FROM
    "APIToken"
WHERE
    "id" = @id::uuid;

-- name: CreateAPIToken :one
INSERT INTO "APIToken" (
    "id",
    "createdAt",
    "updatedAt",
    "tenantId",
    "name",
    "expiresAt",
    "internal",
    "readOnly",
    "capabilities",
    "runContext",
    "ephemeral"
) VALUES (
    coalesce(@id::uuid, gen_random_uuid()),
    CURRENT_TIMESTAMP,
    CURRENT_TIMESTAMP,
    sqlc.narg('tenantId')::uuid,
    sqlc.narg('name')::text,
    @expiresAt::timestamp,
    COALESCE(sqlc.narg('internal')::boolean, FALSE),
    @readOnly::boolean,
    sqlc.narg('capabilities')::text[],
    sqlc.narg('runContext')::jsonb,
    @ephemeral::boolean
) RETURNING *;

-- name: PruneRunTokens :execrows
DELETE FROM "APIToken" t
WHERE
    t."runContext" IS NOT NULL
    AND t."createdAt" < @cutoff::timestamp
    AND (t."revokedAt" IS NULL OR t."revokedAt" < @cutoff::timestamp)
    AND NOT EXISTS (
        SELECT 1 FROM v1_sandbox s WHERE s.run_token_id = t."id" AND s.deleted_at IS NULL
    );

-- name: IncrementAPITokenSpawnCount :one
UPDATE
    "APIToken"
SET
    "spawnCount" = "spawnCount" + 1
WHERE
    "id" = @id::uuid
RETURNING "spawnCount";


-- name: RevokeAPIToken :exec
UPDATE
    "APIToken"
SET
    "expiresAt" = CURRENT_TIMESTAMP - INTERVAL '1 second',
    "revoked" = TRUE,
    "revokedAt" = CURRENT_TIMESTAMP
WHERE
    "id" = @id::uuid;

-- name: ListAPITokensByTenant :many
SELECT
    *
FROM
    "APIToken"
WHERE
    "tenantId" = @tenantId::uuid
    AND "revoked" = FALSE
    AND "internal" = FALSE;

-- name: DeleteAPIToken :exec
DELETE FROM
    "APIToken"
WHERE
    "tenantId" = @tenantId::uuid
    AND "id" = @id::uuid;

-- name: ListAllAPITokensByTenant :many
SELECT
    *
FROM
    "APIToken"
WHERE
    "tenantId" = @tenantId::uuid;
