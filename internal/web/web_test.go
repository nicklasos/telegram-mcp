package web

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/nicklasos/telegram-mcp/internal/accounts"
	"github.com/nicklasos/telegram-mcp/internal/db"
	"github.com/nicklasos/telegram-mcp/internal/oauth"
	"github.com/nicklasos/telegram-mcp/internal/secret"
	"github.com/nicklasos/telegram-mcp/internal/telegram"
	"github.com/nicklasos/telegram-mcp/internal/users"
)

const (
	password   = "correct horse battery"
	setupToken = "test-setup-token"
)

type fakeLogins struct {
	started   string // "qr" or the phone number
	state     telegram.LoginState
	active    bool
	submitted []string
	cancelled int
}

func (f *fakeLogins) StartQR(int64)                { f.started = "qr" }
func (f *fakeLogins) StartPhone(_ int64, p string) { f.started = p }
func (f *fakeLogins) Submit(_ int64, v string) error {
	f.submitted = append(f.submitted, v)
	return nil
}
func (f *fakeLogins) State(int64) (telegram.LoginState, bool) { return f.state, f.active }
func (f *fakeLogins) Cancel(int64)                            { f.cancelled++ }

type fakeTelegram struct {
	dialogs   []telegram.Dialog
	err       error
	loggedOut []int64
}

func (f *fakeTelegram) Dialogs(context.Context, int64, bool) ([]telegram.Dialog, error) {
	return f.dialogs, f.err
}

func (f *fakeTelegram) Logout(_ context.Context, id int64) error {
	f.loggedOut = append(f.loggedOut, id)
	return nil
}

type env struct {
	t        *testing.T
	h        http.Handler
	users    *users.Service
	accounts *accounts.Service
	logins   *fakeLogins
	tg       *fakeTelegram
	oauthSvc *oauth.Service
	oauthSrv *oauth.Server
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	conn, err := db.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	box, err := secret.NewBox(bytes.Repeat([]byte{1}, 32))
	require.NoError(t, err)

	e := &env{t: t, users: users.NewServiceWithCost(conn, bcrypt.MinCost), accounts: accounts.NewService(conn, box), logins: &fakeLogins{}, tg: &fakeTelegram{}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	e.oauthSvc = oauth.NewService(conn)
	e.oauthSrv = oauth.NewServer(e.oauthSvc, "http://localhost:8080", ClientIP(false), log)
	e.h = New(Deps{
		Users: e.users, Accounts: e.accounts, Logins: e.logins, Telegram: e.tg,
		Log: log, PublicURL: "http://localhost:8080",
		SetupToken: setupToken, OAuth: e.oauthSrv, Connections: e.oauthSvc,
	})
	return e
}

// client is a logged-in browser.
type client struct {
	e       *env
	cookies map[string]*http.Cookie
	csrf    string
	userID  int64
}

func (e *env) user(name string) *client { return e.newClient(name, false) }

func (e *env) admin(name string) *client { return e.newClient(name, true) }

func (e *env) newClient(name string, admin bool) *client {
	e.t.Helper()
	ctx := context.Background()
	u, err := e.users.Create(ctx, name, password, admin)
	require.NoError(e.t, err)
	token, err := e.users.CreateSession(ctx, u.ID)
	require.NoError(e.t, err)
	sess, err := e.users.SessionFor(ctx, token)
	require.NoError(e.t, err)
	return &client{e: e, cookies: map[string]*http.Cookie{sessionCookie: {Name: sessionCookie, Value: token}}, csrf: sess.CSRFToken, userID: u.ID}
}

func (e *env) anon() *client { return &client{e: e, cookies: map[string]*http.Cookie{}} }

func (c *client) do(req *http.Request) *httptest.ResponseRecorder {
	for _, ck := range c.cookies {
		req.AddCookie(ck)
	}
	rec := httptest.NewRecorder()
	c.e.h.ServeHTTP(rec, req)
	for _, ck := range rec.Result().Cookies() {
		if ck.MaxAge < 0 {
			delete(c.cookies, ck.Name)
		} else {
			c.cookies[ck.Name] = ck
		}
	}
	return rec
}

func (c *client) get(path string) *httptest.ResponseRecorder {
	return c.do(httptest.NewRequest(http.MethodGet, path, nil))
}

func (c *client) post(path string, form url.Values) *httptest.ResponseRecorder {
	if form == nil {
		form = url.Values{}
	}
	if _, ok := form["csrf"]; !ok && c.csrf != "" {
		form.Set("csrf", c.csrf)
	}
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return c.do(req)
}

func (c *client) link(tgID int64, username string) accounts.Account {
	c.e.t.Helper()
	r, err := c.e.accounts.Link(context.Background(), c.userID, accounts.Profile{TgUserID: tgID, Username: username}, []byte("session"))
	require.NoError(c.e.t, err)
	return r.Account
}

func TestLogin(t *testing.T) {
	e := newEnv(t)
	_, err := e.users.Create(context.Background(), "nick", password, false)
	require.NoError(t, err)
	b := e.anon()

	rec := b.get("/accounts")
	assert.Equal(t, http.StatusSeeOther, rec.Code)
	assert.Equal(t, "/login?next=%2Faccounts", rec.Header().Get("Location"))

	rec = b.post("/login", url.Values{"username": {"nick"}, "password": {"wrong password!"}})
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Contains(t, rec.Body.String(), "Wrong username or password")

	rec = b.post("/login", url.Values{"username": {"Nick"}, "password": {password}, "next": {"//evil.example/x"}})
	require.Equal(t, http.StatusSeeOther, rec.Code)
	assert.Equal(t, "/accounts", rec.Header().Get("Location"), "no open redirect")
	ck := b.cookies[sessionCookie]
	require.NotNil(t, ck)
	assert.True(t, ck.HttpOnly)
	assert.Equal(t, http.SameSiteLaxMode, ck.SameSite)

	rec = b.get("/accounts")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "No Telegram account is linked yet")
}

func TestLoginRateLimit(t *testing.T) {
	e := newEnv(t)
	_, err := e.users.Create(context.Background(), "nick", password, false)
	require.NoError(t, err)
	b := e.anon()
	for range 10 {
		b.post("/login", url.Values{"username": {"nick"}, "password": {"wrong password!"}})
	}
	rec := b.post("/login", url.Values{"username": {"nick"}, "password": {password}})
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Nil(t, b.cookies[sessionCookie])
}

func TestLogout(t *testing.T) {
	e := newEnv(t)
	c := e.user("nick")
	token := c.cookies[sessionCookie].Value
	rec := c.post("/logout", nil)
	assert.Equal(t, http.StatusSeeOther, rec.Code)
	_, err := e.users.SessionFor(context.Background(), token)
	assert.ErrorIs(t, err, users.ErrNoSession)
}

func TestFormsNeedCSRFAndSameOrigin(t *testing.T) {
	e := newEnv(t)
	c := e.user("nick")
	acct := c.link(100, "nick_tg")
	path := "/accounts/" + strconv.FormatInt(acct.ID, 10) + "/unlink"

	rec := c.post(path, url.Values{"csrf": {"wrong"}})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("csrf="+url.QueryEscape(c.csrf)))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	assert.Equal(t, http.StatusForbidden, c.do(req).Code)

	req = httptest.NewRequest(http.MethodPost, path, strings.NewReader("csrf="+url.QueryEscape(c.csrf)))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	assert.Equal(t, http.StatusForbidden, c.do(req).Code)

	assert.Empty(t, e.tg.loggedOut)
	_, err := e.accounts.Get(context.Background(), c.userID, acct.ID)
	assert.NoError(t, err, "nothing was unlinked")

	// What a real browser sends for its own forms is accepted.
	req = httptest.NewRequest(http.MethodPost, path, strings.NewReader("csrf="+url.QueryEscape(c.csrf)))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://localhost:8080")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	assert.Equal(t, http.StatusSeeOther, c.do(req).Code)
	assert.Equal(t, []int64{acct.ID}, e.tg.loggedOut)
}

func TestSecurityHeaders(t *testing.T) {
	e := newEnv(t)
	rec := e.anon().get("/login")
	assert.Contains(t, rec.Header().Get("Content-Security-Policy"), "default-src 'self'")
	assert.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
	assert.Equal(t, "DENY", rec.Header().Get("X-Frame-Options"))
	// "no-referrer" would make browsers send Origin: null and break every form.
	assert.Equal(t, "same-origin", rec.Header().Get("Referrer-Policy"))

	rec = e.anon().get("/static/app.js")
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestAccountsPage(t *testing.T) {
	e := newEnv(t)
	c := e.user("nick")
	a := c.link(100, "nick_tg")
	b := c.link(200, "nick_work")
	require.NoError(t, e.accounts.SetStatus(context.Background(), b.ID, accounts.StatusNeedsRelink, "Telegram ended the session (SESSION_REVOKED)"))

	body := c.get("/accounts").Body.String()
	assert.Contains(t, body, "@nick_tg")
	assert.Contains(t, body, "@nick_work")
	assert.Contains(t, body, "default")
	assert.Contains(t, body, "No chats are shared yet")
	assert.Contains(t, body, "SESSION_REVOKED")

	rec := c.post("/accounts/"+strconv.FormatInt(b.ID, 10)+"/default", nil)
	assert.Equal(t, http.StatusSeeOther, rec.Code)
	got, err := e.accounts.Get(context.Background(), c.userID, a.ID)
	require.NoError(t, err)
	assert.False(t, got.IsDefault)
	assert.Contains(t, c.get("/accounts").Body.String(), "@nick_work is now the default account")
}

func TestOtherUsersAccountsAreHidden(t *testing.T) {
	e := newEnv(t)
	alice := e.user("alice")
	bob := e.user("bob")
	acct := alice.link(100, "alice_tg")
	id := strconv.FormatInt(acct.ID, 10)

	assert.Equal(t, http.StatusNotFound, bob.get("/accounts/"+id+"/chats").Code)
	assert.Equal(t, http.StatusNotFound, bob.post("/accounts/"+id+"/chats", url.Values{"chat": {"user:1"}}).Code)
	assert.Equal(t, http.StatusNotFound, bob.post("/accounts/"+id+"/unlink", nil).Code)
	assert.Equal(t, http.StatusNotFound, bob.post("/accounts/"+id+"/default", nil).Code)
	assert.NotContains(t, bob.get("/accounts").Body.String(), "alice_tg")
	assert.Empty(t, e.tg.loggedOut)
}

func dialogs() []telegram.Dialog {
	return []telegram.Dialog{
		{Chat: accounts.Chat{PeerType: accounts.PeerChannel, PeerID: 20, AccessHash: 2020, Kind: telegram.KindSupergroup, Title: "Team chat"}, Unread: 4},
		{Chat: accounts.Chat{PeerType: accounts.PeerUser, PeerID: 1, AccessHash: 11, Kind: telegram.KindDM, Title: "Dmytro", Username: "dmytro"}},
		{Chat: accounts.Chat{PeerType: accounts.PeerChannel, PeerID: 21, AccessHash: 2121, Kind: telegram.KindChannel, Title: "<b>News</b>"}},
	}
}

func TestChooseChats(t *testing.T) {
	e := newEnv(t)
	c := e.user("nick")
	acct := c.link(100, "nick_tg")
	path := "/accounts/" + strconv.FormatInt(acct.ID, 10) + "/chats"
	e.tg.dialogs = dialogs()

	body := c.get(path).Body.String()
	assert.Contains(t, body, "Team chat")
	assert.Contains(t, body, `value="channel:20"`)
	assert.Contains(t, body, "&lt;b&gt;News&lt;/b&gt;", "titles are escaped")
	assert.NotContains(t, body, "<b>News</b>")

	rec := c.post(path, url.Values{"chat": {"channel:20", "user:1", "channel:20", "user:999", "channel:20' OR 1=1"}})
	assert.Equal(t, http.StatusSeeOther, rec.Code)

	got, err := e.accounts.AllowedChats(context.Background(), acct.ID)
	require.NoError(t, err)
	require.Len(t, got, 2, "unknown and duplicate refs are ignored")
	refs := map[string]int64{}
	for _, ch := range got {
		refs[ch.Ref()] = ch.AccessHash
	}
	assert.Equal(t, map[string]int64{"channel:20": 2020, "user:1": 11}, refs)
	assert.Contains(t, c.get("/accounts").Body.String(), "Saved. AI apps can read 2 chats from @nick_tg.")

	body = c.get(path).Body.String()
	assert.Contains(t, body, `value="channel:20" id="c-channel:20" checked`)
	assert.NotContains(t, body, `value="channel:21" id="c-channel:21" checked`)

	// Unchecking everything saves an empty list.
	c.post(path, nil)
	n, err := e.accounts.CountAllowedChats(context.Background(), acct.ID)
	require.NoError(t, err)
	assert.Zero(t, n)
}

func TestAllowedChatMissingFromListIsKept(t *testing.T) {
	e := newEnv(t)
	c := e.user("nick")
	acct := c.link(100, "nick_tg")
	path := "/accounts/" + strconv.FormatInt(acct.ID, 10) + "/chats"
	old := accounts.Chat{PeerType: accounts.PeerUser, PeerID: 7, AccessHash: 77, Kind: telegram.KindDM, Title: "Old friend"}
	require.NoError(t, e.accounts.SetAllowedChats(context.Background(), acct.ID, []accounts.Chat{old}))
	e.tg.dialogs = dialogs()

	body := c.get(path).Body.String()
	assert.Contains(t, body, "Old friend")
	assert.Contains(t, body, "not in your recent chat list")

	c.post(path, url.Values{"chat": {"user:7", "channel:21"}})
	got, err := e.accounts.AllowedChats(context.Background(), acct.ID)
	require.NoError(t, err)
	require.Len(t, got, 2)
}

func TestSaveFailsWhenTelegramFails(t *testing.T) {
	e := newEnv(t)
	c := e.user("nick")
	acct := c.link(100, "nick_tg")
	path := "/accounts/" + strconv.FormatInt(acct.ID, 10) + "/chats"
	require.NoError(t, e.accounts.SetAllowedChats(context.Background(), acct.ID, []accounts.Chat{dialogs()[0].Chat}))

	e.tg.err = errors.New("network down")
	rec := c.post(path, url.Values{"chat": {"user:1"}})
	assert.Equal(t, http.StatusSeeOther, rec.Code)
	n, err := e.accounts.CountAllowedChats(context.Background(), acct.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n, "nothing changed")
	assert.Contains(t, c.get(path).Body.String(), "Nothing was saved")

	e.tg.err = &telegram.RelinkError{Reason: "Telegram ended the session (SESSION_REVOKED)"}
	body := c.get(path).Body.String()
	assert.Contains(t, body, "Link it again")
	assert.Contains(t, body, "Team chat", "allowed chats still show")
}

func TestUnlink(t *testing.T) {
	e := newEnv(t)
	c := e.user("nick")
	acct := c.link(100, "nick_tg")
	rec := c.post("/accounts/"+strconv.FormatInt(acct.ID, 10)+"/unlink", nil)
	assert.Equal(t, http.StatusSeeOther, rec.Code)
	assert.Equal(t, []int64{acct.ID}, e.tg.loggedOut)
	_, err := e.accounts.Get(context.Background(), c.userID, acct.ID)
	assert.ErrorIs(t, err, accounts.ErrNotFound)
	assert.Contains(t, c.get("/accounts").Body.String(), "Unlinked @nick_tg")
}

func TestLinkStart(t *testing.T) {
	e := newEnv(t)
	c := e.user("nick")

	body := c.get("/link").Body.String()
	assert.Contains(t, body, "Show QR code")
	assert.Contains(t, body, "Send login code")

	c.post("/link/qr", nil)
	assert.Equal(t, "qr", e.logins.started)

	rec := c.post("/link/phone", url.Values{"phone": {"12345"}})
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	assert.Contains(t, rec.Body.String(), "international format")

	rec = c.post("/link/phone", url.Values{"phone": {"+380 (50) 123-45-67"}})
	assert.Equal(t, http.StatusSeeOther, rec.Code)
	assert.Equal(t, "+380501234567", e.logins.started)
}

func TestLinkSteps(t *testing.T) {
	e := newEnv(t)
	c := e.user("nick")
	e.logins.active = true

	cases := []struct {
		state telegram.LoginState
		want  []string
		poll  bool
	}{
		{telegram.LoginState{Step: telegram.StepWorking, Version: 1}, []string{"Talking to Telegram"}, true},
		{telegram.LoginState{Step: telegram.StepQR, QRURL: "tg://login?token=abc", Version: 2}, []string{"Link Desktop Device", "/link/qr.png?v=2"}, true},
		{telegram.LoginState{Step: telegram.StepCode, CodeSentTo: "by SMS", Message: "That code is not right."}, []string{"sent a login code by SMS", "That code is not right.", `autocomplete="one-time-code"`}, false},
		{telegram.LoginState{Step: telegram.StepPassword, PasswordHint: "cat's name"}, []string{"cloud password", "hint: cat&#39;s name", `type="password"`}, false},
		{telegram.LoginState{Step: telegram.StepDone, Account: "@nick_tg", AccountID: 5}, []string{"Linked <strong>@nick_tg</strong>", "/accounts/5/chats"}, false},
		{telegram.LoginState{Step: telegram.StepFailed, Message: "The code expired. Start again."}, []string{"The code expired", "Start again"}, false},
	}
	for _, tc := range cases {
		e.logins.state = tc.state
		body := c.get("/link").Body.String()
		for _, w := range tc.want {
			assert.Contains(t, body, w, tc.state.Step)
		}
		assert.Equal(t, tc.poll, strings.Contains(body, "data-poll-version"), tc.state.Step)
	}

	e.logins.state = telegram.LoginState{Step: telegram.StepQR, QRURL: "tg://login?token=abc", Version: 7}
	rec := c.get("/link/qr.png")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "image/png", rec.Header().Get("Content-Type"))
	assert.True(t, bytes.HasPrefix(rec.Body.Bytes(), []byte("\x89PNG")))
	assert.JSONEq(t, `{"step":"qr","version":7}`, c.get("/link/state").Body.String())

	e.logins.state = telegram.LoginState{Step: telegram.StepCode}
	assert.Equal(t, http.StatusNotFound, c.get("/link/qr.png").Code)

	c.post("/link/answer", url.Values{"answer": {"12345"}})
	assert.Equal(t, []string{"12345"}, e.logins.submitted)

	rec = c.post("/link/cancel", url.Values{"to": {"accounts"}})
	assert.Equal(t, "/accounts", rec.Header().Get("Location"))
	assert.Equal(t, 1, e.logins.cancelled)

	assert.Equal(t, http.StatusSeeOther, e.anon().get("/link/qr.png").Code, "needs login")
}

func TestNormalizePhone(t *testing.T) {
	for in, want := range map[string]string{
		"+380501234567":      "+380501234567",
		" +1 (415) 555-0100": "+14155550100",
		"00380501234567":     "+380501234567",
	} {
		got, ok := normalizePhone(in)
		assert.True(t, ok, in)
		assert.Equal(t, want, got)
	}
	for _, in := range []string{"", "380501234567", "+0123456789", "+12", "+38050123456789012", "+38050abc"} {
		_, ok := normalizePhone(in)
		assert.False(t, ok, in)
	}
}
