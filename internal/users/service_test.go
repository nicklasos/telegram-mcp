package users

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/nicklasos/telegram-mcp/internal/db"
)

func newService(t *testing.T) *Service {
	t.Helper()
	conn, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return NewServiceWithCost(conn, bcrypt.MinCost)
}

func TestCreateAndAuthenticate(t *testing.T) {
	ctx := context.Background()
	s := newService(t)

	u, err := s.Create(ctx, " Nick ", "correct horse battery", false)
	require.NoError(t, err)
	assert.Equal(t, "nick", u.Username)

	_, err = s.Create(ctx, "NICK", "another long password", false)
	assert.ErrorContains(t, err, "already exists")

	got, err := s.Authenticate(ctx, "Nick", "correct horse battery")
	require.NoError(t, err)
	assert.Equal(t, u.ID, got.ID)

	_, err = s.Authenticate(ctx, "nick", "wrong password!!")
	assert.ErrorIs(t, err, ErrBadCredentials)
	_, err = s.Authenticate(ctx, "nobody", "correct horse battery")
	assert.ErrorIs(t, err, ErrBadCredentials)
}

func TestValidation(t *testing.T) {
	ctx := context.Background()
	s := newService(t)
	for _, name := range []string{"", "a", "-nick", "nick name", "ник", "this-name-is-much-too-long-for-a-user"} {
		_, err := s.Create(ctx, name, "long enough password", false)
		assert.Error(t, err, name)
	}
	_, err := s.Create(ctx, "nick", "short", false)
	assert.ErrorContains(t, err, "at least")
}

func TestSessions(t *testing.T) {
	ctx := context.Background()
	s := newService(t)
	u, err := s.Create(ctx, "nick", "correct horse battery", false)
	require.NoError(t, err)

	token, err := s.CreateSession(ctx, u.ID)
	require.NoError(t, err)
	sess, err := s.SessionFor(ctx, token)
	require.NoError(t, err)
	assert.Equal(t, u.ID, sess.UserID)
	assert.Equal(t, "nick", sess.Username)
	assert.NotEmpty(t, sess.CSRFToken)

	_, err = s.SessionFor(ctx, "")
	assert.ErrorIs(t, err, ErrNoSession)
	_, err = s.SessionFor(ctx, "made-up")
	assert.ErrorIs(t, err, ErrNoSession)

	require.NoError(t, s.DeleteSession(ctx, token))
	_, err = s.SessionFor(ctx, token)
	assert.ErrorIs(t, err, ErrNoSession)
}

func TestSessionExpires(t *testing.T) {
	ctx := context.Background()
	s := newService(t)
	u, err := s.Create(ctx, "nick", "correct horse battery", false)
	require.NoError(t, err)
	token, err := s.CreateSession(ctx, u.ID)
	require.NoError(t, err)

	s.now = func() time.Time { return time.Now().Add(sessionTTL + time.Hour) }
	_, err = s.SessionFor(ctx, token)
	assert.ErrorIs(t, err, ErrNoSession)
}

func TestSetPasswordLogsOut(t *testing.T) {
	ctx := context.Background()
	s := newService(t)
	u, err := s.Create(ctx, "nick", "correct horse battery", false)
	require.NoError(t, err)
	token, err := s.CreateSession(ctx, u.ID)
	require.NoError(t, err)

	require.NoError(t, s.SetPassword(ctx, "nick", "a brand new password"))
	_, err = s.SessionFor(ctx, token)
	assert.ErrorIs(t, err, ErrNoSession)
	_, err = s.Authenticate(ctx, "nick", "correct horse battery")
	assert.ErrorIs(t, err, ErrBadCredentials)
	_, err = s.Authenticate(ctx, "nick", "a brand new password")
	assert.NoError(t, err)

	assert.ErrorIs(t, s.SetPassword(ctx, "nobody", "a brand new password"), ErrNotFound)
}

func TestDelete(t *testing.T) {
	ctx := context.Background()
	s := newService(t)
	u, err := s.Create(ctx, "nick", "correct horse battery", false)
	require.NoError(t, err)
	token, err := s.CreateSession(ctx, u.ID)
	require.NoError(t, err)

	require.NoError(t, s.Delete(ctx, "nick"))
	_, err = s.SessionFor(ctx, token)
	assert.ErrorIs(t, err, ErrNoSession)
	assert.ErrorIs(t, s.Delete(ctx, "nick"), ErrNotFound)

	list, err := s.List(ctx)
	require.NoError(t, err)
	assert.Empty(t, list)
}

func TestAdmins(t *testing.T) {
	ctx := context.Background()
	s := newService(t)

	root, err := s.Create(ctx, "root", "correct horse battery", true)
	require.NoError(t, err)
	assert.True(t, root.IsAdmin)
	_, err = s.Create(ctx, "nick", "correct horse battery", false)
	require.NoError(t, err)

	token, err := s.CreateSession(ctx, root.ID)
	require.NoError(t, err)
	sess, err := s.SessionFor(ctx, token)
	require.NoError(t, err)
	assert.True(t, sess.IsAdmin)

	// The only admin cannot be demoted or deleted.
	assert.ErrorIs(t, s.SetAdmin(ctx, "root", false), ErrLastAdmin)
	assert.ErrorIs(t, s.CheckDelete(ctx, "root"), ErrLastAdmin)
	assert.ErrorIs(t, s.Delete(ctx, "root"), ErrLastAdmin)
	assert.NoError(t, s.CheckDelete(ctx, "nick"))
	assert.ErrorIs(t, s.CheckDelete(ctx, "nobody"), ErrNotFound)
	assert.ErrorIs(t, s.SetAdmin(ctx, "nobody", true), ErrNotFound)

	// With a second admin, either can go.
	require.NoError(t, s.SetAdmin(ctx, "NICK", true))
	require.NoError(t, s.SetAdmin(ctx, "root", false))
	u, err := s.Get(ctx, "root")
	require.NoError(t, err)
	assert.False(t, u.IsAdmin)
	assert.ErrorIs(t, s.Delete(ctx, "nick"), ErrLastAdmin)
	require.NoError(t, s.Delete(ctx, "root"))
}

func TestCreateFirstAdmin(t *testing.T) {
	ctx := context.Background()
	s := newService(t)

	has, err := s.HasUsers(ctx)
	require.NoError(t, err)
	assert.False(t, has)

	_, err = s.CreateFirstAdmin(ctx, "x", "correct horse battery")
	assert.ErrorContains(t, err, "username must")

	u, err := s.CreateFirstAdmin(ctx, "root", "correct horse battery")
	require.NoError(t, err)
	assert.True(t, u.IsAdmin)

	_, err = s.CreateFirstAdmin(ctx, "second", "correct horse battery")
	assert.ErrorIs(t, err, ErrSetupDone)
	list, err := s.List(ctx)
	require.NoError(t, err)
	assert.Len(t, list, 1)
}
