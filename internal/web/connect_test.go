package web

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nicklasos/telegram-mcp/internal/accounts"
	"github.com/nicklasos/telegram-mcp/internal/oauth"
)

const claudeCallback = "https://claude.ai/api/mcp/auth_callback"

func (e *env) registerApp(name string) oauth.Client {
	e.t.Helper()
	c, _, err := e.oauthSvc.Register(context.Background(), oauth.NewClient{Name: name, RedirectURIs: []string{claudeCallback}})
	require.NoError(e.t, err)
	return c
}

func authorizeQuery(clientID string) url.Values {
	return url.Values{
		"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {claudeCallback}, "state": {"st8"},
		"code_challenge": {"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"}, "code_challenge_method": {"S256"},
		"resource": {"http://localhost:8080/mcp"},
	}
}

func TestAuthorizeNeedsLogin(t *testing.T) {
	e := newEnv(t)
	app := e.registerApp("Claude")
	path := "/oauth/authorize?" + authorizeQuery(app.ID).Encode()
	rec := e.anon().get(path)
	require.Equal(t, http.StatusSeeOther, rec.Code)
	loc, _ := url.Parse(rec.Header().Get("Location"))
	assert.Equal(t, "/login", loc.Path)
	assert.Equal(t, path, loc.Query().Get("next"), "after logging in, the user comes back to the request")
}

func TestAuthorizeAllow(t *testing.T) {
	e := newEnv(t)
	app := e.registerApp("Claude")
	c := e.user("nick")
	acc := c.link(500, "nick_tg")
	require.NoError(t, e.accounts.SetAllowedChats(context.Background(), acc.ID, dialogsChats()))

	rec := c.get("/oauth/authorize?" + authorizeQuery(app.ID).Encode())
	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()
	assert.Contains(t, body, "Allow Claude?")
	assert.Contains(t, body, "2 chats")
	assert.Contains(t, body, "claude.ai")
	assert.Contains(t, rec.Header().Get("Content-Security-Policy"), "form-action 'self' https://claude.ai;",
		"the answer may send the browser to the app")

	form := authorizeQuery(app.ID)
	form.Set("decision", "allow")
	rec = c.post("/oauth/authorize", form)
	require.Equal(t, http.StatusSeeOther, rec.Code)
	loc, err := url.Parse(rec.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, "claude.ai", loc.Host)
	assert.Equal(t, "st8", loc.Query().Get("state"))
	assert.Equal(t, "http://localhost:8080", loc.Query().Get("iss"))
	assert.NotEmpty(t, loc.Query().Get("code"))
}

func TestAuthorizeDeny(t *testing.T) {
	e := newEnv(t)
	app := e.registerApp("Claude")
	c := e.user("nick")
	form := authorizeQuery(app.ID)
	form.Set("decision", "deny")
	rec := c.post("/oauth/authorize", form)
	require.Equal(t, http.StatusSeeOther, rec.Code)
	loc, _ := url.Parse(rec.Header().Get("Location"))
	assert.Equal(t, "access_denied", loc.Query().Get("error"))
	assert.Empty(t, loc.Query().Get("code"))
}

func TestAuthorizeNeedsCSRF(t *testing.T) {
	e := newEnv(t)
	app := e.registerApp("Claude")
	c := e.user("nick")
	form := authorizeQuery(app.ID)
	form.Set("decision", "allow")
	c.csrf = "forged"
	rec := c.post("/oauth/authorize", form)
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

func TestAuthorizeBadRequestsStayHere(t *testing.T) {
	e := newEnv(t)
	app := e.registerApp("Claude")
	c := e.user("nick")

	q := authorizeQuery("tgm_client_unknown")
	rec := c.get("/oauth/authorize?" + q.Encode())
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "not registered")

	q = authorizeQuery(app.ID)
	q.Set("redirect_uri", "https://evil.example/steal")
	rec = c.get("/oauth/authorize?" + q.Encode())
	assert.Equal(t, http.StatusBadRequest, rec.Code, "never redirect to an address the app did not register")
	assert.Empty(t, rec.Header().Get("Location"))

	q = authorizeQuery(app.ID)
	q.Del("code_challenge")
	rec = c.get("/oauth/authorize?" + q.Encode())
	require.Equal(t, http.StatusSeeOther, rec.Code, "the app's own mistakes go back to it")
	loc, _ := url.Parse(rec.Header().Get("Location"))
	assert.Equal(t, "invalid_request", loc.Query().Get("error"))
}

func TestConnectPage(t *testing.T) {
	e := newEnv(t)
	app := e.registerApp("Claude")
	nick := e.user("nick")
	anna := e.user("anna")

	rec := nick.get("/connect")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "http://localhost:8080/mcp")
	assert.Contains(t, rec.Body.String(), "No apps are connected yet")
	assert.Contains(t, rec.Body.String(), `<a href="/connect" aria-current="page">`)

	ctx := context.Background()
	grantFor(t, e, app, nick.userID)
	rec = nick.get("/connect")
	assert.Contains(t, rec.Body.String(), "Claude")
	assert.Contains(t, rec.Body.String(), "claude.ai")
	grants, err := e.oauthSvc.Grants(ctx, nick.userID)
	require.NoError(t, err)
	require.Len(t, grants, 1)

	// Others can't end it.
	rec = anna.post("/connect/"+itoa(grants[0].ID)+"/disconnect", nil)
	assert.Equal(t, http.StatusSeeOther, rec.Code)
	grants, _ = e.oauthSvc.Grants(ctx, nick.userID)
	require.Len(t, grants, 1)

	rec = nick.post("/connect/"+itoa(grants[0].ID)+"/disconnect", nil)
	assert.Equal(t, http.StatusSeeOther, rec.Code)
	grants, _ = e.oauthSvc.Grants(ctx, nick.userID)
	assert.Empty(t, grants)
}

func TestPasswordResetDisconnectsApps(t *testing.T) {
	e := newEnv(t)
	app := e.registerApp("Claude")
	nick := e.user("nick")
	grantFor(t, e, app, nick.userID)
	require.NoError(t, e.users.SetPassword(context.Background(), "nick", "another long password"))
	grants, err := e.oauthSvc.Grants(context.Background(), nick.userID)
	require.NoError(t, err)
	assert.Empty(t, grants)
}

func TestMenuShowsCurrentPage(t *testing.T) {
	e := newEnv(t)
	admin := e.admin("root")
	body := admin.get("/accounts").Body.String()
	assert.Contains(t, body, `<a href="/accounts" aria-current="page">Accounts</a>`)
	assert.Contains(t, body, `<a href="/admin/users">Users</a>`)
	body = admin.get("/admin/users").Body.String()
	assert.Contains(t, body, `<a href="/admin/users" aria-current="page">Users</a>`)
	body = e.user("nick").get("/accounts").Body.String()
	assert.NotContains(t, body, "/admin/users", "only admins see Users")
}

// grantFor connects app for the user by running the real code exchange.
func grantFor(t *testing.T, e *env, app oauth.Client, userID int64) {
	t.Helper()
	ctx := context.Background()
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	ar, err := e.oauthSrv.ParseAuthorize(ctx, authorizeQuery(app.ID))
	require.NoError(t, err)
	target, err := e.oauthSrv.Approve(ctx, ar, userID)
	require.NoError(t, err)
	loc, _ := url.Parse(target)
	_, err = e.oauthSvc.Exchange(ctx, loc.Query().Get("code"), app.ID, claudeCallback, verifier)
	require.NoError(t, err)
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// dialogsChats is two of the test chats, as allowed chats.
func dialogsChats() []accounts.Chat {
	d := dialogs()
	return []accounts.Chat{d[0].Chat, d[1].Chat}
}
