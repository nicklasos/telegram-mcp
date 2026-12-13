// Package telegram talks to Telegram as the user (MTProto, via gotd/td):
// linking accounts (QR code or phone login), keeping one client per linked
// account, and listing chats.
package telegram

import (
	"context"
	"errors"
	"runtime"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"golang.org/x/time/rate"

	"github.com/nicklasos/telegram-mcp/internal/accounts"
)

// ErrNeedsRelink means the account's session no longer works (logged out
// from another device, revoked, or unreadable). Linking it again fixes it.
var ErrNeedsRelink = errors.New("telegram account needs to be linked again")

// maxFloodWait is the longest FLOOD_WAIT the client sleeps through and
// retries once. Longer waits are returned as errors.
const maxFloodWait = 30 * time.Second

// Config is what every Telegram client needs.
type Config struct {
	AppID      int
	APIHash    string
	AppVersion string
	// RPS and Burst limit calls per account.
	RPS   float64
	Burst int
}

func (c Config) options(storage telegram.SessionStorage, updates telegram.UpdateHandler) telegram.Options {
	opts := telegram.Options{
		SessionStorage: storage,
		Middlewares:    []telegram.Middleware{rateLimit(rate.NewLimiter(rate.Limit(c.RPS), c.Burst))},
		Device: telegram.DeviceConfig{
			DeviceModel:   "telegram-mcp",
			SystemVersion: runtime.GOOS,
			AppVersion:    c.AppVersion,
		},
	}
	if updates != nil {
		opts.UpdateHandler = updates
	} else {
		opts.NoUpdates = true
	}
	return opts
}

// rateLimit waits for the limiter before every call and sleeps through a
// short FLOOD_WAIT once.
func rateLimit(l *rate.Limiter) telegram.Middleware {
	return telegram.MiddlewareFunc(func(next tg.Invoker) telegram.InvokeFunc {
		return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
			retried := false
			for {
				if err := l.Wait(ctx); err != nil {
					return err
				}
				err := next.Invoke(ctx, input, output)
				d, ok := tgerr.AsFloodWait(err)
				if !ok || retried || d > maxFloodWait {
					return err
				}
				retried = true
				t := time.NewTimer(d + time.Second)
				select {
				case <-t.C:
				case <-ctx.Done():
					t.Stop()
					return ctx.Err()
				}
			}
		}
	})
}

// RelinkError says why an account must be linked again. It matches
// ErrNeedsRelink with errors.Is.
type RelinkError struct{ Reason string }

func (e *RelinkError) Error() string { return ErrNeedsRelink.Error() + ": " + e.Reason }

// Is makes errors.Is(err, ErrNeedsRelink) true.
func (e *RelinkError) Is(target error) bool { return target == ErrNeedsRelink }

// relinkErrors are Telegram errors that mean the session is gone for good.
var relinkErrors = []string{
	"AUTH_KEY_UNREGISTERED", "AUTH_KEY_INVALID", "AUTH_KEY_DUPLICATED",
	"SESSION_REVOKED", "SESSION_EXPIRED",
	"USER_DEACTIVATED", "USER_DEACTIVATED_BAN",
}

// classify turns session-ending errors into a *RelinkError. Other errors are
// returned unchanged.
func classify(err error) error {
	switch {
	case err == nil, errors.Is(err, ErrNeedsRelink):
		return err
	case errors.Is(err, accounts.ErrSessionUnreadable):
		return &RelinkError{Reason: "the stored session cannot be decrypted (was ENCRYPTION_KEY changed?)"}
	case errors.Is(err, errNotAuthorized):
		return &RelinkError{Reason: "the session was logged out"}
	case tgerr.Is(err, relinkErrors...), auth.IsUnauthorized(err):
		return &RelinkError{Reason: "Telegram ended the session (" + reason(err) + ")"}
	}
	return err
}

// reason is a short description of err that is safe to store and show.
func reason(err error) string {
	var re *RelinkError
	if errors.As(err, &re) {
		return re.Reason
	}
	if rpc, ok := tgerr.As(err); ok {
		return rpc.Type
	}
	return err.Error()
}
