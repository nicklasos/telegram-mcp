package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

// Paths.
const (
	MCPPath           = "/mcp"
	AuthorizePath     = "/oauth/authorize"
	tokenPath         = "/oauth/token" //nolint:gosec // a URL path, not a credential
	registerPath      = "/oauth/register"
	revokePath        = "/oauth/revoke"
	asMetadataPath    = "/.well-known/oauth-authorization-server"
	resourceMetaPath  = "/.well-known/oauth-protected-resource"
	maxRedirectURIs   = 10
	maxClientNameLen  = 80
	registerPerHour   = 30
	maxRegisterBodyKB = 64
)

// Server serves the OAuth endpoints apps call directly (not the consent
// page, which the web package serves).
type Server struct {
	svc      *Service
	issuer   string // PUBLIC_URL, no trailing slash
	resource string // issuer + /mcp
	log      *slog.Logger
	clientIP func(*http.Request) string

	mu       sync.Mutex
	register map[string]*window
}

type window struct {
	start time.Time
	n     int
}

// NewServer returns the OAuth endpoints for the server at publicURL.
// clientIP gives the caller's address, for rate limits.
func NewServer(svc *Service, publicURL string, clientIP func(*http.Request) string, log *slog.Logger) *Server {
	issuer := strings.TrimRight(publicURL, "/")
	return &Server{
		svc: svc, issuer: issuer, resource: issuer + MCPPath, log: log, clientIP: clientIP,
		register: map[string]*window{},
	}
}

// Resource is the MCP endpoint's URL, as apps must name it.
func (s *Server) Resource() string { return s.resource }

// Routes adds the endpoints to mux.
func (s *Server) Routes(mux *http.ServeMux) {
	mux.Handle(asMetadataPath, cors(http.HandlerFunc(s.metadata)))
	prm := auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource:               s.resource,
		AuthorizationServers:   []string{s.issuer},
		ScopesSupported:        []string{Scope},
		BearerMethodsSupported: []string{"header"},
		ResourceName:           "Telegram (telegram-mcp)",
	})
	mux.Handle(resourceMetaPath, prm)
	mux.Handle(resourceMetaPath+MCPPath, prm)
	mux.Handle(registerPath, cors(post(http.HandlerFunc(s.registerClient))))
	mux.Handle(tokenPath, cors(post(http.HandlerFunc(s.token))))
	mux.Handle(revokePath, cors(post(http.HandlerFunc(s.revoke))))
}

// Protect lets only requests with a valid access token through to h, and
// tells the others where to get one.
func (s *Server) Protect(h http.Handler) http.Handler {
	verify := func(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		a, err := s.svc.Verify(ctx, token)
		if errors.Is(err, ErrInvalidToken) {
			return nil, auth.ErrInvalidToken
		}
		if err != nil {
			s.log.Error("verify access token", "error", err)
			return nil, err
		}
		return &auth.TokenInfo{
			UserID: strconv.FormatInt(a.UserID, 10), Scopes: []string{a.Scope}, Expiration: a.ExpiresAt,
		}, nil
	}
	return cors(auth.RequireBearerToken(verify, &auth.RequireBearerTokenOptions{
		ResourceMetadataURL: s.issuer + resourceMetaPath + MCPPath,
		Scopes:              []string{Scope},
	})(h))
}

// UserID reads the user a verified request acts for.
func UserID(ti *auth.TokenInfo) (int64, bool) {
	if ti == nil {
		return 0, false
	}
	id, err := strconv.ParseInt(ti.UserID, 10, 64)
	return id, err == nil
}

func (s *Server) metadata(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                         s.issuer,
		"authorization_endpoint":                         s.issuer + AuthorizePath,
		"token_endpoint":                                 s.issuer + tokenPath,
		"registration_endpoint":                          s.issuer + registerPath,
		"revocation_endpoint":                            s.issuer + revokePath,
		"scopes_supported":                               []string{Scope},
		"response_types_supported":                       []string{"code"},
		"response_modes_supported":                       []string{"query"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"none", "client_secret_post", "client_secret_basic"},
		"revocation_endpoint_auth_methods_supported":     []string{"none", "client_secret_post", "client_secret_basic"},
		"authorization_response_iss_parameter_supported": true,
	})
}

// --- dynamic client registration (RFC 7591) ---

type registration struct {
	RedirectURIs            []string `json:"redirect_uris"`
	ClientName              string   `json:"client_name"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
}

func (s *Server) registerClient(w http.ResponseWriter, r *http.Request) {
	if !s.allowRegister(s.clientIP(r)) {
		oauthError(w, http.StatusTooManyRequests, "invalid_request", "too many registrations from this address; try again later")
		return
	}
	var req registration
	if err := json.NewDecoder(io.LimitReader(r.Body, maxRegisterBodyKB<<10)).Decode(&req); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "the body must be JSON client metadata")
		return
	}
	if msg := checkRedirectURIs(req.RedirectURIs); msg != "" {
		oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", msg)
		return
	}
	for _, g := range req.GrantTypes {
		if g != "authorization_code" && g != "refresh_token" {
			oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "unsupported grant type "+g)
			return
		}
	}
	for _, rt := range req.ResponseTypes {
		if rt != "code" {
			oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "unsupported response type "+rt)
			return
		}
	}
	method := req.TokenEndpointAuthMethod
	switch method {
	case "":
		method = "client_secret_basic" // RFC 7591's default
	case "none", "client_secret_basic", "client_secret_post":
	default:
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "unsupported token_endpoint_auth_method "+method)
		return
	}
	c, secret, err := s.svc.Register(r.Context(), NewClient{
		Name: cleanName(req.ClientName), RedirectURIs: req.RedirectURIs, WithSecret: method != "none",
	})
	if err != nil {
		s.log.Error("register oauth client", "error", err)
		oauthError(w, http.StatusInternalServerError, "server_error", "could not register the client")
		return
	}
	s.log.Info("oauth client registered", "client_id", c.ID, "name", c.Name)
	resp := map[string]any{
		"client_id":                  c.ID,
		"client_id_issued_at":        time.Now().Unix(),
		"client_name":                c.Name,
		"redirect_uris":              c.RedirectURIs,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": method,
		"scope":                      Scope,
	}
	if secret != "" {
		resp["client_secret"] = secret
		resp["client_secret_expires_at"] = 0
	}
	writeJSON(w, http.StatusCreated, resp)
}

func (s *Server) allowRegister(ip string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	w := s.register[ip]
	if w == nil || now.Sub(w.start) > time.Hour {
		if len(s.register) > 10000 {
			s.register = map[string]*window{}
		}
		w = &window{start: now}
		s.register[ip] = w
	}
	w.n++
	return w.n <= registerPerHour
}

// checkRedirectURIs accepts https URLs, http on loopback addresses (desktop
// apps), and private app schemes (cursor://...). It returns a problem or "".
func checkRedirectURIs(uris []string) string {
	if len(uris) == 0 || len(uris) > maxRedirectURIs {
		return "give between 1 and 10 redirect_uris"
	}
	for _, raw := range uris {
		u, err := url.Parse(raw)
		if err != nil || len(raw) > 2000 || !u.IsAbs() || u.Fragment != "" || u.User != nil {
			return "redirect URI " + strconv.Quote(raw) + " is not an absolute URL without a fragment"
		}
		switch scheme := strings.ToLower(u.Scheme); scheme {
		case "https":
			if u.Host == "" {
				return "redirect URI " + strconv.Quote(raw) + " has no host"
			}
		case "http":
			if !isLoopback(u.Hostname()) {
				return "plain http redirect URIs must point at localhost"
			}
		case "javascript", "data", "file", "vbscript", "blob", "about", "ftp", "ws", "wss":
			return "redirect URI scheme " + scheme + " is not allowed"
		}
	}
	return ""
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// cleanName keeps a client name short and printable; it is shown to users.
func cleanName(name string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(name)
	if r := []rune(name); len(r) > maxClientNameLen {
		name = string(r[:maxClientNameLen]) + "…"
	}
	if name == "" {
		return "Unnamed app"
	}
	return name
}

// --- token endpoint ---

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "the body must be a form")
		return
	}
	client, ok := s.authenticateClient(w, r)
	if !ok {
		return
	}
	var (
		tokens Tokens
		err    error
	)
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		if res := r.PostForm.Get("resource"); res != "" && !s.validResource(res) {
			oauthError(w, http.StatusBadRequest, "invalid_target", "resource must be "+s.resource)
			return
		}
		tokens, err = s.svc.Exchange(r.Context(), r.PostForm.Get("code"), client.ID,
			r.PostForm.Get("redirect_uri"), r.PostForm.Get("code_verifier"))
	case "refresh_token":
		tokens, err = s.svc.Refresh(r.Context(), r.PostForm.Get("refresh_token"), client.ID)
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "use authorization_code or refresh_token")
		return
	}
	if errors.Is(err, ErrInvalidGrant) {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "the code or refresh token is invalid, expired or already used")
		return
	}
	if err != nil {
		s.log.Error("issue oauth tokens", "error", err)
		oauthError(w, http.StatusInternalServerError, "server_error", "could not issue tokens")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  tokens.Access,
		"token_type":    "Bearer",
		"expires_in":    tokens.ExpiresIn,
		"refresh_token": tokens.Refresh,
		"scope":         tokens.Scope,
	})
}

func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "the body must be a form")
		return
	}
	client, ok := s.authenticateClient(w, r)
	if !ok {
		return
	}
	if err := s.svc.Revoke(r.Context(), r.PostForm.Get("token"), client.ID); err != nil {
		s.log.Error("revoke oauth token", "error", err)
		oauthError(w, http.StatusInternalServerError, "server_error", "could not revoke the token")
		return
	}
	w.WriteHeader(http.StatusOK)
}

// authenticateClient finds the client from HTTP Basic auth or the form and
// checks its secret, if it has one.
func (s *Server) authenticateClient(w http.ResponseWriter, r *http.Request) (Client, bool) {
	id, secret, basic := r.BasicAuth()
	if basic {
		// RFC 6749 §2.3.1: both parts are form-encoded.
		id, _ = url.QueryUnescape(id)
		secret, _ = url.QueryUnescape(secret)
	} else {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	c, err := s.svc.Client(r.Context(), id)
	if err == nil && c.CheckSecret(secret) {
		return c, true
	}
	if err != nil && !errors.Is(err, ErrUnknownClient) {
		s.log.Error("load oauth client", "error", err)
		oauthError(w, http.StatusInternalServerError, "server_error", "could not check the client")
		return Client{}, false
	}
	if basic {
		w.Header().Set("WWW-Authenticate", `Basic realm="telegram-mcp"`)
	}
	oauthError(w, http.StatusUnauthorized, "invalid_client", "unknown client or wrong client secret")
	return Client{}, false
}

func (s *Server) validResource(res string) bool {
	res = strings.TrimRight(res, "/")
	return res == s.resource || res == s.issuer
}

// --- authorization requests (checked here, shown by the web package) ---

// AuthRequest is a checked authorization request.
type AuthRequest struct {
	Client        Client
	RedirectURI   string
	State         string
	CodeChallenge string
	Resource      string
}

// AuthError is a problem with an authorization request. With a RedirectURI
// it goes back to the app; without one, it is shown to the user.
type AuthError struct {
	Code        string
	Description string
	RedirectURI string
	State       string
}

func (e *AuthError) Error() string { return e.Code + ": " + e.Description }

// ParseAuthorize checks an authorization request's parameters.
func (s *Server) ParseAuthorize(ctx context.Context, v url.Values) (*AuthRequest, error) {
	c, err := s.svc.Client(ctx, v.Get("client_id"))
	if errors.Is(err, ErrUnknownClient) {
		return nil, &AuthError{Code: "invalid_client", Description: "This app is not registered here. Remove the connector in the app and add it again."}
	}
	if err != nil {
		return nil, err
	}
	redirect := v.Get("redirect_uri")
	if redirect == "" && len(c.RedirectURIs) == 1 {
		redirect = c.RedirectURIs[0]
	}
	if !c.AllowsRedirect(redirect) {
		return nil, &AuthError{Code: "invalid_request", Description: "The app sent a redirect address it did not register."}
	}
	fail := func(code, desc string) error {
		return &AuthError{Code: code, Description: desc, RedirectURI: redirect, State: v.Get("state")}
	}
	switch {
	case v.Get("response_type") != "code":
		return nil, fail("unsupported_response_type", "response_type must be code")
	case v.Get("code_challenge") == "":
		return nil, fail("invalid_request", "PKCE is required: send code_challenge")
	case v.Get("code_challenge_method") != "S256":
		return nil, fail("invalid_request", "code_challenge_method must be S256")
	case len(v.Get("code_challenge")) != 43:
		return nil, fail("invalid_request", "code_challenge is not an S256 challenge")
	}
	if res := v.Get("resource"); res != "" && !s.validResource(res) {
		return nil, fail("invalid_target", "resource must be "+s.resource)
	}
	return &AuthRequest{
		Client: c, RedirectURI: redirect, State: v.Get("state"),
		CodeChallenge: v.Get("code_challenge"), Resource: s.resource,
	}, nil
}

// Approve issues a code for the user and returns where to send the browser.
func (s *Server) Approve(ctx context.Context, ar *AuthRequest, userID int64) (string, error) {
	code, err := s.svc.IssueCode(ctx, CodeRequest{
		ClientID: ar.Client.ID, UserID: userID, RedirectURI: ar.RedirectURI,
		CodeChallenge: ar.CodeChallenge, Resource: ar.Resource,
	})
	if err != nil {
		return "", err
	}
	return s.redirect(ar.RedirectURI, url.Values{"code": {code}}, ar.State), nil
}

// Deny returns where to send the browser when the user says no.
func (s *Server) Deny(ar *AuthRequest) string {
	return s.ErrorRedirect(&AuthError{Code: "access_denied", Description: "The user did not allow access.", RedirectURI: ar.RedirectURI, State: ar.State})
}

// ErrorRedirect returns the app's redirect URI with the error attached.
func (s *Server) ErrorRedirect(e *AuthError) string {
	return s.redirect(e.RedirectURI, url.Values{"error": {e.Code}, "error_description": {e.Description}}, e.State)
}

func (s *Server) redirect(uri string, v url.Values, state string) string {
	if state != "" {
		v.Set("state", state)
	}
	v.Set("iss", s.issuer) // RFC 9207
	u, _ := url.Parse(uri)
	q := u.Query()
	for k, vals := range v {
		q[k] = vals
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// RedirectLabel is what users see to recognise where a connection goes: the
// host for web URLs, the scheme for app links.
func RedirectLabel(uri string) string {
	u, err := url.Parse(uri)
	if err != nil {
		return ""
	}
	switch u.Scheme {
	case "https", "http":
		if isLoopback(u.Hostname()) {
			return "an app on your computer"
		}
		return u.Hostname()
	}
	return u.Scheme + " app"
}

// RedirectOrigin is the origin the consent form may send the browser to,
// for the page's Content-Security-Policy.
func RedirectOrigin(uri string) string {
	u, err := url.Parse(uri)
	if err != nil {
		return ""
	}
	if u.Scheme == "https" || u.Scheme == "http" {
		return u.Scheme + "://" + u.Host
	}
	return u.Scheme + ":"
}

// --- helpers ---

func post(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// cors lets browser-based MCP clients call the API. These endpoints use
// bearer tokens, never cookies, so any origin is safe.
func cors(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Access-Control-Allow-Origin", "*")
		hd.Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		hd.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Mcp-Session-Id, Mcp-Protocol-Version, Last-Event-ID")
		hd.Set("Access-Control-Expose-Headers", "WWW-Authenticate, Mcp-Session-Id")
		hd.Set("X-Content-Type-Options", "nosniff")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func oauthError(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, map[string]string{"error": code, "error_description": desc})
}
