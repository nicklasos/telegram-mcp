package accounts

import (
	"bytes"
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nicklasos/telegram-mcp/internal/db"
	"github.com/nicklasos/telegram-mcp/internal/secret"
)

func setup(t *testing.T) (*Service, *sql.DB, int64, int64) {
	t.Helper()
	ctx := context.Background()
	conn, err := db.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	box, err := secret.NewBox(bytes.Repeat([]byte{1}, 32))
	require.NoError(t, err)

	q := db.New(conn)
	alice, err := q.CreateUser(ctx, db.CreateUserParams{Username: "alice", PasswordHash: "x"})
	require.NoError(t, err)
	bob, err := q.CreateUser(ctx, db.CreateUserParams{Username: "bob", PasswordHash: "x"})
	require.NoError(t, err)
	return NewService(conn, box), conn, alice.ID, bob.ID
}

func TestLinkFirstIsDefault(t *testing.T) {
	ctx := context.Background()
	s, _, alice, _ := setup(t)

	r1, err := s.Link(ctx, alice, Profile{TgUserID: 100, Username: "alice_tg", DisplayName: "Alice"}, []byte("session-1"))
	require.NoError(t, err)
	assert.True(t, r1.Created)
	assert.True(t, r1.Account.IsDefault)
	assert.Equal(t, "@alice_tg", r1.Account.Label())

	r2, err := s.Link(ctx, alice, Profile{TgUserID: 200, DisplayName: "Alice Work", Phone: "380501234567"}, []byte("session-2"))
	require.NoError(t, err)
	assert.False(t, r2.Account.IsDefault)
	assert.Equal(t, "Alice Work", r2.Account.Label())

	list, err := s.List(ctx, alice)
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, int64(100), list[0].TgUserID, "default first")
}

func TestRelinkUpdatesSessionAndStatus(t *testing.T) {
	ctx := context.Background()
	s, _, alice, bob := setup(t)
	r, err := s.Link(ctx, alice, Profile{TgUserID: 100, Username: "old"}, []byte("old-session"))
	require.NoError(t, err)
	require.NoError(t, s.SetStatus(ctx, r.Account.ID, StatusNeedsRelink, "revoked"))

	r2, err := s.Link(ctx, alice, Profile{TgUserID: 100, Username: "new"}, []byte("new-session"))
	require.NoError(t, err)
	assert.False(t, r2.Created)
	assert.Equal(t, r.Account.ID, r2.Account.ID)

	got, err := s.Get(ctx, alice, r.Account.ID)
	require.NoError(t, err)
	assert.Equal(t, StatusOK, got.Status)
	assert.Equal(t, "new", got.Username)

	data, err := s.Storage(r.Account.ID).LoadSession(ctx)
	require.NoError(t, err)
	assert.Equal(t, "new-session", string(data))

	_, err = s.Link(ctx, bob, Profile{TgUserID: 100}, []byte("bob-session"))
	assert.ErrorContains(t, err, "another user")
}

func TestGetChecksOwner(t *testing.T) {
	ctx := context.Background()
	s, _, alice, bob := setup(t)
	r, err := s.Link(ctx, alice, Profile{TgUserID: 100}, []byte("s"))
	require.NoError(t, err)

	_, err = s.Get(ctx, bob, r.Account.ID)
	assert.ErrorIs(t, err, ErrNotFound)
	assert.ErrorIs(t, s.Delete(ctx, bob, r.Account.ID), ErrNotFound)
	assert.ErrorIs(t, s.SetDefault(ctx, bob, r.Account.ID), ErrNotFound)
}

func TestDeleteMovesDefault(t *testing.T) {
	ctx := context.Background()
	s, _, alice, _ := setup(t)
	first, err := s.Link(ctx, alice, Profile{TgUserID: 100}, []byte("s"))
	require.NoError(t, err)
	second, err := s.Link(ctx, alice, Profile{TgUserID: 200}, []byte("s"))
	require.NoError(t, err)

	require.NoError(t, s.Delete(ctx, alice, first.Account.ID))
	got, err := s.Get(ctx, alice, second.Account.ID)
	require.NoError(t, err)
	assert.True(t, got.IsDefault)

	third, err := s.Link(ctx, alice, Profile{TgUserID: 300}, []byte("s"))
	require.NoError(t, err)
	require.NoError(t, s.SetDefault(ctx, alice, third.Account.ID))
	list, err := s.List(ctx, alice)
	require.NoError(t, err)
	assert.Equal(t, third.Account.ID, list[0].ID)
	assert.False(t, list[1].IsDefault)
}

func TestAllowedChats(t *testing.T) {
	ctx := context.Background()
	s, conn, alice, _ := setup(t)
	r, err := s.Link(ctx, alice, Profile{TgUserID: 100}, []byte("s"))
	require.NoError(t, err)

	chats := []Chat{
		{PeerType: PeerChannel, PeerID: 5, AccessHash: 55, Kind: "supergroup", Title: "Team"},
		{PeerType: PeerUser, PeerID: 7, AccessHash: 77, Kind: "dm", Title: "Dmytro", Username: "dmytro"},
	}
	require.NoError(t, s.SetAllowedChats(ctx, r.Account.ID, chats))
	got, err := s.AllowedChats(ctx, r.Account.ID)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, "user:7", got[0].Ref()) // ordered by title
	assert.Equal(t, int64(77), got[0].AccessHash)

	require.NoError(t, s.SetAllowedChats(ctx, r.Account.ID, chats[:1]))
	n, err := s.CountAllowedChats(ctx, r.Account.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)

	assert.Error(t, s.SetAllowedChats(ctx, r.Account.ID, []Chat{{PeerType: "bogus", PeerID: 1}}))
	n, _ = s.CountAllowedChats(ctx, r.Account.ID)
	assert.Equal(t, int64(1), n, "a failed save changes nothing")

	// Unlinking removes the account's chats too.
	require.NoError(t, s.Delete(ctx, alice, r.Account.ID))
	var left int
	require.NoError(t, conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM allowed_chats").Scan(&left))
	assert.Zero(t, left)
}

func TestSessionStorage(t *testing.T) {
	ctx := context.Background()
	s, conn, alice, _ := setup(t)
	r, err := s.Link(ctx, alice, Profile{TgUserID: 100}, []byte("first"))
	require.NoError(t, err)

	st := s.Storage(r.Account.ID)
	require.NoError(t, st.StoreSession(ctx, []byte("second")))
	data, err := st.LoadSession(ctx)
	require.NoError(t, err)
	assert.Equal(t, "second", string(data))

	var raw []byte
	require.NoError(t, conn.QueryRowContext(ctx, "SELECT session_enc FROM telegram_accounts").Scan(&raw))
	assert.NotContains(t, string(raw), "second", "stored encrypted")

	// Another key cannot read it: the account needs relinking.
	otherBox, err := secret.NewBox(bytes.Repeat([]byte{2}, 32))
	require.NoError(t, err)
	_, err = NewService(conn, otherBox).Storage(r.Account.ID).LoadSession(ctx)
	assert.ErrorIs(t, err, ErrSessionUnreadable)

	// A session copied onto another Telegram account's row does not open.
	r2, err := s.Link(ctx, alice, Profile{TgUserID: 200}, []byte("other"))
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, "UPDATE telegram_accounts SET session_enc = ? WHERE id = ?", raw, r2.Account.ID)
	require.NoError(t, err)
	_, err = s.Storage(r2.Account.ID).LoadSession(ctx)
	assert.ErrorIs(t, err, ErrSessionUnreadable)
}
