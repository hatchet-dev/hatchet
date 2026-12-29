-- name: UpsertTenant :exec
INSERT INTO v2_tenant (
    id,
    created_at,
    updated_at,
    deleted_at,
    name,
    slug,
    analytics_opt_out,
    alert_member_emails
) VALUES (
    @id::uuid,
    @created_at::timestamptz,
    @updated_at::timestamptz,
    sqlc.narg('deleted_at')::timestamptz,
    @name::text,
    @slug::text,
    @analytics_opt_out::boolean,
    @alert_member_emails::boolean
) ON CONFLICT (id) DO UPDATE SET
    updated_at = EXCLUDED.updated_at,
    deleted_at = EXCLUDED.deleted_at,
    name = EXCLUDED.name,
    slug = EXCLUDED.slug,
    analytics_opt_out = EXCLUDED.analytics_opt_out,
    alert_member_emails = EXCLUDED.alert_member_emails;

-- name: GetTenant :one
SELECT
    *
FROM
    v2_tenant
WHERE
    id = @id::uuid
    AND deleted_at IS NULL;

-- name: TenantTableExists :one
SELECT (to_regclass('v2_tenant') IS NOT NULL)::boolean AS table_exists;

-- name: ListTenantIDs :many
SELECT
    id
FROM
    v2_tenant;

-- name: AssignNamespace :one
SELECT
    v2_assign_namespace(@tenant_id::uuid, @namespace::text)::smallint AS partition_id;

-- name: UpsertUser :exec
INSERT INTO v2_user (
    id,
    created_at,
    updated_at,
    deleted_at,
    email,
    email_verified,
    name
) VALUES (
    @id::uuid,
    @created_at::timestamptz,
    @updated_at::timestamptz,
    sqlc.narg('deleted_at')::timestamptz,
    @email::text,
    @email_verified::boolean,
    sqlc.narg('name')::text
) ON CONFLICT (id) DO UPDATE SET
    updated_at = EXCLUDED.updated_at,
    deleted_at = EXCLUDED.deleted_at,
    email = EXCLUDED.email,
    email_verified = EXCLUDED.email_verified,
    name = EXCLUDED.name;

-- name: UpsertTenantMember :exec
INSERT INTO v2_tenant_member (
    id,
    created_at,
    updated_at,
    tenant_id,
    user_id,
    role,
    can_view_payloads
) VALUES (
    @id::uuid,
    @created_at::timestamptz,
    @updated_at::timestamptz,
    @tenant_id::uuid,
    @user_id::uuid,
    @role::v2_tenant_member_role,
    @can_view_payloads::boolean
) ON CONFLICT (id) DO UPDATE SET
    updated_at = EXCLUDED.updated_at,
    role = EXCLUDED.role,
    can_view_payloads = EXCLUDED.can_view_payloads;

-- name: UpsertAPIToken :exec
INSERT INTO v2_api_token (
    id,
    created_at,
    updated_at,
    expires_at,
    revoked,
    name,
    tenant_id,
    next_alert_at,
    internal,
    read_only
) VALUES (
    @id::uuid,
    @created_at::timestamptz,
    @updated_at::timestamptz,
    sqlc.narg('expires_at')::timestamptz,
    @revoked::boolean,
    sqlc.narg('name')::text,
    @tenant_id::uuid,
    sqlc.narg('next_alert_at')::timestamptz,
    @internal::boolean,
    @read_only::boolean
) ON CONFLICT (id) DO UPDATE SET
    updated_at = EXCLUDED.updated_at,
    expires_at = EXCLUDED.expires_at,
    revoked = EXCLUDED.revoked,
    name = EXCLUDED.name,
    next_alert_at = EXCLUDED.next_alert_at,
    internal = EXCLUDED.internal,
    read_only = EXCLUDED.read_only;

-- name: GetAPIToken :one
SELECT
    *
FROM
    v2_api_token
WHERE
    id = @id::uuid;

-- name: DeleteTenantMembersExcept :exec
DELETE FROM v2_tenant_member
WHERE tenant_id = @tenant_id::uuid AND NOT (id = ANY(@ids::uuid[]));

-- name: DeleteAPITokensExcept :exec
DELETE FROM v2_api_token
WHERE tenant_id = @tenant_id::uuid AND NOT (id = ANY(@ids::uuid[]));
