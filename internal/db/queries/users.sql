-- name: CreateUser :one
INSERT INTO users (username, password_hash, is_admin) VALUES (?, ?, ?)
RETURNING *;

-- name: CountUsers :one
SELECT COUNT(*) FROM users;

-- name: CountAdmins :one
SELECT COUNT(*) FROM users WHERE is_admin = 1;

-- name: SetUserAdmin :execrows
UPDATE users SET is_admin = ?, updated_at = CURRENT_TIMESTAMP
WHERE username = ?;

-- name: GetUserByUsername :one
SELECT * FROM users WHERE username = ?;

-- name: GetUser :one
SELECT * FROM users WHERE id = ?;

-- name: ListUsers :many
SELECT * FROM users ORDER BY username;

-- name: UpdateUserPassword :execrows
UPDATE users SET password_hash = ?, updated_at = CURRENT_TIMESTAMP
WHERE username = ?;

-- name: DeleteUser :execrows
DELETE FROM users WHERE username = ?;

-- name: CreateWebSession :exec
INSERT INTO web_sessions (token_hash, user_id, csrf_token, expires_at)
VALUES (?, ?, ?, ?);

-- name: GetWebSession :one
SELECT web_sessions.user_id, web_sessions.csrf_token, web_sessions.expires_at, users.username, users.is_admin
FROM web_sessions
JOIN users ON users.id = web_sessions.user_id
WHERE web_sessions.token_hash = ?;

-- name: DeleteWebSession :exec
DELETE FROM web_sessions WHERE token_hash = ?;

-- name: DeleteUserWebSessions :exec
DELETE FROM web_sessions WHERE user_id = ?;

-- name: DeleteExpiredWebSessions :exec
DELETE FROM web_sessions WHERE expires_at < ?;
