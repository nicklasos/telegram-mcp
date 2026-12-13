// Package accounts stores linked Telegram accounts, their encrypted sessions
// and the chats each account allows the MCP tools to read.
package accounts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"

	"github.com/nicklasos/telegram-mcp/internal/db"
	"github.com/nicklasos/telegram-mcp/internal/secret"
)

// Account status values.
const (
	StatusOK          = "ok"
	StatusNeedsRelink = "needs_relink"
)

// Peer types, as Telegram has them.
const (
	PeerUser    = "user"
	PeerChat    = "chat"
	PeerChannel = "channel"
)

var (
	// ErrNotFound means the account does not exist or belongs to another user.
	ErrNotFound = errors.New("telegram account not found")
	// ErrSessionUnreadable means the stored session cannot be decrypted,
	// usually because ENCRYPTION_KEY changed. Linking again fixes it.
	ErrSessionUnreadable = errors.New("stored Telegram session cannot be decrypted (was ENCRYPTION_KEY changed?)")
)

// Account is a linked Telegram account, without its session.
type Account struct {
	ID           int64
	UserID       int64
	TgUserID     int64
	Phone        string
	Username     string
	DisplayName  string
	IsDefault    bool
	Status       string
	StatusReason string
}

// Label is how the account is shown: @username, else name, else phone.
func (a Account) Label() string {
	switch {
	case a.Username != "":
		return "@" + a.Username
	case a.DisplayName != "":
		return a.DisplayName
	default:
		return a.Phone
	}
}

// Profile is what Telegram says about the account that just logged in.
type Profile struct {
	TgUserID    int64
	Phone       string
	Username    string
	DisplayName string
}

// Chat is a chat the account allows the tools to read.
type Chat struct {
	PeerType   string // PeerUser, PeerChat or PeerChannel
	PeerID     int64
	AccessHash int64
	Kind       string // dm, bot, group, supergroup, channel, saved
	Title      string
	Username   string
}

// Ref is the typed reference used by the tools, e.g. "channel:123".
func (c Chat) Ref() string { return c.PeerType + ":" + strconv.FormatInt(c.PeerID, 10) }

// Service stores accounts and allowed chats.
type Service struct {
	conn    *sql.DB
	queries *db.Queries
	box     *secret.Box
}

// NewService returns a Service backed by conn.
func NewService(conn *sql.DB, box *secret.Box) *Service {
	return &Service{conn: conn, queries: db.New(conn), box: box}
}

// LinkResult says what Link did.
type LinkResult struct {
	Account Account
	Created bool // false means an existing link got a fresh session
}

// Link stores a Telegram account and its session for userID. A Telegram
// account already linked to this user gets the new session; one linked to
// another user is refused. A user's first account becomes their default.
func (s *Service) Link(ctx context.Context, userID int64, p Profile, session []byte) (LinkResult, error) {
	if p.TgUserID == 0 || len(session) == 0 {
		return LinkResult{}, errors.New("accounts: profile and session are required")
	}
	enc, err := s.box.Seal(session, aad(p.TgUserID))
	if err != nil {
		return LinkResult{}, err
	}

	tx, err := s.conn.BeginTx(ctx, nil)
	if err != nil {
		return LinkResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)

	existing, err := q.GetAccountByTgUser(ctx, p.TgUserID)
	switch {
	case err == nil:
		if existing.UserID != userID {
			return LinkResult{}, errors.New("this Telegram account is already linked by another user")
		}
		if err := q.UpdateAccountProfile(ctx, db.UpdateAccountProfileParams{
			Phone: p.Phone, Username: p.Username, DisplayName: p.DisplayName, SessionEnc: enc, ID: existing.ID,
		}); err != nil {
			return LinkResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return LinkResult{}, err
		}
		existing.Phone, existing.Username, existing.DisplayName = p.Phone, p.Username, p.DisplayName
		existing.Status, existing.StatusReason = StatusOK, ""
		return LinkResult{Account: fromRow(existing)}, nil
	case !errors.Is(err, sql.ErrNoRows):
		return LinkResult{}, err
	}

	count, err := q.CountAccountsByUser(ctx, userID)
	if err != nil {
		return LinkResult{}, err
	}
	isDefault := int64(0)
	if count == 0 {
		isDefault = 1
	}
	row, err := q.CreateAccount(ctx, db.CreateAccountParams{
		UserID: userID, TgUserID: p.TgUserID, Phone: p.Phone, Username: p.Username,
		DisplayName: p.DisplayName, IsDefault: isDefault, SessionEnc: enc,
	})
	if err != nil {
		return LinkResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return LinkResult{}, err
	}
	return LinkResult{Account: fromRow(row), Created: true}, nil
}

// List returns a user's accounts, default first.
func (s *Service) List(ctx context.Context, userID int64) ([]Account, error) {
	rows, err := s.queries.ListAccountsByUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]Account, 0, len(rows))
	for _, r := range rows {
		out = append(out, fromRow(r))
	}
	return out, nil
}

// Get returns one of the user's accounts.
func (s *Service) Get(ctx context.Context, userID, accountID int64) (Account, error) {
	row, err := s.queries.GetAccount(ctx, accountID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && row.UserID != userID) {
		return Account{}, ErrNotFound
	}
	if err != nil {
		return Account{}, err
	}
	return fromRow(row), nil
}

// Delete unlinks one of the user's accounts. If it was the default, the
// oldest remaining account becomes the default.
func (s *Service) Delete(ctx context.Context, userID, accountID int64) error {
	tx, err := s.conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)

	acct, err := q.GetAccount(ctx, accountID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && acct.UserID != userID) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if _, err := q.DeleteAccount(ctx, db.DeleteAccountParams{ID: accountID, UserID: userID}); err != nil {
		return err
	}
	if acct.IsDefault == 1 {
		next, err := q.FirstAccountOfUser(ctx, userID)
		if err == nil {
			if _, err := q.SetDefaultAccount(ctx, db.SetDefaultAccountParams{ID: next, UserID: userID}); err != nil {
				return err
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	return tx.Commit()
}

// SetDefault makes one of the user's accounts the default.
func (s *Service) SetDefault(ctx context.Context, userID, accountID int64) error {
	tx, err := s.conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	if err := q.ClearDefaultAccount(ctx, userID); err != nil {
		return err
	}
	n, err := q.SetDefaultAccount(ctx, db.SetDefaultAccountParams{ID: accountID, UserID: userID})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// SetStatus records whether an account's session works.
func (s *Service) SetStatus(ctx context.Context, accountID int64, status, reason string) error {
	return s.queries.SetAccountStatus(ctx, db.SetAccountStatusParams{Status: status, StatusReason: reason, ID: accountID})
}

// AllowedChats returns the chats an account allows.
func (s *Service) AllowedChats(ctx context.Context, accountID int64) ([]Chat, error) {
	rows, err := s.queries.ListAllowedChats(ctx, accountID)
	if err != nil {
		return nil, err
	}
	out := make([]Chat, 0, len(rows))
	for _, r := range rows {
		out = append(out, Chat{
			PeerType: r.PeerType, PeerID: r.PeerID, AccessHash: r.AccessHash,
			Kind: r.Kind, Title: r.Title, Username: r.Username,
		})
	}
	return out, nil
}

// CountAllowedChats returns how many chats an account allows.
func (s *Service) CountAllowedChats(ctx context.Context, accountID int64) (int64, error) {
	return s.queries.CountAllowedChats(ctx, accountID)
}

// SetAllowedChats replaces the chats an account allows.
func (s *Service) SetAllowedChats(ctx context.Context, accountID int64, chats []Chat) error {
	tx, err := s.conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	if err := q.DeleteAllowedChats(ctx, accountID); err != nil {
		return err
	}
	for _, c := range chats {
		switch c.PeerType {
		case PeerUser, PeerChat, PeerChannel:
		default:
			return fmt.Errorf("accounts: bad peer type %q", c.PeerType)
		}
		if err := q.InsertAllowedChat(ctx, db.InsertAllowedChatParams{
			AccountID: accountID, PeerType: c.PeerType, PeerID: c.PeerID, AccessHash: c.AccessHash,
			Kind: c.Kind, Title: c.Title, Username: c.Username,
		}); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Storage returns gotd session storage for an account, encrypting the
// session in the database.
func (s *Service) Storage(accountID int64) *SessionStorage {
	return &SessionStorage{svc: s, accountID: accountID}
}

// SessionStorage implements gotd's session.Storage on top of the database.
type SessionStorage struct {
	svc       *Service
	accountID int64
}

// LoadSession implements session.Storage.
func (st *SessionStorage) LoadSession(ctx context.Context) ([]byte, error) {
	row, err := st.svc.queries.GetAccountSession(ctx, st.accountID)
	if err != nil {
		return nil, err
	}
	plain, err := st.svc.box.Open(row.SessionEnc, aad(row.TgUserID))
	if err != nil {
		return nil, ErrSessionUnreadable
	}
	return plain, nil
}

// StoreSession implements session.Storage.
func (st *SessionStorage) StoreSession(ctx context.Context, data []byte) error {
	row, err := st.svc.queries.GetAccountSession(ctx, st.accountID)
	if err != nil {
		return err
	}
	enc, err := st.svc.box.Seal(data, aad(row.TgUserID))
	if err != nil {
		return err
	}
	return st.svc.queries.UpdateAccountSession(ctx, db.UpdateAccountSessionParams{SessionEnc: enc, ID: st.accountID})
}

func aad(tgUserID int64) []byte {
	return []byte("tg-session:" + strconv.FormatInt(tgUserID, 10))
}

func fromRow(r db.TelegramAccount) Account {
	return Account{
		ID: r.ID, UserID: r.UserID, TgUserID: r.TgUserID, Phone: r.Phone, Username: r.Username,
		DisplayName: r.DisplayName, IsDefault: r.IsDefault == 1, Status: r.Status, StatusReason: r.StatusReason,
	}
}
