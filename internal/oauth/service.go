// Package oauth is the OAuth 2.1 authorization server that lets MCP apps
// connect to the MCP endpoint on a user's behalf: dynamic client
// registration, authorization codes with PKCE, and rotating refresh tokens.
// Tokens are random strings stored only as SHA-256 hashes.
package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/nicklasos/telegram-mcp/internal/db"
)

// Scope is the only scope: read the chats the user checked.
const Scope = "telegram:read"

// Lifetimes.
const (
	AccessTTL   = time.Hour
	RefreshTTL  = 60 * 24 * time.Hour
	CodeTTL     = 5 * time.Minute
	clientGrace = 24 * time.Hour // unused registrations are deleted after this
)

var (
	// ErrUnknownClient means the client_id is not registered.
	ErrUnknownClient = errors.New("unknown client")
	// ErrInvalidGrant means a code or refresh token is wrong, used or expired.
	ErrInvalidGrant = errors.New("invalid grant")
	// ErrInvalidToken means an access token is unknown or expired.
	ErrInvalidToken = errors.New("invalid token")
	// ErrNotFound means the connection does not exist or is someone else's.
	ErrNotFound = errors.New("connection not found")
)

// Service stores clients, codes, grants and tokens.
type Service struct {
	conn    *sql.DB
	queries *db.Queries
	now     func() time.Time
}

// NewService returns a Service on the database.
func NewService(conn *sql.DB) *Service {
	return &Service{conn: conn, queries: db.New(conn), now: time.Now}
}

// Client is a registered app.
type Client struct {
	ID           string
	Name         string
	RedirectURIs []string
	secretHash   []byte
}

// Public says whether the client has no secret (it proves itself with PKCE).
func (c Client) Public() bool { return len(c.secretHash) == 0 }

// CheckSecret compares a client secret in constant time.
func (c Client) CheckSecret(secret string) bool {
	if c.Public() {
		return secret == ""
	}
	return subtle.ConstantTimeCompare(hash(secret), c.secretHash) == 1
}

// AllowsRedirect says whether uri is one of the client's redirect URIs. For
// loopback addresses any port matches (RFC 8252 §7.3): desktop apps pick a
// free port at run time.
func (c Client) AllowsRedirect(uri string) bool {
	for _, r := range c.RedirectURIs {
		if r == uri || sameIgnoringLoopbackPort(r, uri) {
			return true
		}
	}
	return false
}

func sameIgnoringLoopbackPort(registered, uri string) bool {
	a, err1 := url.Parse(registered)
	b, err2 := url.Parse(uri)
	if err1 != nil || err2 != nil || a.Scheme != "http" || b.Scheme != "http" {
		return false
	}
	if !isLoopback(a.Hostname()) || a.Hostname() != b.Hostname() {
		return false
	}
	return a.EscapedPath() == b.EscapedPath() && a.RawQuery == b.RawQuery
}

// NewClient is a registration request, already checked.
type NewClient struct {
	Name         string
	RedirectURIs []string
	WithSecret   bool
}

// Register stores a new client. The secret is returned once; only its hash
// is kept.
func (s *Service) Register(ctx context.Context, n NewClient) (Client, string, error) {
	uris, err := json.Marshal(n.RedirectURIs)
	if err != nil {
		return Client{}, "", err
	}
	c := Client{ID: randomToken("tgm_client_"), Name: n.Name, RedirectURIs: n.RedirectURIs}
	var secret string
	if n.WithSecret {
		secret = randomToken("tgm_secret_")
		c.secretHash = hash(secret)
	}
	err = s.queries.CreateOAuthClient(ctx, db.CreateOAuthClientParams{
		ID: c.ID, SecretHash: c.secretHash, Name: c.Name, RedirectUris: string(uris), CreatedAt: s.now().Unix(),
	})
	return c, secret, err
}

// Client returns a registered client.
func (s *Service) Client(ctx context.Context, id string) (Client, error) {
	row, err := s.queries.GetOAuthClient(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Client{}, ErrUnknownClient
	}
	if err != nil {
		return Client{}, err
	}
	c := Client{ID: row.ID, Name: row.Name, secretHash: row.SecretHash}
	if err := json.Unmarshal([]byte(row.RedirectUris), &c.RedirectURIs); err != nil {
		return Client{}, fmt.Errorf("client %s: redirect URIs: %w", id, err)
	}
	return c, nil
}

// CodeRequest is an approved authorization request.
type CodeRequest struct {
	ClientID      string
	UserID        int64
	RedirectURI   string
	CodeChallenge string // S256
	Resource      string
}

// IssueCode returns a one-time authorization code for an approved request.
func (s *Service) IssueCode(ctx context.Context, r CodeRequest) (string, error) {
	code := randomToken("tgm_code_")
	err := s.queries.CreateOAuthCode(ctx, db.CreateOAuthCodeParams{
		CodeHash: hash(code), ClientID: r.ClientID, UserID: r.UserID, RedirectUri: r.RedirectURI,
		CodeChallenge: r.CodeChallenge, Resource: r.Resource, Scope: Scope,
		ExpiresAt: s.now().Add(CodeTTL).Unix(),
	})
	return code, err
}

// Tokens is a token response.
type Tokens struct {
	Access    string
	Refresh   string
	ExpiresIn int // seconds
	Scope     string
}

// Exchange trades an authorization code for tokens. The code is used up even
// when the exchange fails.
func (s *Service) Exchange(ctx context.Context, code, clientID, redirectURI, verifier string) (Tokens, error) {
	var out Tokens
	err := s.inTx(ctx, func(q *db.Queries) error {
		row, err := q.TakeOAuthCode(ctx, hash(code))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrInvalidGrant
		}
		if err != nil {
			return err
		}
		now := s.now()
		switch {
		case row.ExpiresAt < now.Unix(),
			row.ClientID != clientID,
			row.RedirectUri != redirectURI,
			!checkPKCE(verifier, row.CodeChallenge):
			return ErrInvalidGrant
		}
		grantID, err := q.CreateOAuthGrant(ctx, db.CreateOAuthGrantParams{
			UserID: row.UserID, ClientID: row.ClientID, Scope: row.Scope,
			CreatedAt: now.Unix(), LastUsedAt: now.Unix(),
		})
		if err != nil {
			return err
		}
		out, err = s.issue(ctx, q, grantID, row.Scope)
		return err
	})
	if err != nil {
		// Commit the used-up code even though the exchange failed.
		if errors.Is(err, ErrInvalidGrant) {
			_, _ = s.queries.TakeOAuthCode(ctx, hash(code))
		}
		return Tokens{}, err
	}
	return out, nil
}

// Refresh trades a refresh token for new tokens. The old refresh token stops
// working (rotation).
func (s *Service) Refresh(ctx context.Context, refresh, clientID string) (Tokens, error) {
	var out Tokens
	err := s.inTx(ctx, func(q *db.Queries) error {
		row, err := q.GetOAuthToken(ctx, hash(refresh))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrInvalidGrant
		}
		if err != nil {
			return err
		}
		if row.Kind != "refresh" || row.ExpiresAt < s.now().Unix() || row.ClientID != clientID {
			return ErrInvalidGrant
		}
		if _, err := q.DeleteOAuthToken(ctx, hash(refresh)); err != nil {
			return err
		}
		out, err = s.issue(ctx, q, row.GrantID, row.Scope)
		return err
	})
	return out, err
}

func (s *Service) issue(ctx context.Context, q *db.Queries, grantID int64, scope string) (Tokens, error) {
	now := s.now()
	t := Tokens{
		Access: randomToken("tgm_at_"), Refresh: randomToken("tgm_rt_"),
		ExpiresIn: int(AccessTTL.Seconds()), Scope: scope,
	}
	for _, tok := range []struct {
		value, kind string
		ttl         time.Duration
	}{{t.Access, "access", AccessTTL}, {t.Refresh, "refresh", RefreshTTL}} {
		err := q.CreateOAuthToken(ctx, db.CreateOAuthTokenParams{
			TokenHash: hash(tok.value), GrantID: grantID, Kind: tok.kind, ExpiresAt: now.Add(tok.ttl).Unix(),
		})
		if err != nil {
			return Tokens{}, err
		}
	}
	return t, nil
}

// Access is a verified access token.
type Access struct {
	UserID    int64
	GrantID   int64
	Scope     string
	ExpiresAt time.Time
}

// Verify checks an access token and notes that the connection was used.
func (s *Service) Verify(ctx context.Context, token string) (Access, error) {
	row, err := s.queries.GetOAuthToken(ctx, hash(token))
	if errors.Is(err, sql.ErrNoRows) {
		return Access{}, ErrInvalidToken
	}
	if err != nil {
		return Access{}, err
	}
	now := s.now()
	if row.Kind != "access" || row.ExpiresAt < now.Unix() {
		return Access{}, ErrInvalidToken
	}
	// At most one write a minute per connection.
	_ = s.queries.TouchOAuthGrant(ctx, db.TouchOAuthGrantParams{
		LastUsedAt: now.Unix(), ID: row.GrantID, LastUsedAt_2: now.Add(-time.Minute).Unix(),
	})
	return Access{UserID: row.UserID, GrantID: row.GrantID, Scope: row.Scope, ExpiresAt: time.Unix(row.ExpiresAt, 0)}, nil
}

// Revoke ends the connection a token belongs to (RFC 7009). Unknown tokens
// are not an error.
func (s *Service) Revoke(ctx context.Context, token, clientID string) error {
	row, err := s.queries.GetOAuthToken(ctx, hash(token))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if row.ClientID != clientID {
		return nil // not this client's token: ignore, as the RFC says
	}
	return s.queries.DeleteOAuthGrantByID(ctx, row.GrantID)
}

// Grant is a connected app, as the user sees it.
type Grant struct {
	ID           int64
	ClientName   string
	RedirectHost string
	CreatedAt    time.Time
	LastUsedAt   time.Time
}

// Grants lists the user's connected apps, most recently used first.
func (s *Service) Grants(ctx context.Context, userID int64) ([]Grant, error) {
	rows, err := s.queries.ListOAuthGrants(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]Grant, 0, len(rows))
	for _, r := range rows {
		g := Grant{ID: r.ID, ClientName: r.ClientName, CreatedAt: time.Unix(r.CreatedAt, 0), LastUsedAt: time.Unix(r.LastUsedAt, 0)}
		var uris []string
		if json.Unmarshal([]byte(r.RedirectUris), &uris) == nil && len(uris) > 0 {
			g.RedirectHost = RedirectLabel(uris[0])
		}
		out = append(out, g)
	}
	return out, nil
}

// Disconnect deletes one of the user's connections and its tokens.
func (s *Service) Disconnect(ctx context.Context, userID, grantID int64) error {
	n, err := s.queries.DeleteOAuthGrant(ctx, db.DeleteOAuthGrantParams{ID: grantID, UserID: userID})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// Cleanup deletes expired codes and tokens and registrations nobody used.
func (s *Service) Cleanup(ctx context.Context) error {
	now := s.now()
	if err := s.queries.DeleteExpiredOAuthCodes(ctx, now.Unix()); err != nil {
		return err
	}
	if err := s.queries.DeleteExpiredOAuthTokens(ctx, now.Unix()); err != nil {
		return err
	}
	_, err := s.queries.DeleteUnusedOAuthClients(ctx, now.Add(-clientGrace).Unix())
	return err
}

// RunCleanup calls Cleanup every hour until ctx ends.
func (s *Service) RunCleanup(ctx context.Context, onErr func(error)) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if err := s.Cleanup(ctx); err != nil && ctx.Err() == nil {
			onErr(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Service) inTx(ctx context.Context, fn func(q *db.Queries) error) error {
	tx, err := s.conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(s.queries.WithTx(tx)); err != nil {
		return err
	}
	return tx.Commit()
}

// checkPKCE compares the S256 challenge with the verifier (RFC 7636).
func checkPKCE(verifier, challenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	want := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(want), []byte(challenge)) == 1
}

func randomToken(prefix string) string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

func hash(s string) []byte {
	sum := sha256.Sum256([]byte(s))
	return sum[:]
}
