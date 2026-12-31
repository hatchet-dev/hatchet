-- +goose Up
-- +goose StatementBegin
CREATE FUNCTION sync_tenant_to_v2() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        INSERT INTO v2_tenant (id, created_at, updated_at, deleted_at, name, slug, analytics_opt_out, alert_member_emails)
        VALUES (NEW."id", NEW."createdAt" AT TIME ZONE 'UTC', NEW."updatedAt" AT TIME ZONE 'UTC', NEW."deletedAt" AT TIME ZONE 'UTC', NEW."name", NEW."slug", NEW."analyticsOptOut", NEW."alertMemberEmails");
    ELSIF TG_OP = 'UPDATE' THEN
        UPDATE v2_tenant
        SET id = NEW."id",
            created_at = NEW."createdAt" AT TIME ZONE 'UTC',
            updated_at = NEW."updatedAt" AT TIME ZONE 'UTC',
            deleted_at = NEW."deletedAt" AT TIME ZONE 'UTC',
            name = NEW."name",
            slug = NEW."slug",
            analytics_opt_out = NEW."analyticsOptOut",
            alert_member_emails = NEW."alertMemberEmails"
        WHERE id = OLD."id";
    ELSE
        DELETE FROM v2_tenant WHERE id = OLD."id";
    END IF;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'v2_tenant has no row with id %', OLD."id";
    END IF;

    RETURN NULL;
END;
$$;

CREATE FUNCTION sync_user_to_v2() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        INSERT INTO v2_user (id, created_at, updated_at, deleted_at, email, email_verified, name)
        VALUES (NEW."id", NEW."createdAt" AT TIME ZONE 'UTC', NEW."updatedAt" AT TIME ZONE 'UTC', NEW."deletedAt" AT TIME ZONE 'UTC', NEW."email", NEW."emailVerified", NEW."name");
    ELSIF TG_OP = 'UPDATE' THEN
        UPDATE v2_user
        SET id = NEW."id",
            created_at = NEW."createdAt" AT TIME ZONE 'UTC',
            updated_at = NEW."updatedAt" AT TIME ZONE 'UTC',
            deleted_at = NEW."deletedAt" AT TIME ZONE 'UTC',
            email = NEW."email",
            email_verified = NEW."emailVerified",
            name = NEW."name"
        WHERE id = OLD."id";
    ELSE
        DELETE FROM v2_user WHERE id = OLD."id";
    END IF;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'v2_user has no row with id %', OLD."id";
    END IF;

    RETURN NULL;
END;
$$;

CREATE FUNCTION sync_tenant_member_to_v2() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        INSERT INTO v2_tenant_member (id, created_at, updated_at, tenant_id, user_id, role, can_view_payloads)
        VALUES (NEW."id", NEW."createdAt" AT TIME ZONE 'UTC', NEW."updatedAt" AT TIME ZONE 'UTC', NEW."tenantId", NEW."userId", NEW."role"::text::v2_tenant_member_role, NEW."canViewPayloads");
    ELSIF TG_OP = 'UPDATE' THEN
        UPDATE v2_tenant_member
        SET id = NEW."id",
            created_at = NEW."createdAt" AT TIME ZONE 'UTC',
            updated_at = NEW."updatedAt" AT TIME ZONE 'UTC',
            tenant_id = NEW."tenantId",
            user_id = NEW."userId",
            role = NEW."role"::text::v2_tenant_member_role,
            can_view_payloads = NEW."canViewPayloads"
        WHERE id = OLD."id";
    ELSE
        DELETE FROM v2_tenant_member WHERE id = OLD."id";
    END IF;

    -- On delete, the row can already be gone: v2_tenant and v2_user cascade to it.
    IF NOT FOUND AND TG_OP = 'UPDATE' THEN
        RAISE EXCEPTION 'v2_tenant_member has no row with id %', OLD."id";
    END IF;

    RETURN NULL;
END;
$$;

-- Creating the triggers blocks writes to the v1 tables until the commit, so the copy below misses nothing.
SET LOCAL lock_timeout = '5s';

-- Only the copied columns: the engine updates the partition columns often.
CREATE TRIGGER sync_to_v2
AFTER INSERT OR DELETE OR UPDATE OF "id", "createdAt", "updatedAt", "deletedAt", "name", "slug", "analyticsOptOut", "alertMemberEmails" ON "Tenant"
FOR EACH ROW EXECUTE FUNCTION sync_tenant_to_v2();

CREATE TRIGGER sync_to_v2
AFTER INSERT OR DELETE OR UPDATE ON "User"
FOR EACH ROW EXECUTE FUNCTION sync_user_to_v2();

CREATE TRIGGER sync_to_v2
AFTER INSERT OR DELETE OR UPDATE ON "TenantMember"
FOR EACH ROW EXECUTE FUNCTION sync_tenant_member_to_v2();

INSERT INTO v2_tenant (id, created_at, updated_at, deleted_at, name, slug, analytics_opt_out, alert_member_emails)
SELECT "id", "createdAt" AT TIME ZONE 'UTC', "updatedAt" AT TIME ZONE 'UTC', "deletedAt" AT TIME ZONE 'UTC', "name", "slug", "analyticsOptOut", "alertMemberEmails"
FROM "Tenant";

INSERT INTO v2_user (id, created_at, updated_at, deleted_at, email, email_verified, name)
SELECT "id", "createdAt" AT TIME ZONE 'UTC', "updatedAt" AT TIME ZONE 'UTC', "deletedAt" AT TIME ZONE 'UTC', "email", "emailVerified", "name"
FROM "User";

INSERT INTO v2_tenant_member (id, created_at, updated_at, tenant_id, user_id, role, can_view_payloads)
SELECT "id", "createdAt" AT TIME ZONE 'UTC', "updatedAt" AT TIME ZONE 'UTC', "tenantId", "userId", "role"::text::v2_tenant_member_role, "canViewPayloads"
FROM "TenantMember";

-- Rejects direct writes to the copies. The v1 sync triggers write at a trigger depth above 0.
CREATE FUNCTION v2_refuse_direct_account_write() RETURNS trigger
    LANGUAGE plpgsql AS
$$
BEGIN
    RAISE EXCEPTION '% is a copy of the v1 table; write to that one instead', TG_TABLE_NAME;
END;
$$;

CREATE TRIGGER v2_tenant_refuse_direct_write
    BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON v2_tenant
    FOR EACH STATEMENT WHEN (pg_trigger_depth() = 0) EXECUTE FUNCTION v2_refuse_direct_account_write();

CREATE TRIGGER v2_user_refuse_direct_write
    BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON v2_user
    FOR EACH STATEMENT WHEN (pg_trigger_depth() = 0) EXECUTE FUNCTION v2_refuse_direct_account_write();

CREATE TRIGGER v2_tenant_member_refuse_direct_write
    BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON v2_tenant_member
    FOR EACH STATEMENT WHEN (pg_trigger_depth() = 0) EXECUTE FUNCTION v2_refuse_direct_account_write();
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TRIGGER sync_to_v2 ON "Tenant";
DROP TRIGGER sync_to_v2 ON "User";
DROP TRIGGER sync_to_v2 ON "TenantMember";
DROP FUNCTION sync_tenant_to_v2();
DROP FUNCTION sync_user_to_v2();
DROP FUNCTION sync_tenant_member_to_v2();

DROP FUNCTION v2_refuse_direct_account_write() CASCADE;

DELETE FROM v2_tenant_member;
DELETE FROM v2_user;
DELETE FROM v2_tenant;
-- +goose StatementEnd
