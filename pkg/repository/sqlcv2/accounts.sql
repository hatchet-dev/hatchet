-- name: UpsertTenant :exec
INSERT INTO v2_tenant (
    id,
    created_at,
    updated_at,
    deleted_at,
    ui_version,
    name,
    slug,
    analytics_opt_out,
    alert_member_emails,
    data_retention_period,
    onboarding_data,
    environment
) VALUES (
    @id::uuid,
    @created_at::timestamptz,
    @updated_at::timestamptz,
    sqlc.narg('deleted_at')::timestamptz,
    @ui_version::v2_tenant_major_ui_version,
    @name::text,
    @slug::text,
    @analytics_opt_out::boolean,
    @alert_member_emails::boolean,
    @data_retention_period::text,
    sqlc.narg('onboarding_data')::jsonb,
    sqlc.narg('environment')::v2_tenant_environment
) ON CONFLICT (id) DO UPDATE SET
    updated_at = EXCLUDED.updated_at,
    deleted_at = EXCLUDED.deleted_at,
    ui_version = EXCLUDED.ui_version,
    name = EXCLUDED.name,
    slug = EXCLUDED.slug,
    analytics_opt_out = EXCLUDED.analytics_opt_out,
    alert_member_emails = EXCLUDED.alert_member_emails,
    data_retention_period = EXCLUDED.data_retention_period,
    onboarding_data = EXCLUDED.onboarding_data,
    environment = EXCLUDED.environment;

-- name: GetTenant :one
SELECT
    *
FROM
    v2_tenant
WHERE
    id = @id::uuid
    AND deleted_at IS NULL;

-- name: ListTenantIDs :many
SELECT
    id
FROM
    v2_tenant;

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
