// Package users manages the people who may use the server, their passwords
// and their browser sessions.
package users

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/nicklasos/telegram-mcp/internal/db"
)

const (
	minPasswordLen = 10
	maxPasswordLen = 72 // bcrypt limit
	sessionTTL     = 30 * 24 * time.Hour
	// DefaultCost is the bcrypt cost for password hashes.
	DefaultCost = 12
)

var usernameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,31}$`)

var (
	// ErrBadCredentials is returned for an unknown user or a wrong password.
	ErrBadCredentials = errors.New("wrong username or password")
	// ErrNotFound means the user does not exist.
	ErrNotFound = errors.New("user not found")
	// ErrNoSession means the session cookie is unknown or expired.
	ErrNoSession = errors.New("not logged in")
)

// User is a person who may log in.
type User struct {
	ID        int64
	Username  string
	CreatedAt time.Time
}

// Session is a logged-in browser.
type Session struct {
	UserID    int64
	Username  string
	CSRFToken string
}

// Service stores users and sessions.
type Service struct {
	queries *db.Queries
	cost    int
	now     func() time.Time
	// dummyHash keeps login timing the same for unknown usernames.
	dummyHash []byte
}

// NewService returns a Service backed by conn.
func NewService(conn *sql.DB) *Service { return NewServiceWithCost(conn, DefaultCost) }

// NewServiceWithCost uses another bcrypt cost; tests use bcrypt.MinCost.
func NewServiceWithCost(conn *sql.DB, cost int) *Service {
	dummy, _ := bcrypt.GenerateFromPassword([]byte("not-a-real-password"), cost)
	return &Service{queries: db.New(conn), cost: cost, now: time.Now, dummyHash: dummy}
}

// ValidateUsername checks a username: 2-32 characters, lowercase letters,
// digits, dot, dash or underscore, starting with a letter or digit.
func ValidateUsername(name string) error {
	if !usernameRe.MatchString(name) {
		return errors.New("username must be 2-32 characters: a-z, 0-9, dot, dash, underscore, starting with a letter or digit")
	}
	return nil
}

// ValidatePassword checks password length.
func ValidatePassword(pw string) error {
	if len(pw) < minPasswordLen {
		return fmt.Errorf("password must be at least %d characters", minPasswordLen)
	}
	if len(pw) > maxPasswordLen {
		return fmt.Errorf("password must be at most %d bytes", maxPasswordLen)
	}
	return nil
}

// Create adds a user.
func (s *Service) Create(ctx context.Context, username, password string) (User, error) {
	username = strings.ToLower(strings.TrimSpace(username))
	if err := ValidateUsername(username); err != nil {
		return User{}, err
	}
	if err := ValidatePassword(password); err != nil {
		return User{}, err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), s.cost)
	if err != nil {
		return User{}, err
	}
	row, err := s.queries.CreateUser(ctx, db.CreateUserParams{Username: username, PasswordHash: string(hash)})
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return User{}, fmt.Errorf("user %s already exists", username)
		}
		return User{}, err
	}
	return User{ID: row.ID, Username: row.Username, CreatedAt: row.CreatedAt}, nil
}

// Authenticate checks a username and password.
func (s *Service) Authenticate(ctx context.Context, username, password string) (User, error) {
	row, err := s.queries.GetUserByUsername(ctx, strings.ToLower(strings.TrimSpace(username)))
	if errors.Is(err, sql.ErrNoRows) {
		_ = bcrypt.CompareHashAndPassword(s.dummyHash, []byte(password))
		return User{}, ErrBadCredentials
	}
	if err != nil {
		return User{}, err
	}
	if bcrypt.CompareHashAndPassword([]byte(row.PasswordHash), []byte(password)) != nil {
		return User{}, ErrBadCredentials
	}
	return User{ID: row.ID, Username: row.Username, CreatedAt: row.CreatedAt}, nil
}

// SetPassword changes a user's password and logs out all their browsers.
func (s *Service) SetPassword(ctx context.Context, username, password string) error {
	if err := ValidatePassword(password); err != nil {
		return err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), s.cost)
	if err != nil {
		return err
	}
	username = strings.ToLower(strings.TrimSpace(username))
	n, err := s.queries.UpdateUserPassword(ctx, db.UpdateUserPasswordParams{PasswordHash: string(hash), Username: username})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	row, err := s.queries.GetUserByUsername(ctx, username)
	if err != nil {
		return err
	}
	return s.queries.DeleteUserWebSessions(ctx, row.ID)
}

// Delete removes a user with their sessions, Telegram accounts and allowed
// chats.
func (s *Service) Delete(ctx context.Context, username string) error {
	n, err := s.queries.DeleteUser(ctx, strings.ToLower(strings.TrimSpace(username)))
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// Get returns a user by username.
func (s *Service) Get(ctx context.Context, username string) (User, error) {
	row, err := s.queries.GetUserByUsername(ctx, strings.ToLower(strings.TrimSpace(username)))
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	return User{ID: row.ID, Username: row.Username, CreatedAt: row.CreatedAt}, nil
}

// List returns all users.
func (s *Service) List(ctx context.Context) ([]User, error) {
	rows, err := s.queries.ListUsers(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]User, 0, len(rows))
	for _, r := range rows {
		out = append(out, User{ID: r.ID, Username: r.Username, CreatedAt: r.CreatedAt})
	}
	return out, nil
}

// CreateSession starts a browser session and returns the cookie value.
func (s *Service) CreateSession(ctx context.Context, userID int64) (string, error) {
	_ = s.queries.DeleteExpiredWebSessions(ctx, s.now())
	token := randomToken()
	err := s.queries.CreateWebSession(ctx, db.CreateWebSessionParams{
		TokenHash: hashToken(token),
		UserID:    userID,
		CsrfToken: randomToken(),
		ExpiresAt: s.now().Add(sessionTTL),
	})
	return token, err
}

// SessionFor looks up the session for a cookie value.
func (s *Service) SessionFor(ctx context.Context, token string) (Session, error) {
	if token == "" {
		return Session{}, ErrNoSession
	}
	row, err := s.queries.GetWebSession(ctx, hashToken(token))
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNoSession
	}
	if err != nil {
		return Session{}, err
	}
	if s.now().After(row.ExpiresAt) {
		_ = s.queries.DeleteWebSession(ctx, hashToken(token))
		return Session{}, ErrNoSession
	}
	return Session{UserID: row.UserID, Username: row.Username, CSRFToken: row.CsrfToken}, nil
}

// DeleteSession logs a browser out.
func (s *Service) DeleteSession(ctx context.Context, token string) error {
	return s.queries.DeleteWebSession(ctx, hashToken(token))
}

func randomToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func hashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}
