-- +goose Up
-- Apps (Claude, ChatGPT, ...) registered through dynamic client registration.
CREATE TABLE oauth_clients (
    id             TEXT    PRIMARY KEY,
    secret_hash    BLOB,               -- NULL for public clients (PKCE only)
    name           TEXT    NOT NULL,
    redirect_uris  TEXT    NOT NULL,   -- JSON array
    created_at     INTEGER NOT NULL    -- unix seconds
);

-- One-time authorization codes, valid for minutes.
CREATE TABLE oauth_codes (
    code_hash       BLOB    PRIMARY KEY,
    client_id       TEXT    NOT NULL REFERENCES oauth_clients (id) ON DELETE CASCADE,
    user_id         INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    redirect_uri    TEXT    NOT NULL,
    code_challenge  TEXT    NOT NULL,
    resource        TEXT    NOT NULL,
    scope           TEXT    NOT NULL,
    expires_at      INTEGER NOT NULL
);

-- A user's permission for one app: "Connected apps" on the web page.
CREATE TABLE oauth_grants (
    id            INTEGER PRIMARY KEY,
    user_id       INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    client_id     TEXT    NOT NULL REFERENCES oauth_clients (id) ON DELETE CASCADE,
    scope         TEXT    NOT NULL,
    created_at    INTEGER NOT NULL,
    last_used_at  INTEGER NOT NULL
);
CREATE INDEX oauth_grants_user_id ON oauth_grants (user_id);

-- Access and refresh tokens, stored as SHA-256 hashes.
CREATE TABLE oauth_tokens (
    token_hash  BLOB    PRIMARY KEY,
    grant_id    INTEGER NOT NULL REFERENCES oauth_grants (id) ON DELETE CASCADE,
    kind        TEXT    NOT NULL CHECK (kind IN ('access', 'refresh')),
    expires_at  INTEGER NOT NULL
);
CREATE INDEX oauth_tokens_grant_id ON oauth_tokens (grant_id);

-- +goose Down
DROP TABLE oauth_tokens;
DROP TABLE oauth_grants;
DROP TABLE oauth_codes;
DROP TABLE oauth_clients;
