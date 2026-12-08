-- name: SyncUpsertTenant :one
INSERT INTO "Tenant" (
    "id",
    "createdAt",
    "updatedAt",
    "name",
    "slug",
    "dataRetentionPeriod",
    "version",
    "uiVersion",
    "onboardingData",
    "environment",
    "analyticsOptOut",
    "alertMemberEmails",
    "canUpgradeV1"
) VALUES (
    @id::uuid,
    @createdAt::timestamp,
    @updatedAt::timestamp,
    @name::text,
    @slug::text,
    @dataRetentionPeriod::text,
    @version::"TenantMajorEngineVersion",
    @uiVersion::"TenantMajorUIVersion",
    sqlc.narg('onboardingData')::jsonb,
    sqlc.narg('environment')::"TenantEnvironment",
    @analyticsOptOut::boolean,
    @alertMemberEmails::boolean,
    @canUpgradeV1::boolean
) ON CONFLICT ("id") DO UPDATE SET
    "updatedAt" = @updatedAt::timestamp,
    "name" = @name::text,
    "slug" = @slug::text,
    "dataRetentionPeriod" = @dataRetentionPeriod::text,
    "version" = @version::"TenantMajorEngineVersion",
    "uiVersion" = @uiVersion::"TenantMajorUIVersion",
    "onboardingData" = sqlc.narg('onboardingData')::jsonb,
    "environment" = sqlc.narg('environment')::"TenantEnvironment",
    "analyticsOptOut" = @analyticsOptOut::boolean,
    "alertMemberEmails" = @alertMemberEmails::boolean,
    "canUpgradeV1" = @canUpgradeV1::boolean
RETURNING *;

-- name: SyncUpdateTenant :one
UPDATE "Tenant"
SET
    "updatedAt" = @updatedAt::timestamp,
    "name" = COALESCE(sqlc.narg('name')::text, "name"),
    "analyticsOptOut" = COALESCE(sqlc.narg('analyticsOptOut')::boolean, "analyticsOptOut"),
    "alertMemberEmails" = COALESCE(sqlc.narg('alertMemberEmails')::boolean, "alertMemberEmails"),
    "version" = COALESCE(sqlc.narg('version')::"TenantMajorEngineVersion", "version")
WHERE "id" = @id::uuid
RETURNING *;

-- name: SyncSoftDeleteTenant :exec
UPDATE "Tenant"
SET
    "deletedAt" = @deletedAt::timestamp,
    "slug" = @slug::text
WHERE "id" = @id::uuid;

-- name: SyncListUsers :many
SELECT
    "id",
    "email"
FROM
    "User"
WHERE
    "deletedAt" IS NULL;

-- name: SyncUpsertUser :one
INSERT INTO "User" (
    "id",
    "createdAt",
    "updatedAt",
    "email",
    "emailVerified",
    "name"
) VALUES (
    @id::uuid,
    @createdAt::timestamp,
    @updatedAt::timestamp,
    @email::text,
    @emailVerified::boolean,
    sqlc.narg('name')::text
) ON CONFLICT ("id") DO UPDATE SET
    "updatedAt" = @updatedAt::timestamp,
    "email" = @email::text,
    "emailVerified" = @emailVerified::boolean,
    "name" = sqlc.narg('name')::text
RETURNING *;

-- name: SyncUpsertTenantInvite :one
INSERT INTO "TenantInviteLink" (
    "id",
    "createdAt",
    "updatedAt",
    "tenantId",
    "inviterEmail",
    "inviteeEmail",
    "expires",
    "role",
    "status",
    "canViewPayloads"
) VALUES (
    @id::uuid,
    @createdAt::timestamp,
    @updatedAt::timestamp,
    @tenantId::uuid,
    @inviterEmail::text,
    @inviteeEmail::text,
    @expires::timestamp,
    @role::"TenantMemberRole",
    @status::"InviteLinkStatus",
    COALESCE(sqlc.narg('canViewPayloads')::boolean, true)
) ON CONFLICT ("id") DO UPDATE SET
    "updatedAt" = @updatedAt::timestamp,
    "inviterEmail" = @inviterEmail::text,
    "inviteeEmail" = @inviteeEmail::text,
    "expires" = @expires::timestamp,
    "role" = @role::"TenantMemberRole",
    "status" = @status::"InviteLinkStatus",
    "canViewPayloads" = COALESCE(sqlc.narg('canViewPayloads')::boolean, "TenantInviteLink"."canViewPayloads")
RETURNING *;

-- name: SyncUpdateTenantInvite :one
UPDATE "TenantInviteLink"
SET
    "updatedAt" = @updatedAt::timestamp,
    "status" = COALESCE(sqlc.narg('status')::"InviteLinkStatus", "status"),
    "role" = COALESCE(sqlc.narg('role')::"TenantMemberRole", "role"),
    "canViewPayloads" = COALESCE(sqlc.narg('canViewPayloads')::boolean, "canViewPayloads")
WHERE "id" = @id::uuid
RETURNING *;

-- name: SyncUpsertTenantMember :one
INSERT INTO "TenantMember" (
    "id",
    "createdAt",
    "updatedAt",
    "tenantId",
    "userId",
    "role",
    "canViewPayloads"
) VALUES (
    @id::uuid,
    @createdAt::timestamp,
    @updatedAt::timestamp,
    @tenantId::uuid,
    @userId::uuid,
    @role::"TenantMemberRole",
    COALESCE(sqlc.narg('canViewPayloads')::boolean, true)
) ON CONFLICT ("id") DO UPDATE SET
    "updatedAt" = @updatedAt::timestamp,
    "role" = @role::"TenantMemberRole",
    "canViewPayloads" = COALESCE(sqlc.narg('canViewPayloads')::boolean, "TenantMember"."canViewPayloads")
RETURNING *;

-- name: SyncUpdateTenantMember :one
UPDATE "TenantMember"
SET
    "updatedAt" = @updatedAt::timestamp,
    "role" = @role::"TenantMemberRole",
    "canViewPayloads" = COALESCE(sqlc.narg('canViewPayloads')::boolean, "canViewPayloads")
WHERE "id" = @id::uuid
RETURNING *;

-- name: LockShardIdentity :exec
UPDATE shard_identity_write_lock
SET locked = true
WHERE id = true;

-- name: UnlockShardIdentity :exec
UPDATE shard_identity_write_lock
SET locked = false
WHERE id = true;

-- name: ShardIdentityWritesLocked :one
SELECT locked
FROM shard_identity_write_lock
WHERE id = true;

-- name: ListShardIdentityUsers :many
SELECT
    "id",
    "email",
    "name",
    "createdAt",
    "updatedAt",
    "deletedAt"
FROM
    "User"
ORDER BY "id";

-- name: ListShardIdentityTenants :many
SELECT
    "id",
    "name",
    "slug",
    "createdAt",
    "updatedAt",
    "deletedAt"
FROM
    "Tenant"
WHERE
    slug <> 'internal'
ORDER BY "id";

-- name: ListShardIdentityMembers :many
SELECT
    m."id",
    m."tenantId",
    m."userId",
    m."role",
    m."canViewPayloads",
    m."createdAt",
    m."updatedAt"
FROM
    "TenantMember" m
JOIN
    "Tenant" t ON t."id" = m."tenantId"
WHERE
    t.slug <> 'internal'
ORDER BY m."id";

-- emailVerified is false on insert and left unchanged on conflict. A shard must
-- not adopt or publish that flag through this sync.
-- name: UpsertShardIdentityUser :exec
INSERT INTO "User" (
    "id",
    "createdAt",
    "updatedAt",
    "deletedAt",
    "email",
    "emailVerified",
    "name"
) VALUES (
    @id::uuid,
    @createdAt::timestamp,
    @updatedAt::timestamp,
    sqlc.narg('deletedAt')::timestamp,
    @email::text,
    false,
    sqlc.narg('name')::text
) ON CONFLICT ("id") DO UPDATE SET
    "createdAt" = EXCLUDED."createdAt",
    "updatedAt" = EXCLUDED."updatedAt",
    "deletedAt" = EXCLUDED."deletedAt",
    "email" = EXCLUDED."email",
    "name" = EXCLUDED."name";

-- name: UpsertShardIdentityTenant :exec
INSERT INTO "Tenant" (
    "id",
    "createdAt",
    "updatedAt",
    "deletedAt",
    "name",
    "slug"
) VALUES (
    @id::uuid,
    @createdAt::timestamp,
    @updatedAt::timestamp,
    sqlc.narg('deletedAt')::timestamp,
    @name::text,
    @slug::text
) ON CONFLICT ("id") DO UPDATE SET
    "createdAt" = EXCLUDED."createdAt",
    "updatedAt" = EXCLUDED."updatedAt",
    "deletedAt" = EXCLUDED."deletedAt",
    "name" = EXCLUDED."name",
    "slug" = EXCLUDED."slug";

-- tenantId and userId stay as inserted. A member id that moves to another
-- tenant or user is a conflict and never an update.
-- name: UpsertShardIdentityMember :exec
INSERT INTO "TenantMember" (
    "id",
    "createdAt",
    "updatedAt",
    "tenantId",
    "userId",
    "role",
    "canViewPayloads"
) VALUES (
    @id::uuid,
    @createdAt::timestamp,
    @updatedAt::timestamp,
    @tenantId::uuid,
    @userId::uuid,
    @role::"TenantMemberRole",
    @canViewPayloads::boolean
) ON CONFLICT ("id") DO UPDATE SET
    "createdAt" = EXCLUDED."createdAt",
    "updatedAt" = EXCLUDED."updatedAt",
    "role" = EXCLUDED."role",
    "canViewPayloads" = EXCLUDED."canViewPayloads";

-- name: SyncUpsertTenantAlertingSettings :one
INSERT INTO "TenantAlertingSettings" ("id", "tenantId")
VALUES (@id::uuid, @tenantId::uuid)
ON CONFLICT ("id") DO UPDATE
-- dummy update to avoid "ON CONFLICT DO NOTHING" which doesn't return the row
SET "tenantId" = EXCLUDED."tenantId"
RETURNING *;
