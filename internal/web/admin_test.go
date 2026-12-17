package web

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nicklasos/telegram-mcp/internal/users"
)

func TestSetup(t *testing.T) {
	e := newEnv(t)
	b := e.anon()

	rec := b.get("/login")
	assert.Equal(t, http.StatusSeeOther, rec.Code)
	assert.Equal(t, "/setup", rec.Header().Get("Location"))

	body := b.get("/setup").Body.String()
	assert.Contains(t, body, "user create NAME --admin")
	assert.NotContains(t, body, `name="password2"`, "no form without the token")
	assert.NotContains(t, b.get("/setup?token=wrong").Body.String(), `name="password2"`)
	assert.Contains(t, b.get("/setup?token="+setupToken).Body.String(), `name="password2"`)

	form := url.Values{"token": {setupToken}, "username": {"root"}, "password": {password}, "password2": {password}}
	bad := url.Values{"token": {"wrong"}, "username": {"root"}, "password": {password}, "password2": {password}}
	rec = b.post("/setup", bad)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	mismatch := url.Values{"token": {setupToken}, "username": {"root"}, "password": {password}, "password2": {"something else!"}}
	rec = b.post("/setup", mismatch)
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	assert.Contains(t, rec.Body.String(), "do not match")
	assert.Contains(t, rec.Body.String(), `value="root"`, "keeps what was typed")

	shortPw := url.Values{"token": {setupToken}, "username": {"root"}, "password": {"short"}, "password2": {"short"}}
	assert.Contains(t, b.post("/setup", shortPw).Body.String(), "Password must be at least 10 characters")

	rec = b.post("/setup", form)
	require.Equal(t, http.StatusSeeOther, rec.Code)
	assert.Equal(t, "/accounts", rec.Header().Get("Location"))
	require.NotNil(t, b.cookies[sessionCookie], "logged in right away")
	body = b.get("/accounts").Body.String()
	assert.Contains(t, body, "You are the admin")
	assert.Contains(t, body, `href="/admin/users"`)

	u, err := e.users.Get(context.Background(), "root")
	require.NoError(t, err)
	assert.True(t, u.IsAdmin)

	// Once there is a user, setup is closed, even with the token.
	other := e.anon()
	assert.Equal(t, "/login", other.get("/setup?token="+setupToken).Header().Get("Location"))
	form.Set("username", "intruder")
	rec = other.post("/setup", form)
	assert.Equal(t, "/login", rec.Header().Get("Location"))
	_, err = e.users.Get(context.Background(), "intruder")
	assert.ErrorIs(t, err, users.ErrNotFound)
}

func TestSetupRateLimited(t *testing.T) {
	e := newEnv(t)
	b := e.anon()
	bad := url.Values{"token": {"wrong"}, "username": {"root"}, "password": {password}, "password2": {password}}
	for range 10 {
		b.post("/setup", bad)
	}
	bad.Set("token", setupToken)
	assert.Equal(t, http.StatusTooManyRequests, b.post("/setup", bad).Code)
}

func TestUsersPageIsForAdmins(t *testing.T) {
	e := newEnv(t)
	e.admin("root")
	nick := e.user("nick")

	assert.Equal(t, http.StatusForbidden, nick.get("/admin/users").Code)
	assert.Equal(t, http.StatusForbidden, nick.post("/admin/users", url.Values{"username": {"evil"}, "password": {password}, "admin": {"on"}}).Code)
	assert.Equal(t, http.StatusForbidden, nick.post("/admin/users/nick/admin", url.Values{"admin": {"on"}}).Code)
	assert.Equal(t, http.StatusForbidden, nick.post("/admin/users/root/delete", nil).Code)
	assert.NotContains(t, nick.get("/accounts").Body.String(), `href="/admin/users"`)

	_, err := e.users.Get(context.Background(), "evil")
	assert.ErrorIs(t, err, users.ErrNotFound)
	u, _ := e.users.Get(context.Background(), "nick")
	assert.False(t, u.IsAdmin)
}

func TestAdminManagesUsers(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	root := e.admin("root")

	rec := root.post("/admin/users", url.Values{"username": {"Anna"}, "password": {password}, "admin": {"on"}})
	assert.Equal(t, http.StatusSeeOther, rec.Code)
	root.post("/admin/users", url.Values{"username": {"bob"}, "password": {password}})
	body := root.get("/admin/users").Body.String()
	assert.Contains(t, body, "Created user bob")
	assert.Contains(t, body, "<strong>anna</strong>")
	assert.Contains(t, body, "<strong>root</strong> <span class=\"muted\">(you)</span>")

	anna, err := e.users.Get(ctx, "anna")
	require.NoError(t, err)
	assert.True(t, anna.IsAdmin)

	root.post("/admin/users", url.Values{"username": {"bob"}, "password": {password}})
	assert.Contains(t, root.get("/admin/users").Body.String(), "User bob already exists.")
	root.post("/admin/users", url.Values{"username": {"x"}, "password": {password}})
	assert.Contains(t, root.get("/admin/users").Body.String(), "Username must be")

	// Reset bob's password: his browsers are logged out.
	bobToken, err := e.users.CreateSession(ctx, mustGet(t, e, "bob").ID)
	require.NoError(t, err)
	root.post("/admin/users/bob/password", url.Values{"password": {"a brand new password"}})
	_, err = e.users.SessionFor(ctx, bobToken)
	assert.ErrorIs(t, err, users.ErrNoSession)
	_, err = e.users.Authenticate(ctx, "bob", "a brand new password")
	assert.NoError(t, err)

	// Promote and demote.
	root.post("/admin/users/bob/admin", url.Values{"admin": {"on"}})
	assert.True(t, mustGet(t, e, "bob").IsAdmin)
	root.post("/admin/users/bob/admin", nil)
	assert.False(t, mustGet(t, e, "bob").IsAdmin)

	// Admins cannot demote or delete themselves.
	root.post("/admin/users/root/admin", nil)
	assert.Contains(t, root.get("/admin/users").Body.String(), "is you")
	assert.True(t, mustGet(t, e, "root").IsAdmin)
	root.post("/admin/users/root/delete", nil)
	assert.True(t, mustGet(t, e, "root").IsAdmin)

	// Deleting a user logs the server out of their Telegram accounts.
	bob := &client{e: e, userID: mustGet(t, e, "bob").ID}
	acct := bob.link(500, "bob_tg")
	root.post("/admin/users/bob/delete", nil)
	assert.Equal(t, []int64{acct.ID}, e.tg.loggedOut)
	_, err = e.users.Get(ctx, "bob")
	assert.ErrorIs(t, err, users.ErrNotFound)
	assert.Contains(t, root.get("/admin/users").Body.String(), "Deleted bob.")

	root.post("/admin/users/nobody/delete", nil)
	assert.Contains(t, root.get("/admin/users").Body.String(), "User not found.")
}

func TestLastAdminIsProtected(t *testing.T) {
	e := newEnv(t)
	root := e.admin("root")
	anna := e.admin("anna")

	// anna removes root's admin rights; now anna is the only admin, and
	// root (no longer admin) cannot touch her.
	anna.post("/admin/users/root/admin", nil)
	assert.False(t, mustGet(t, e, "root").IsAdmin)
	assert.Equal(t, http.StatusForbidden, root.post("/admin/users/anna/delete", nil).Code, "session sees the new role")
}

func mustGet(t *testing.T, e *env, name string) users.User {
	t.Helper()
	u, err := e.users.Get(context.Background(), name)
	require.NoError(t, err)
	return u
}
