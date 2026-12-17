-- name: CreateOAuthClient :exec
INSERT INTO oauth_clients (id, secret_hash, name, redirect_uris, created_at)
VALUES (?, ?, ?, ?, ?);

-- name: GetOAuthClient :one
SELECT * FROM oauth_clients WHERE id = ?;

-- name: DeleteUnusedOAuthClients :execrows
-- Registered clients nobody connected within the grace period.
DELETE FROM oauth_clients
WHERE oauth_clients.created_at < ?
  AND id NOT IN (SELECT client_id FROM oauth_grants)
  AND id NOT IN (SELECT client_id FROM oauth_codes);

-- name: CreateOAuthCode :exec
INSERT INTO oauth_codes (code_hash, client_id, user_id, redirect_uri, code_challenge, resource, scope, expires_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?);

-- name: TakeOAuthCode :one
-- A code works once: taking it deletes it.
DELETE FROM oauth_codes WHERE code_hash = ? RETURNING *;

-- name: DeleteExpiredOAuthCodes :exec
DELETE FROM oauth_codes WHERE expires_at < ?;

-- name: CreateOAuthGrant :one
INSERT INTO oauth_grants (user_id, client_id, scope, created_at, last_used_at)
VALUES (?, ?, ?, ?, ?)
RETURNING id;

-- name: TouchOAuthGrant :exec
UPDATE oauth_grants SET last_used_at = ? WHERE id = ? AND last_used_at < ?;

-- name: ListOAuthGrants :many
SELECT g.id, g.scope, g.created_at, g.last_used_at, c.name AS client_name, c.redirect_uris
FROM oauth_grants g
JOIN oauth_clients c ON c.id = g.client_id
WHERE g.user_id = ?
ORDER BY g.last_used_at DESC;

-- name: DeleteOAuthGrant :execrows
DELETE FROM oauth_grants WHERE id = ? AND user_id = ?;

-- name: DeleteOAuthGrantByID :exec
DELETE FROM oauth_grants WHERE id = ?;

-- name: DeleteUserOAuthGrants :exec
DELETE FROM oauth_grants WHERE user_id = ?;

-- name: CreateOAuthToken :exec
INSERT INTO oauth_tokens (token_hash, grant_id, kind, expires_at) VALUES (?, ?, ?, ?);

-- name: GetOAuthToken :one
SELECT t.grant_id, t.kind, t.expires_at, g.user_id, g.client_id, g.scope
FROM oauth_tokens t
JOIN oauth_grants g ON g.id = t.grant_id
WHERE t.token_hash = ?;

-- name: DeleteOAuthToken :execrows
DELETE FROM oauth_tokens WHERE token_hash = ?;

-- name: DeleteExpiredOAuthTokens :exec
DELETE FROM oauth_tokens WHERE expires_at < ?;
