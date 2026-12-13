package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/auth/qrlogin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/nicklasos/telegram-mcp/internal/accounts"
)

// Login steps, as shown by the web page.
const (
	StepWorking  = "working"  // talking to Telegram, nothing to do
	StepQR       = "qr"       // scan QRURL in the Telegram app
	StepCode     = "code"     // enter the login code
	StepPassword = "password" // enter the cloud password (2FA)
	StepDone     = "done"
	StepFailed   = "failed"
)

const (
	loginTimeout  = 10 * time.Minute
	maxBadAnswers = 5
)

// ErrNotWaiting means the login is not asking for a code or password now.
var ErrNotWaiting = errors.New("the login is not waiting for input")

// LoginState is what the web page shows about a login in progress.
type LoginState struct {
	Step string
	// QRURL is the tg://login link to show as a QR code (StepQR).
	QRURL string
	// CodeSentTo says where Telegram sent the code (StepCode).
	CodeSentTo string
	// PasswordHint is the user's own 2FA hint (StepPassword).
	PasswordHint string
	// Message is a problem with the last answer, or why the login failed.
	Message string
	// Account is the linked account's label (StepDone).
	Account   string
	AccountID int64
	// Version changes whenever the state does.
	Version int
}

// LinkFunc stores a logged-in account.
type LinkFunc func(ctx context.Context, userID int64, p accounts.Profile, session []byte) (accounts.LinkResult, error)

// Logins runs at most one Telegram login per user. Codes and passwords pass
// straight to Telegram and are never stored or logged.
type Logins struct {
	cfg      Config
	link     LinkFunc
	onLinked func(accountID int64)
	log      *slog.Logger
	base     context.Context

	mu       sync.Mutex
	attempts map[int64]*attempt
}

type attempt struct {
	mu     sync.Mutex
	state  LoginState
	input  chan string
	cancel context.CancelFunc
	done   chan struct{}
}

// NewLogins returns a login manager. onLinked runs after an account is
// stored (to drop an old client of a relinked account).
func NewLogins(ctx context.Context, cfg Config, link LinkFunc, onLinked func(int64), log *slog.Logger) *Logins {
	return &Logins{cfg: cfg, link: link, onLinked: onLinked, log: log, base: ctx, attempts: map[int64]*attempt{}}
}

// StartQR starts a QR code login for the user, replacing any other.
func (l *Logins) StartQR(userID int64) { l.start(userID, "") }

// StartPhone starts a phone number login for the user, replacing any other.
func (l *Logins) StartPhone(userID int64, phone string) { l.start(userID, phone) }

// State returns the user's current login, if any.
func (l *Logins) State(userID int64) (LoginState, bool) {
	l.mu.Lock()
	a := l.attempts[userID]
	l.mu.Unlock()
	if a == nil {
		return LoginState{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state, true
}

// Submit passes the login code or cloud password the login is asking for.
func (l *Logins) Submit(userID int64, value string) error {
	l.mu.Lock()
	a := l.attempts[userID]
	l.mu.Unlock()
	if a == nil {
		return ErrNotWaiting
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state.Step != StepCode && a.state.Step != StepPassword {
		return ErrNotWaiting
	}
	select {
	case a.input <- value:
	default:
		return ErrNotWaiting
	}
	a.state.Step, a.state.Message = StepWorking, ""
	a.state.Version++
	return nil
}

// Cancel stops and forgets the user's login.
func (l *Logins) Cancel(userID int64) {
	l.mu.Lock()
	a := l.attempts[userID]
	delete(l.attempts, userID)
	l.mu.Unlock()
	if a != nil {
		a.cancel()
		<-a.done
	}
}

func (l *Logins) start(userID int64, phone string) {
	l.Cancel(userID)
	ctx, cancel := context.WithTimeout(l.base, loginTimeout)
	a := &attempt{
		state:  LoginState{Step: StepWorking, Version: 1},
		input:  make(chan string, 1),
		cancel: cancel,
		done:   make(chan struct{}),
	}
	l.mu.Lock()
	l.attempts[userID] = a
	l.mu.Unlock()
	go l.run(ctx, a, userID, phone)
}

func (a *attempt) set(f func(s *LoginState)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f(&a.state)
	a.state.Version++
}

func (a *attempt) wait(ctx context.Context) (string, error) {
	select {
	case v := <-a.input:
		return v, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (l *Logins) run(ctx context.Context, a *attempt, userID int64, phone string) {
	defer close(a.done)
	defer a.cancel()

	storage := new(session.StorageMemory)
	dispatcher := tg.NewUpdateDispatcher()
	loggedIn := qrlogin.OnLoginToken(dispatcher)
	client := telegram.NewClient(l.cfg.AppID, l.cfg.APIHash, l.cfg.options(storage, dispatcher))

	err := client.Run(ctx, func(ctx context.Context) error {
		var err error
		if phone == "" {
			err = l.qrFlow(ctx, client, a, loggedIn)
		} else {
			err = l.phoneFlow(ctx, client, a, phone)
		}
		if errors.Is(err, auth.ErrPasswordAuthNeeded) || tgerr.Is(err, "SESSION_PASSWORD_NEEDED") {
			err = l.passwordFlow(ctx, client, a)
		}
		if err != nil {
			return err
		}

		self, err := client.Self(ctx)
		if err != nil {
			return fmt.Errorf("get own profile: %w", err)
		}
		data, err := storage.Bytes(nil)
		if err != nil {
			return fmt.Errorf("read session: %w", err)
		}
		res, err := l.link(ctx, userID, profileOf(self), data)
		if err != nil {
			return &userError{msg: err.Error()}
		}
		if l.onLinked != nil {
			l.onLinked(res.Account.ID)
		}
		l.log.Info("telegram account linked", "user_id", userID, "account_id", res.Account.ID, "new", res.Created)
		a.set(func(s *LoginState) {
			*s = LoginState{Step: StepDone, Account: res.Account.Label(), AccountID: res.Account.ID, Version: s.Version}
		})
		return nil
	})
	if err != nil {
		msg := loginMessage(err)
		if ctx.Err() == nil || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			l.log.Warn("telegram login failed", "user_id", userID, "reason", reason(err))
		}
		a.set(func(s *LoginState) {
			*s = LoginState{Step: StepFailed, Message: msg, Version: s.Version}
		})
	}
}

func (l *Logins) qrFlow(ctx context.Context, client *telegram.Client, a *attempt, loggedIn qrlogin.LoggedIn) error {
	_, err := client.QR().Auth(ctx, loggedIn, func(_ context.Context, token qrlogin.Token) error {
		a.set(func(s *LoginState) { s.Step, s.QRURL, s.Message = StepQR, token.URL(), "" })
		return nil
	})
	return err
}

func (l *Logins) phoneFlow(ctx context.Context, client *telegram.Client, a *attempt, phone string) error {
	sent, err := client.Auth().SendCode(ctx, phone, auth.SendCodeOptions{})
	if err != nil {
		return err
	}
	code, ok := sent.(*tg.AuthSentCode)
	if !ok {
		return nil // *tg.AuthSentCodeSuccess: already logged in
	}
	to := "by SMS"
	if _, inApp := code.Type.(*tg.AuthSentCodeTypeApp); inApp {
		to = "in the Telegram app (look for a message from Telegram)"
	}
	a.set(func(s *LoginState) { s.Step, s.CodeSentTo = StepCode, to })

	for bad := 0; ; {
		value, err := a.wait(ctx)
		if err != nil {
			return err
		}
		_, err = client.Auth().SignIn(ctx, phone, strings.TrimSpace(value), code.PhoneCodeHash)
		var signUp *auth.SignUpRequired
		switch {
		case err == nil, errors.Is(err, auth.ErrPasswordAuthNeeded):
			return err
		case errors.As(err, &signUp):
			return &userError{msg: "This phone number has no Telegram account."}
		case tgerr.Is(err, "PHONE_CODE_INVALID", "PHONE_CODE_EMPTY"):
			if bad++; bad >= maxBadAnswers {
				return &userError{msg: "Too many wrong codes. Start again."}
			}
			a.set(func(s *LoginState) { s.Step, s.Message = StepCode, "That code is not right. Try again." })
		default:
			return err
		}
	}
}

func (l *Logins) passwordFlow(ctx context.Context, client *telegram.Client, a *attempt) error {
	pw, err := client.API().AccountGetPassword(ctx)
	if err != nil {
		return err
	}
	a.set(func(s *LoginState) { s.Step, s.PasswordHint, s.Message = StepPassword, pw.Hint, "" })

	for bad := 0; ; {
		value, err := a.wait(ctx)
		if err != nil {
			return err
		}
		_, err = client.Auth().Password(ctx, value)
		if !errors.Is(err, auth.ErrPasswordInvalid) {
			return err
		}
		if bad++; bad >= maxBadAnswers {
			return &userError{msg: "Too many wrong passwords. Start again."}
		}
		a.set(func(s *LoginState) { s.Step, s.Message = StepPassword, "Wrong password. Try again." })
	}
}

func profileOf(u *tg.User) accounts.Profile {
	return accounts.Profile{
		TgUserID:    u.ID,
		Phone:       u.Phone,
		Username:    u.Username,
		DisplayName: strings.TrimSpace(u.FirstName + " " + u.LastName),
	}
}

// userError is a message meant for the person logging in.
type userError struct{ msg string }

func (e *userError) Error() string { return e.msg }

// loginMessage explains a failed login in plain words.
func loginMessage(err error) string {
	var ue *userError
	if errors.As(err, &ue) {
		return ue.msg
	}
	if d, ok := tgerr.AsFloodWait(err); ok {
		return fmt.Sprintf("Telegram asks to wait %s before trying again.", d.Round(time.Second))
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "The login took too long. Start again."
	case errors.Is(err, context.Canceled):
		return "The login was cancelled."
	case tgerr.Is(err, "PHONE_NUMBER_INVALID"):
		return "That phone number is not valid. Use the international format, for example +380501234567."
	case tgerr.Is(err, "PHONE_NUMBER_BANNED"):
		return "Telegram has banned this phone number."
	case tgerr.Is(err, "PHONE_NUMBER_FLOOD", "PHONE_PASSWORD_FLOOD"):
		return "Telegram blocked login attempts for this number for now. Try again later."
	case tgerr.Is(err, "PHONE_CODE_EXPIRED"):
		return "The code expired. Start again."
	case tgerr.Is(err, "API_ID_INVALID", "API_ID_PUBLISHED_FLOOD"):
		return "The server's Telegram API credentials were refused. Ask the admin to check TELEGRAM_APP_ID and TELEGRAM_API_HASH."
	}
	return "The login failed (" + reason(err) + "). Start again."
}
