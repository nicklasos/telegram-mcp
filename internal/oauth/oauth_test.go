package oauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nicklasos/telegram-mcp/internal/db"
)

const (
	issuer   = "https://tg.example.com"
	callback = "https://claude.ai/api/mcp/auth_callback"
	verifier = "a-long-enough-pkce-verifier-0123456789-abcdefghijkl"
)

type env struct {
	t      *testing.T
	svc    *Service
	srv    *Server
	http   http.Handler
	userID int64
	now    time.Time
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	conn, err := db.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	res, err := conn.ExecContext(ctx, `INSERT INTO users (username, password_hash, is_admin) VALUES ('nick', 'x', 1)`)
	require.NoError(t, err)
	userID, _ := res.LastInsertId()

	e := &env{t: t, userID: userID, now: time.Unix(1_800_000_000, 0)}
	e.svc = NewService(conn)
	e.svc.now = func() time.Time { return e.now }
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	e.srv = NewServer(e.svc, issuer+"/", func(*http.Request) string { return "203.0.113.1" }, log)
	mux := http.NewServeMux()
	e.srv.Routes(mux)
	mux.Handle(MCPPath, e.srv.Protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _ := UserID(auth.TokenInfoFromContext(r.Context()))
		_, _ = w.Write([]byte("hello user " + strings.Repeat("", 0) + itoa(id)))
	})))
	e.http = mux
	return e
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

func (e *env) do(method, path, contentType, body string, hdr ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	e.http.ServeHTTP(rec, req)
	return rec
}

func (e *env) form(path string, v url.Values, hdr ...string) (int, map[string]any) {
	rec := e.do(http.MethodPost, path, "application/x-www-form-urlencoded", v.Encode(), hdr...)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func (e *env) register(body string) (int, map[string]any) {
	rec := e.do(http.MethodPost, registerPath, "application/json", body)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func challenge(v string) string {
	sum := sha256.Sum256([]byte(v))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (e *env) authorizeValues(clientID string) url.Values {
	return url.Values{
		"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {callback},
		"state": {"xyz"}, "code_challenge": {challenge(verifier)}, "code_challenge_method": {"S256"},
		"resource": {issuer + "/mcp"},
	}
}

// login runs the browser part: check the request, approve, and return the
// code from the redirect.
func (e *env) login(clientID string) string {
	e.t.Helper()
	ar, err := e.srv.ParseAuthorize(context.Background(), e.authorizeValues(clientID))
	require.NoError(e.t, err)
	target, err := e.srv.Approve(context.Background(), ar, e.userID)
	require.NoError(e.t, err)
	u, err := url.Parse(target)
	require.NoError(e.t, err)
	assert.Equal(e.t, "claude.ai", u.Host)
	assert.Equal(e.t, "xyz", u.Query().Get("state"))
	assert.Equal(e.t, issuer, u.Query().Get("iss"))
	return u.Query().Get("code")
}

func (e *env) publicClient() string {
	e.t.Helper()
	code, out := e.register(`{"client_name":"Claude","redirect_uris":["` + callback + `"],"token_endpoint_auth_method":"none"}`)
	require.Equal(e.t, http.StatusCreated, code, out)
	assert.NotContains(e.t, out, "client_secret")
	return out["client_id"].(string)
}

func TestMetadata(t *testing.T) {
	e := newEnv(t)
	rec := e.do(http.MethodGet, asMetadataPath, "", "")
	require.Equal(t, http.StatusOK, rec.Code)
	var as map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &as))
	assert.Equal(t, issuer, as["issuer"])
	assert.Equal(t, issuer+"/oauth/authorize", as["authorization_endpoint"])
	assert.Equal(t, issuer+"/oauth/register", as["registration_endpoint"])
	assert.Equal(t, []any{"S256"}, as["code_challenge_methods_supported"])
	assert.Equal(t, "*", rec.Header().Get("Access-Control-Allow-Origin"))

	for _, path := range []string{resourceMetaPath, resourceMetaPath + "/mcp"} {
		rec = e.do(http.MethodGet, path, "", "")
		require.Equal(t, http.StatusOK, rec.Code, path)
		var prm map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &prm))
		assert.Equal(t, issuer+"/mcp", prm["resource"])
		assert.Equal(t, []any{issuer}, prm["authorization_servers"])
	}
}

func TestMCPNeedsToken(t *testing.T) {
	e := newEnv(t)
	rec := e.do(http.MethodPost, MCPPath, "application/json", `{}`)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Contains(t, rec.Header().Get("WWW-Authenticate"),
		`resource_metadata="https://tg.example.com/.well-known/oauth-protected-resource/mcp"`)

	rec = e.do(http.MethodPost, MCPPath, "application/json", `{}`, "Authorization", "Bearer tgm_at_made-up")
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	// Browser clients may ask first.
	rec = e.do(http.MethodOptions, MCPPath, "", "")
	assert.Equal(t, http.StatusNoContent, rec.Code)
	assert.Contains(t, rec.Header().Get("Access-Control-Allow-Headers"), "Authorization")
}

func TestFullFlow(t *testing.T) {
	e := newEnv(t)
	clientID := e.publicClient()
	code := e.login(clientID)

	exchange := url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "client_id": {clientID},
		"redirect_uri": {callback}, "code_verifier": {verifier}, "resource": {issuer + "/mcp"},
	}
	status, tok := e.form(tokenPath, exchange)
	require.Equal(t, http.StatusOK, status, tok)
	assert.Equal(t, "Bearer", tok["token_type"])
	assert.EqualValues(t, 3600, tok["expires_in"])
	access, refresh := tok["access_token"].(string), tok["refresh_token"].(string)

	rec := e.do(http.MethodPost, MCPPath, "application/json", `{}`, "Authorization", "Bearer "+access)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "hello user "+itoa(e.userID), rec.Body.String())

	// A code works once.
	status, out := e.form(tokenPath, exchange)
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, "invalid_grant", out["error"])

	// Refresh rotates: the old refresh token stops working.
	status, tok2 := e.form(tokenPath, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {clientID}})
	require.Equal(t, http.StatusOK, status, tok2)
	assert.NotEqual(t, access, tok2["access_token"])
	status, _ = e.form(tokenPath, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {clientID}})
	assert.Equal(t, http.StatusBadRequest, status)

	// Access tokens expire.
	e.now = e.now.Add(AccessTTL + time.Minute)
	rec = e.do(http.MethodPost, MCPPath, "application/json", `{}`, "Authorization", "Bearer "+tok2["access_token"].(string))
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	// The user sees the connection and can end it.
	grants, err := e.svc.Grants(context.Background(), e.userID)
	require.NoError(t, err)
	require.Len(t, grants, 1)
	assert.Equal(t, "Claude", grants[0].ClientName)
	assert.Equal(t, "claude.ai", grants[0].RedirectHost)
	require.NoError(t, e.svc.Disconnect(context.Background(), e.userID, grants[0].ID))
	status, _ = e.form(tokenPath, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok2["refresh_token"].(string)}, "client_id": {clientID}})
	assert.Equal(t, http.StatusBadRequest, status, "disconnecting ends the refresh token too")
	assert.ErrorIs(t, e.svc.Disconnect(context.Background(), e.userID, grants[0].ID), ErrNotFound)
}

func TestExchangeChecks(t *testing.T) {
	e := newEnv(t)
	clientID := e.publicClient()
	other := e.publicClient()
	base := func(code string) url.Values {
		return url.Values{
			"grant_type": {"authorization_code"}, "code": {code}, "client_id": {clientID},
			"redirect_uri": {callback}, "code_verifier": {verifier},
		}
	}
	cases := map[string]func(url.Values){
		"wrong verifier":     func(v url.Values) { v.Set("code_verifier", strings.Repeat("x", 50)) },
		"no verifier":        func(v url.Values) { v.Del("code_verifier") },
		"other client":       func(v url.Values) { v.Set("client_id", other) },
		"other redirect uri": func(v url.Values) { v.Set("redirect_uri", "https://claude.ai/other") },
		"made-up code":       func(v url.Values) { v.Set("code", "tgm_code_nope") },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			code := e.login(clientID)
			v := base(code)
			change(v)
			status, out := e.form(tokenPath, v)
			assert.Equal(t, http.StatusBadRequest, status, out)
			assert.Equal(t, "invalid_grant", out["error"])
			if name != "made-up code" {
				// A failed attempt uses the real code up.
				status, _ = e.form(tokenPath, base(code))
				assert.Equal(t, http.StatusBadRequest, status)
			}
		})
	}

	t.Run("expired code", func(t *testing.T) {
		code := e.login(clientID)
		e.now = e.now.Add(CodeTTL + time.Second)
		status, _ := e.form(tokenPath, base(code))
		assert.Equal(t, http.StatusBadRequest, status)
	})
	t.Run("wrong resource", func(t *testing.T) {
		v := base(e.login(clientID))
		v.Set("resource", "https://evil.example/mcp")
		status, out := e.form(tokenPath, v)
		assert.Equal(t, http.StatusBadRequest, status)
		assert.Equal(t, "invalid_target", out["error"])
	})
}

func TestConfidentialClient(t *testing.T) {
	e := newEnv(t)
	// No auth method: RFC 7591's default, client_secret_basic.
	status, out := e.register(`{"client_name":"Bot","redirect_uris":["` + callback + `"]}`)
	require.Equal(t, http.StatusCreated, status)
	clientID, secret := out["client_id"].(string), out["client_secret"].(string)
	require.NotEmpty(t, secret)

	exchange := func(code string, hdr ...string) (int, map[string]any) {
		return e.form(tokenPath, url.Values{
			"grant_type": {"authorization_code"}, "code": {code},
			"redirect_uri": {callback}, "code_verifier": {verifier},
		}, hdr...)
	}
	status, out = exchange(e.login(clientID), "Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(clientID+":wrong")))
	assert.Equal(t, http.StatusUnauthorized, status)
	assert.Equal(t, "invalid_client", out["error"])

	status, out = exchange(e.login(clientID), "Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(clientID+":"+secret)))
	assert.Equal(t, http.StatusOK, status, out)

	// The secret can also come in the form.
	status, out = e.form(tokenPath, url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {out["refresh_token"].(string)},
		"client_id": {clientID}, "client_secret": {secret},
	})
	assert.Equal(t, http.StatusOK, status, out)
	status, _ = e.form(tokenPath, url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {out["refresh_token"].(string)}, "client_id": {clientID},
	})
	assert.Equal(t, http.StatusUnauthorized, status, "a confidential client must send its secret")
}

func TestRegisterChecks(t *testing.T) {
	e := newEnv(t)
	bad := map[string]string{
		"no redirect":        `{"client_name":"x","redirect_uris":[]}`,
		"plain http":         `{"redirect_uris":["http://evil.example/cb"]}`,
		"javascript":         `{"redirect_uris":["javascript:alert(1)"]}`,
		"relative":           `{"redirect_uris":["/cb"]}`,
		"fragment":           `{"redirect_uris":["https://a.example/cb#x"]}`,
		"unknown grant":      `{"redirect_uris":["https://a.example/cb"],"grant_types":["password"]}`,
		"unknown auth":       `{"redirect_uris":["https://a.example/cb"],"token_endpoint_auth_method":"private_key_jwt"}`,
		"not json":           `nope`,
		"too many redirects": `{"redirect_uris":["https://a/1","https://a/2","https://a/3","https://a/4","https://a/5","https://a/6","https://a/7","https://a/8","https://a/9","https://a/10","https://a/11"]}`,
	}
	for name, body := range bad {
		status, out := e.register(body)
		assert.Equal(t, http.StatusBadRequest, status, name)
		assert.NotEmpty(t, out["error"], name)
	}
	good := []string{
		`{"redirect_uris":["http://localhost:33418/callback"],"token_endpoint_auth_method":"none"}`,
		`{"redirect_uris":["http://127.0.0.1/callback"],"token_endpoint_auth_method":"none"}`,
		`{"redirect_uris":["cursor://anysphere.cursor-retrieval/oauth/callback"],"token_endpoint_auth_method":"none"}`,
	}
	for _, body := range good {
		status, out := e.register(body)
		assert.Equal(t, http.StatusCreated, status, out)
	}

	status, out := e.register("{\"client_name\":\"  A\\u200bpp\\u0007  \",\"redirect_uris\":[\"https://a.example/cb\"]}")
	require.Equal(t, http.StatusCreated, status)
	assert.Equal(t, "App", out["client_name"], "invisible and control characters are dropped")
}

func TestRegisterRateLimit(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < registerPerHour; i++ {
		status, _ := e.register(`{"redirect_uris":["https://a.example/cb"]}`)
		require.Equal(t, http.StatusCreated, status)
	}
	status, _ := e.register(`{"redirect_uris":["https://a.example/cb"]}`)
	assert.Equal(t, http.StatusTooManyRequests, status)
}

func TestParseAuthorize(t *testing.T) {
	e := newEnv(t)
	clientID := e.publicClient()
	ctx := context.Background()

	v := e.authorizeValues("tgm_client_unknown")
	_, err := e.srv.ParseAuthorize(ctx, v)
	var ae *AuthError
	require.ErrorAs(t, err, &ae)
	assert.Empty(t, ae.RedirectURI, "never redirect for an unknown client")

	v = e.authorizeValues(clientID)
	v.Set("redirect_uri", "https://evil.example/cb")
	_, err = e.srv.ParseAuthorize(ctx, v)
	require.ErrorAs(t, err, &ae)
	assert.Empty(t, ae.RedirectURI, "never redirect to an address the client did not register")

	v = e.authorizeValues(clientID)
	v.Del("code_challenge")
	_, err = e.srv.ParseAuthorize(ctx, v)
	require.ErrorAs(t, err, &ae)
	assert.Equal(t, callback, ae.RedirectURI)
	assert.Equal(t, "invalid_request", ae.Code)
	target, _ := url.Parse(e.srv.ErrorRedirect(ae))
	assert.Equal(t, "invalid_request", target.Query().Get("error"))
	assert.Equal(t, "xyz", target.Query().Get("state"))

	v = e.authorizeValues(clientID)
	v.Set("code_challenge_method", "plain")
	_, err = e.srv.ParseAuthorize(ctx, v)
	require.ErrorAs(t, err, &ae)

	ar, err := e.srv.ParseAuthorize(ctx, e.authorizeValues(clientID))
	require.NoError(t, err)
	deny, _ := url.Parse(e.srv.Deny(ar))
	assert.Equal(t, "access_denied", deny.Query().Get("error"))
}

func TestLoopbackRedirectAnyPort(t *testing.T) {
	c := Client{RedirectURIs: []string{"http://127.0.0.1:1234/callback", "https://a.example/cb"}}
	assert.True(t, c.AllowsRedirect("http://127.0.0.1:5555/callback"))
	assert.False(t, c.AllowsRedirect("http://127.0.0.1:5555/other"))
	assert.False(t, c.AllowsRedirect("http://localhost:5555/callback"), "the host must match")
	assert.True(t, c.AllowsRedirect("https://a.example/cb"))
	assert.False(t, c.AllowsRedirect("https://a.example:444/cb"))
}

func TestRevoke(t *testing.T) {
	e := newEnv(t)
	clientID := e.publicClient()
	status, tok := e.form(tokenPath, url.Values{
		"grant_type": {"authorization_code"}, "code": {e.login(clientID)}, "client_id": {clientID},
		"redirect_uri": {callback}, "code_verifier": {verifier},
	})
	require.Equal(t, http.StatusOK, status)
	status, _ = e.form(revokePath, url.Values{"token": {tok["refresh_token"].(string)}, "client_id": {clientID}})
	assert.Equal(t, http.StatusOK, status)
	rec := e.do(http.MethodPost, MCPPath, "application/json", `{}`, "Authorization", "Bearer "+tok["access_token"].(string))
	assert.Equal(t, http.StatusUnauthorized, rec.Code, "revoking ends the whole connection")
}

func TestCleanup(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	unused := e.publicClient()
	used := e.publicClient()
	_ = e.login(used) // a pending code keeps the client
	e.now = e.now.Add(clientGrace + time.Hour)
	require.NoError(t, e.svc.Cleanup(ctx))
	_, err := e.svc.Client(ctx, unused)
	assert.ErrorIs(t, err, ErrUnknownClient)
	// The code expired and was deleted too, so now this one goes as well.
	require.NoError(t, e.svc.Cleanup(ctx))
	_, err = e.svc.Client(ctx, used)
	assert.ErrorIs(t, err, ErrUnknownClient)
}
