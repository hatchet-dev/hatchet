-- +goose Up
-- +goose StatementBegin
CREATE TABLE shard_cloud_user (
    cloud_id uuid PRIMARY KEY,
    local_id uuid NOT NULL UNIQUE REFERENCES "User" (id) ON DELETE CASCADE
);

-- A removed member keeps its Cloud ID so an old claim cannot restore access.
CREATE TABLE shard_cloud_member (
    cloud_id uuid PRIMARY KEY,
    local_id uuid UNIQUE REFERENCES "TenantMember" (id) ON DELETE SET NULL,
    granted_at timestamp NOT NULL,
    active boolean NOT NULL,
    cloud_user_id uuid NOT NULL REFERENCES shard_cloud_user (cloud_id) ON DELETE CASCADE,
    tenant_id uuid NOT NULL REFERENCES "Tenant" (id) ON DELETE CASCADE
);

CREATE INDEX shard_cloud_member_user_tenant ON shard_cloud_member (cloud_user_id, tenant_id);

-- Original local memberships stay dormant until Cloud grants access.
CREATE FUNCTION shard_member_active(member_id uuid) RETURNS boolean
LANGUAGE sql STABLE AS $$
    SELECT NOT EXISTS (SELECT FROM shard_identity_write_lock WHERE state = 'bound')
        OR EXISTS (SELECT FROM shard_cloud_member WHERE local_id = member_id AND active)
$$;
-- +goose StatementEnd

-- +goose Down
DROP FUNCTION shard_member_active(uuid);
DROP TABLE shard_cloud_member;
DROP TABLE shard_cloud_user;
