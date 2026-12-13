-- name: GetAccountByTgUser :one
SELECT * FROM telegram_accounts WHERE tg_user_id = ?;

-- name: GetAccount :one
SELECT * FROM telegram_accounts WHERE id = ?;

-- name: ListAccountsByUser :many
SELECT * FROM telegram_accounts
WHERE user_id = ?
ORDER BY is_default DESC, display_name, id;

-- name: CountAccountsByUser :one
SELECT COUNT(*) FROM telegram_accounts WHERE user_id = ?;

-- name: CreateAccount :one
INSERT INTO telegram_accounts (
    user_id, tg_user_id, phone, username, display_name, is_default, session_enc
) VALUES (
    sqlc.arg(user_id), sqlc.arg(tg_user_id), sqlc.arg(phone), sqlc.arg(username),
    sqlc.arg(display_name), sqlc.arg(is_default), sqlc.arg(session_enc)
)
RETURNING *;

-- name: UpdateAccountProfile :exec
UPDATE telegram_accounts
SET phone = sqlc.arg(phone),
    username = sqlc.arg(username),
    display_name = sqlc.arg(display_name),
    session_enc = sqlc.arg(session_enc),
    status = 'ok',
    status_reason = '',
    updated_at = CURRENT_TIMESTAMP
WHERE id = sqlc.arg(id);

-- name: GetAccountSession :one
SELECT tg_user_id, session_enc FROM telegram_accounts WHERE id = ?;

-- name: UpdateAccountSession :exec
UPDATE telegram_accounts
SET session_enc = ?, updated_at = CURRENT_TIMESTAMP
WHERE id = ?;

-- name: SetAccountStatus :exec
UPDATE telegram_accounts
SET status = sqlc.arg(status),
    status_reason = sqlc.arg(status_reason),
    updated_at = CURRENT_TIMESTAMP
WHERE id = sqlc.arg(id);

-- name: ClearDefaultAccount :exec
UPDATE telegram_accounts SET is_default = 0 WHERE user_id = ?;

-- name: SetDefaultAccount :execrows
UPDATE telegram_accounts SET is_default = 1 WHERE id = ? AND user_id = ?;

-- name: DeleteAccount :execrows
DELETE FROM telegram_accounts WHERE id = ? AND user_id = ?;

-- name: FirstAccountOfUser :one
SELECT id FROM telegram_accounts WHERE user_id = ? ORDER BY id LIMIT 1;

-- name: ListAllowedChats :many
SELECT * FROM allowed_chats WHERE account_id = ? ORDER BY title;

-- name: CountAllowedChats :one
SELECT COUNT(*) FROM allowed_chats WHERE account_id = ?;

-- name: DeleteAllowedChats :exec
DELETE FROM allowed_chats WHERE account_id = ?;

-- name: InsertAllowedChat :exec
INSERT INTO allowed_chats (account_id, peer_type, peer_id, access_hash, kind, title, username)
VALUES (?, ?, ?, ?, ?, ?, ?);
