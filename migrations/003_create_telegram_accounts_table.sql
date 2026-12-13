-- Telegram accounts linked to a user. The MTProto session (full access to the
-- account) is AES-GCM encrypted. Rows are deleted for real on unlink.

-- +goose Up
-- +goose StatementBegin
CREATE TABLE telegram_accounts (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    tg_user_id INTEGER NOT NULL UNIQUE,
    phone TEXT NOT NULL DEFAULT '',
    username TEXT NOT NULL DEFAULT '',
    display_name TEXT NOT NULL DEFAULT '',
    is_default INTEGER NOT NULL DEFAULT 0,
    session_enc BLOB NOT NULL,
    status TEXT NOT NULL DEFAULT 'ok',
    status_reason TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX telegram_accounts_user ON telegram_accounts (user_id);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE UNIQUE INDEX telegram_accounts_one_default ON telegram_accounts (user_id) WHERE is_default = 1;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS telegram_accounts;
-- +goose StatementEnd
