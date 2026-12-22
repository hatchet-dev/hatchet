-- +goose Up
-- +goose StatementBegin
-- standalone accepts identity writes. importing holds enrollment_proof and rejects
-- them. bound keeps writes closed after the import commits. A proof is present
-- only while importing.
CREATE TABLE shard_identity_write_lock (
    id boolean PRIMARY KEY DEFAULT true,
    state text NOT NULL DEFAULT 'standalone',
    enrollment_proof text,
    installation_seed_enc text,
    cloud_shard_id uuid,
    exchange_public_keyset text,
    exchange_issuer text,
    exchange_audience text,
    cloud_frontend_url text,
    CONSTRAINT shard_identity_write_lock_singleton CHECK (id),
    CONSTRAINT shard_identity_write_lock_state CHECK (state IN ('standalone', 'importing', 'bound')),
    CONSTRAINT shard_identity_write_lock_proof CHECK ((state = 'importing') = (enrollment_proof IS NOT NULL))
);

INSERT INTO shard_identity_write_lock (id, state) VALUES (true, 'standalone');
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE shard_identity_write_lock;
-- +goose StatementEnd
