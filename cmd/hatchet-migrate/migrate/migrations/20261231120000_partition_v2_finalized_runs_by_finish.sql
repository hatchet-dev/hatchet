-- +goose Up
-- +goose StatementBegin
-- Postgres cannot change a table's partition key in place, so replace the empty table.
-- Attached day partitions are dropped with it and recreated by the schedulers.
SET LOCAL lock_timeout = '5s';

LOCK TABLE v2_finalized_runs;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM v2_finalized_runs) THEN
        RAISE EXCEPTION 'v2_finalized_runs has rows, which replacing it would lose';
    END IF;
END;
$$;

CREATE TABLE v2_finalized_runs_new (LIKE v2_finalized_runs INCLUDING CONSTRAINTS) PARTITION BY RANGE (finalized_at);

DROP TABLE v2_finalized_runs;

ALTER TABLE v2_finalized_runs_new RENAME TO v2_finalized_runs;

ALTER TABLE v2_finalized_runs ADD CONSTRAINT v2_finalized_runs_pkey PRIMARY KEY (id, finalized_at);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
SET LOCAL lock_timeout = '5s';

LOCK TABLE v2_finalized_runs;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM v2_finalized_runs) THEN
        RAISE EXCEPTION 'v2_finalized_runs has rows, which replacing it would lose';
    END IF;
END;
$$;

CREATE TABLE v2_finalized_runs_new (LIKE v2_finalized_runs INCLUDING CONSTRAINTS) PARTITION BY RANGE (id);

DROP TABLE v2_finalized_runs;

ALTER TABLE v2_finalized_runs_new RENAME TO v2_finalized_runs;

ALTER TABLE v2_finalized_runs ADD CONSTRAINT v2_finalized_runs_pkey PRIMARY KEY (id);
-- +goose StatementEnd
