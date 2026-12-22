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
SELECT u.id, u.email, u."createdAt", u."updatedAt"
FROM "User" u
WHERE u."deletedAt" IS NULL AND EXISTS (
    SELECT FROM "TenantMember" m
    JOIN "Tenant" t ON t.id = m."tenantId"
    WHERE m."userId" = u.id AND t.slug <> 'internal' AND t."deletedAt" IS NULL
)
ORDER BY u.id;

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
JOIN
    "User" u ON u.id = m."userId"
WHERE
    t.slug <> 'internal' AND t."deletedAt" IS NULL AND u."deletedAt" IS NULL
ORDER BY m."id";

-- Serialize first links and retries, including concurrent claims in different tenants.
-- name: LockShardCloudLinks :one
SELECT id FROM shard_identity_write_lock WHERE id AND state = 'bound' FOR UPDATE;

-- name: GetCloudUserForTenant :one
SELECT sqlc.embed(u), cm.cloud_id AS grant_id, cm.active
FROM shard_cloud_user cu
JOIN "User" u ON u.id = cu.local_id
JOIN shard_cloud_member cm ON cm.cloud_user_id = cu.cloud_id
JOIN "TenantMember" m ON m.id = cm.local_id AND m."userId" = u.id AND m."tenantId" = cm.tenant_id
JOIN "Tenant" t ON t.id = cm.tenant_id
WHERE cu.cloud_id = @cloud_id::uuid AND cm.tenant_id = @tenant_id::uuid
    AND t.slug <> 'internal' AND t."deletedAt" IS NULL AND u."deletedAt" IS NULL;

-- name: ActivateShardCloudMember :exec
UPDATE shard_cloud_member SET active = true
WHERE cloud_id = @cloud_id::uuid AND local_id IS NOT NULL AND NOT active;

-- name: GetShardCloudUser :one
SELECT u.* FROM shard_cloud_user cu JOIN "User" u ON u.id = cu.local_id
WHERE cu.cloud_id = @cloud_id::uuid;

-- name: FindShardUsersByEmail :many
SELECT id, "deletedAt" FROM "User"
WHERE lower(btrim(email)) = @email::text
LIMIT 2;

-- name: LinkShardCloudUser :exec
INSERT INTO shard_cloud_user (cloud_id, local_id)
VALUES (@cloud_id::uuid, @local_id::uuid);

-- name: GetShardCloudMember :one
SELECT * FROM shard_cloud_member WHERE cloud_id = @cloud_id::uuid;

-- name: GetShardCloudInviteMember :one
SELECT m.* FROM shard_cloud_member cm
JOIN shard_cloud_user cu ON cu.cloud_id = cm.cloud_user_id
JOIN "TenantMember" m ON m.id = cm.local_id AND m."userId" = cu.local_id AND m."tenantId" = cm.tenant_id
WHERE cm.cloud_id = @cloud_id::uuid AND cm.cloud_user_id = @cloud_user_id::uuid
  AND cm.tenant_id = @tenant_id::uuid;

-- name: RetireOlderShardCloudMember :exec
UPDATE shard_cloud_member SET local_id = NULL
WHERE cloud_user_id = @cloud_user_id::uuid AND tenant_id = @tenant_id::uuid
  AND local_id IS NOT NULL AND granted_at < @granted_at::timestamp;

-- name: GrantShardCloudMember :execrows
WITH granted AS (
    INSERT INTO "TenantMember" (id, "tenantId", "userId", role, "canViewPayloads")
    SELECT gen_random_uuid(), t.id, cu.local_id, @role::"TenantMemberRole", @can_view_payloads::boolean
    FROM "Tenant" t, shard_cloud_user cu
    WHERE t.id = @tenant_id::uuid AND t.slug <> 'internal' AND t."deletedAt" IS NULL
      AND cu.cloud_id = @cloud_user_id::uuid
      AND NOT EXISTS (
          SELECT FROM shard_cloud_member previous
          WHERE previous.tenant_id = t.id AND previous.cloud_user_id = cu.cloud_id
            AND previous.cloud_id <> @cloud_id::uuid AND previous.granted_at >= @granted_at::timestamp
      )
    ON CONFLICT ("tenantId", "userId") DO UPDATE SET
        role = EXCLUDED.role,
        "canViewPayloads" = EXCLUDED."canViewPayloads",
        "updatedAt" = now()
    RETURNING id
)
INSERT INTO shard_cloud_member (cloud_id, local_id, cloud_user_id, tenant_id, granted_at, active)
SELECT @cloud_id::uuid, granted.id, @cloud_user_id::uuid, @tenant_id::uuid, @granted_at::timestamp, @active::boolean FROM granted
ON CONFLICT (cloud_id) DO UPDATE SET local_id = EXCLUDED.local_id, active = EXCLUDED.active
WHERE shard_cloud_member.local_id IS NULL AND @restore::boolean
  AND shard_cloud_member.tenant_id = EXCLUDED.tenant_id
  AND shard_cloud_member.cloud_user_id = EXCLUDED.cloud_user_id;

-- name: SyncUpsertTenantAlertingSettings :one
INSERT INTO "TenantAlertingSettings" ("id", "tenantId")
VALUES (@id::uuid, @tenantId::uuid)
-- Each tenant has one settings row, regardless of the proposed settings ID.
ON CONFLICT ("tenantId") DO UPDATE
SET "tenantId" = EXCLUDED."tenantId"
RETURNING *;
