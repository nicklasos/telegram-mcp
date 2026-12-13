-- Chats a Telegram account allows the MCP tools to read. Everything not
-- listed here is hidden. access_hash is stored so a chat can be addressed
-- without looking it up on Telegram (which risks FLOOD_WAIT).

-- +goose Up
-- +goose StatementBegin
CREATE TABLE allowed_chats (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id INTEGER NOT NULL REFERENCES telegram_accounts(id) ON DELETE CASCADE,
    peer_type TEXT NOT NULL CHECK (peer_type IN ('user', 'chat', 'channel')),
    peer_id INTEGER NOT NULL,
    access_hash INTEGER NOT NULL DEFAULT 0,
    kind TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL DEFAULT '',
    username TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE (account_id, peer_type, peer_id)
);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS allowed_chats;
-- +goose StatementEnd
