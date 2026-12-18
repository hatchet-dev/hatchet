-- +goose Up
-- +goose StatementBegin
ALTER TYPE v1_operator_kind ADD VALUE IF NOT EXISTS 'BULK_RUN_ACTIONS';
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
-- +goose StatementEnd
