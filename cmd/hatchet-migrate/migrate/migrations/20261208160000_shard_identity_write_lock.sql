-- +goose Up
-- +goose StatementBegin
CREATE TABLE shard_identity_write_lock (
    id boolean PRIMARY KEY DEFAULT true,
    locked boolean NOT NULL DEFAULT false,
    CONSTRAINT shard_identity_write_lock_singleton CHECK (id)
);

INSERT INTO shard_identity_write_lock (id, locked) VALUES (true, false);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE shard_identity_write_lock;
-- +goose StatementEnd
