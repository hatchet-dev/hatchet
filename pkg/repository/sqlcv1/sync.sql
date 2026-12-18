-- name: SyncCreateTenant :execrows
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
) ON CONFLICT ("id") DO NOTHING;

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

-- The lock is one row. standalone accepts identity writes. importing holds
-- enrollment_proof and rejects them. bound keeps writes closed after the import
-- commits. A proof is present only while importing.

-- name: LockShardIdentity :execrows
-- A retry may resume its own attempt, never replace an uncertain import.
UPDATE shard_identity_write_lock
SET state = 'importing',
    enrollment_proof = @enrollmentProof::text
WHERE id = true
  AND (state = 'standalone' OR (state = 'importing' AND enrollment_proof = @enrollmentProof::text));

-- name: GetCloudInstallation :one
SELECT state, installation_seed_enc, enrollment_proof,
       exchange_public_keyset, exchange_issuer, exchange_audience, cloud_frontend_url
FROM shard_identity_write_lock WHERE id = true;

-- name: InitializeCloudInstallation :exec
UPDATE shard_identity_write_lock SET installation_seed_enc = @seed::text
WHERE id = true AND state = 'standalone' AND installation_seed_enc IS NULL;

-- name: BindCloudInstallation :execrows
UPDATE shard_identity_write_lock
SET state = 'bound', enrollment_proof = NULL,
    cloud_shard_id = @shard_id::uuid,
    exchange_public_keyset = @public_keyset::text,
    exchange_issuer = @issuer::text,
    exchange_audience = @audience::text,
    cloud_frontend_url = @frontend_url::text
WHERE id = true AND state = 'importing' AND enrollment_proof = @attempt::text;

-- name: UnlockShardIdentity :execrows
-- Clears the lock only when this proof is the one importing.
UPDATE shard_identity_write_lock
SET state = 'standalone',
    enrollment_proof = NULL
WHERE id = true
  AND state = 'importing'
  AND enrollment_proof = @enrollmentProof::text;

-- name: RetainShardIdentityLock :execrows
-- Commits this import. A row that is already bound stays bound.
UPDATE shard_identity_write_lock
SET state = 'bound',
    enrollment_proof = NULL
WHERE id = true
  AND (
    (state = 'importing' AND enrollment_proof = @enrollmentProof::text)
    OR state = 'bound'
  );

-- name: GetShardEnrollmentProof :one
SELECT enrollment_proof
FROM shard_identity_write_lock
WHERE id = true
  AND state = 'importing';

-- name: ShardIdentityWritesLocked :one
SELECT state <> 'standalone' AS locked
FROM shard_identity_write_lock
WHERE id = true;

-- name: ShardIdentityWriteLockForShare :one
-- Held to the end of the caller's transaction so LockShardIdentity waits for
-- an identity write that has already started.
SELECT state <> 'standalone' AS locked
FROM shard_identity_write_lock
WHERE id = true
FOR SHARE;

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

-- name: GetShardIdentityUserIDByEmail :one
SELECT id
FROM "User"
WHERE email = @email::text;

-- name: GetShardIdentityUserEmail :one
SELECT email
FROM "User"
WHERE id = @id::uuid;

-- emailVerified starts false. An apply keeps a verification when the email
-- stays, and clears it when the email changes.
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
    "emailVerified" = "User"."emailVerified" AND "User"."email" = EXCLUDED."email",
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
-- name: UpsertShardIdentityMember :execrows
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
    "canViewPayloads" = EXCLUDED."canViewPayloads"
WHERE "TenantMember"."tenantId" = EXCLUDED."tenantId"
  AND "TenantMember"."userId" = EXCLUDED."userId";

-- name: SyncUpsertTenantAlertingSettings :one
INSERT INTO "TenantAlertingSettings" ("id", "tenantId")
VALUES (@id::uuid, @tenantId::uuid)
-- Each tenant has one settings row, regardless of the proposed settings ID.
ON CONFLICT ("tenantId") DO UPDATE
SET "tenantId" = EXCLUDED."tenantId"
RETURNING *;
