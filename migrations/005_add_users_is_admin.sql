-- Admins manage users on the web page. The oldest existing user becomes an
-- admin so a server that already has users keeps someone who can manage them.

-- +goose Up
-- +goose StatementBegin
ALTER TABLE users ADD COLUMN is_admin INTEGER NOT NULL DEFAULT 0;
-- +goose StatementEnd

-- +goose StatementBegin
UPDATE users SET is_admin = 1 WHERE id = (SELECT MIN(id) FROM users);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE users DROP COLUMN is_admin;
-- +goose StatementEnd
