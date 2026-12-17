-- +goose Up
-- +goose StatementBegin
CREATE TYPE v1_user_theme AS ENUM ('light', 'dark', 'system');

CREATE TABLE v1_user_preference (
    user_id UUID NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    theme v1_user_theme NOT NULL DEFAULT 'system',
    timezone TEXT NOT NULL DEFAULT 'UTC',
    CONSTRAINT v1_user_preference_pkey PRIMARY KEY (user_id),
    CONSTRAINT v1_user_preference_user_id_fkey FOREIGN KEY (user_id) REFERENCES "User" ("id") ON DELETE CASCADE ON UPDATE CASCADE
);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE v1_user_preference;
DROP TYPE v1_user_theme;
-- +goose StatementEnd
