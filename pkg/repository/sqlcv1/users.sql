-- name: CreateUser :one
INSERT INTO "User" (
    "id",
    "email",
    "emailVerified",
    "name"
) VALUES (
    @id::uuid,
    @email::text,
    COALESCE(sqlc.narg('emailVerified')::boolean, FALSE),
    sqlc.narg('name')::text
) RETURNING *;

-- name: CreateUserPassword :one
INSERT INTO "UserPassword" (
    "userId",
    "hash"
) VALUES (
    @userId::uuid,
    @hash::text
) RETURNING *;

-- name: CreateUserOAuth :one
INSERT INTO "UserOAuth" (
    "id",
    "userId",
    "provider",
    "providerUserId",
    "accessToken",
    "refreshToken",
    "expiresAt"
) VALUES (
    gen_random_uuid(),
    @userId::uuid,
    @provider::text,
    @providerUserId::text,
    @accessToken::bytea,
    sqlc.narg('refreshToken')::bytea,
    sqlc.narg('expiresAt')::timestamp
) RETURNING *;

-- name: GetUserByEmail :one
SELECT
    *
FROM
    "User"
WHERE
    "email" = @email::text;

-- name: GetUserByID :one
SELECT
    *
FROM
    "User"
WHERE
    "id" = @id::uuid;

-- name: GetUserEmailVerifiedForUpdate :one
SELECT
    "emailVerified"
FROM
    "User"
WHERE
    "id" = @id::uuid
FOR UPDATE;

-- name: GetUserPassword :one
SELECT
    *
FROM
    "UserPassword"
WHERE
    "userId" = @userId::uuid;

-- name: UpdateUser :one
UPDATE
    "User"
SET
    "emailVerified" = COALESCE(sqlc.narg('emailVerified')::boolean, "emailVerified"),
    "name" = COALESCE(sqlc.narg('name')::text, "name")
WHERE
    "id" = @id::uuid
RETURNING *;

-- name: UpdateUserPassword :one
UPDATE
    "UserPassword"
SET
    "hash" = @hash::text
WHERE
    "userId" = @userId::uuid
RETURNING *;

-- name: DeleteUserPassword :exec
DELETE FROM
    "UserPassword"
WHERE
    "userId" = @userId::uuid;

-- name: UpsertUserOAuth :one
INSERT INTO "UserOAuth" (
    "id",
    "userId",
    "provider",
    "providerUserId",
    "accessToken",
    "refreshToken",
    "expiresAt"
) VALUES (
    gen_random_uuid(),
    @userId::uuid,
    @provider::text,
    @providerUserId::text,
    @accessToken::bytea,
    sqlc.narg('refreshToken')::bytea,
    sqlc.narg('expiresAt')::timestamp
) ON CONFLICT ("userId", "provider") DO UPDATE SET
    "providerUserId" = @providerUserId::text,
    "accessToken" = @accessToken::bytea,
    "refreshToken" = sqlc.narg('refreshToken')::bytea,
    "expiresAt" = sqlc.narg('expiresAt')::timestamp
RETURNING *;

-- name: ListTenantMemberships :many
SELECT
    "TenantMember".*
FROM
    "TenantMember"
JOIN
    "Tenant" ON "TenantMember"."tenantId" = "Tenant"."id"
WHERE
    "TenantMember"."userId" = @userId::uuid
    AND shard_member_active("TenantMember".id)
    AND "Tenant"."deletedAt" IS NULL;

-- name: CreateUserSession :one
INSERT INTO "UserSession" (
    "id",
    "expiresAt",
    "userId",
    "data"
) VALUES (
    @id::uuid,
    @expiresAt::timestamp,
    sqlc.narg('userId')::uuid,
    @data::jsonb
) RETURNING *;

-- name: UpdateUserSession :one
UPDATE
    "UserSession"
SET
    "userId" = COALESCE(sqlc.narg('userId')::uuid, "userId"),
    "data" = COALESCE(sqlc.narg('data')::jsonb, "data")
WHERE
    "id" = @id::uuid
RETURNING *;

-- name: GetUserSession :one
SELECT
    *
FROM
    "UserSession"
WHERE
    "id" = @id::uuid;

-- name: DeleteUserSession :one
DELETE FROM
    "UserSession"
WHERE
    "id" = @id::uuid
RETURNING *;

-- name: DeleteUserSessionsByUserId :many
DELETE FROM
    "UserSession"
WHERE
    "userId" = @userId::uuid
    AND (
        sqlc.narg('exceptId')::uuid IS NULL
        OR "id" != sqlc.narg('exceptId')::uuid
    )
RETURNING *;

-- name: CleanupUserSessions :execresult
WITH sessions_to_delete AS (
    SELECT "id"
    FROM "UserSession"
    WHERE
        "expiresAt" < NOW()
        OR (
          "userId" IS NULL
          AND "createdAt" < NOW() - INTERVAL '24 hours'
        )
    ORDER BY "createdAt" ASC
    LIMIT @batchSize::int
    FOR UPDATE SKIP LOCKED
)
DELETE FROM "UserSession" AS us
USING sessions_to_delete AS s
WHERE us."id" = s."id";

-- name: GetUserPreference :one
SELECT
    *
FROM
    v1_user_preference
WHERE
    user_id = @userId::uuid;

-- name: UpsertUserPreference :one
INSERT INTO v1_user_preference (
    user_id,
    theme,
    timezone
) VALUES (
    @userId::uuid,
    COALESCE(sqlc.narg('theme')::v1_user_theme, 'system'),
    sqlc.narg('timezone')::text
)
ON CONFLICT (user_id) DO UPDATE SET
    theme = COALESCE(sqlc.narg('theme')::v1_user_theme, v1_user_preference.theme),
    timezone = CASE WHEN @setTimezone::boolean THEN sqlc.narg('timezone')::text ELSE v1_user_preference.timezone END,
    updated_at = CURRENT_TIMESTAMP
RETURNING
    *;
