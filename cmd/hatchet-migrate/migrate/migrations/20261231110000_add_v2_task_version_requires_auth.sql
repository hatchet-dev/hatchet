-- +goose Up
-- +goose StatementBegin
SET LOCAL lock_timeout = '5s';

ALTER TABLE v2_task_version ADD COLUMN requires_auth boolean NOT NULL DEFAULT false;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
SET LOCAL lock_timeout = '5s';

ALTER TABLE v2_task_version DROP COLUMN requires_auth;
-- +goose StatementEnd
