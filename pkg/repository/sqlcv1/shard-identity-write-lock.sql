-- sqlc does not read goose migrations. The table is created by
-- 20261208160000_shard_identity_write_lock.sql.
CREATE TABLE shard_identity_write_lock (
    id boolean PRIMARY KEY DEFAULT true,
    locked boolean NOT NULL DEFAULT false,
    CONSTRAINT shard_identity_write_lock_singleton CHECK (id)
);
