package web

import (
	"context"
	"crypto/subtle"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/nicklasos/telegram-mcp/internal/users"
)

const (
	sessionCookie = "tgmcp_session"
	flashCookie   = "tgmcp_flash"
	sessionMaxAge = 30 * 24 * time.Hour
)

type ctxKey struct{}

func sessionFrom(ctx context.Context) users.Session {
	s, _ := ctx.Value(ctxKey{}).(users.Session)
	return s
}

// requireUser lets logged-in people through and sends others to /login.
// POSTs must also carry the session's CSRF token.
func (h *handler) requireUser(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, _ := r.Cookie(sessionCookie)
		var token string
		if c != nil {
			token = c.Value
		}
		sess, err := h.users.SessionFor(r.Context(), token)
		if err != nil {
			if !errors.Is(err, users.ErrNoSession) {
				h.serverError(w, r, err)
				return
			}
			if r.Method == http.MethodGet {
				http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
				return
			}
			http.Error(w, "You are logged out. Reload the page and log in again.", http.StatusForbidden)
			return
		}
		if r.Method == http.MethodPost {
			if subtle.ConstantTimeCompare([]byte(r.PostFormValue("csrf")), []byte(sess.CSRFToken)) != 1 {
				http.Error(w, "This form expired. Go back, reload the page and try again.", http.StatusForbidden)
				return
			}
		}
		next(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, sess)))
	}
}

// requireAdmin is requireUser for admins only.
func (h *handler) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return h.requireUser(func(w http.ResponseWriter, r *http.Request) {
		if !sessionFrom(r.Context()).IsAdmin {
			http.Error(w, "Only admins can open this page.", http.StatusForbidden)
			return
		}
		next(w, r)
	})
}

// sameOrigin rejects POSTs sent from other sites.
func (h *handler) sameOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
				http.Error(w, "cross-site request refused", http.StatusForbidden)
				return
			}
			if origin := r.Header.Get("Origin"); origin != "" && origin != h.origin {
				http.Error(w, "Request refused: it came from "+origin+", but this server's PUBLIC_URL is "+h.origin+". If that is this site, the admin needs to fix PUBLIC_URL.", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// cspWithFormAction is the pages' Content-Security-Policy; formAction lists
// where forms may send the browser.
func cspWithFormAction(formAction string) string {
	return "default-src 'self'; img-src 'self'; style-src 'self'; script-src 'self'; base-uri 'none'; " +
		"form-action " + formAction + "; frame-ancestors 'none'"
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Content-Security-Policy", cspWithFormAction("'self'"))
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "same-origin") // "no-referrer" makes browsers send Origin: null on form posts
		hd.Set("X-Frame-Options", "DENY")
		hd.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// setCookie sets an HttpOnly, SameSite=Lax cookie; Secure when PUBLIC_URL
// is https. A negative maxAge deletes it.
func (h *handler) setCookie(w http.ResponseWriter, name, value string, maxAge time.Duration) {
	//nolint:gosec // Secure is off only when PUBLIC_URL is plain http (local use).
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: "/", MaxAge: int(maxAge.Seconds()),
		HttpOnly: true, Secure: h.secure, SameSite: http.SameSiteLaxMode,
	})
}

func (h *handler) setSessionCookie(w http.ResponseWriter, value string, maxAge time.Duration) {
	h.setCookie(w, sessionCookie, value, maxAge)
}

// flash stores a one-time message for the next page.
func (h *handler) flash(w http.ResponseWriter, msg string) {
	h.setCookie(w, flashCookie, url.QueryEscape(msg), time.Minute)
}

func (h *handler) takeFlash(w http.ResponseWriter, r *http.Request) string {
	c, err := r.Cookie(flashCookie)
	if err != nil {
		return ""
	}
	h.setCookie(w, flashCookie, "", -time.Second)
	msg, _ := url.QueryUnescape(c.Value)
	return msg
}

func (h *handler) clientIP(r *http.Request) string { return ClientIP(h.trustProxy)(r) }

// ClientIP returns a function that gives a request's client address; with
// trustProxy it believes nginx's X-Real-IP header.
func ClientIP(trustProxy bool) func(*http.Request) string {
	return func(r *http.Request) string {
		if trustProxy {
			if ip := strings.TrimSpace(r.Header.Get("X-Real-IP")); ip != "" {
				return ip
			}
		}
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			return r.RemoteAddr
		}
		return host
	}
}

// safeNext keeps redirects after login on this site.
func safeNext(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/\\") {
		return "/accounts"
	}
	return next
}

// limiter counts failed logins per key in a fixed window.
type limiter struct {
	max    int
	window time.Duration
	now    func() time.Time

	mu    sync.Mutex
	fails map[string]*failWindow
}

type failWindow struct {
	start time.Time
	count int
}

func newLimiter(max int, window time.Duration) *limiter {
	return &limiter{max: max, window: window, now: time.Now, fails: map[string]*failWindow{}}
}

func (l *limiter) blocked(keys ...string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	for _, k := range keys {
		if f := l.fails[k]; f != nil && now.Sub(f.start) < l.window && f.count >= l.max {
			return true
		}
	}
	return false
}

func (l *limiter) fail(keys ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	for k, f := range l.fails { // drop old windows so the map stays small
		if now.Sub(f.start) >= l.window {
			delete(l.fails, k)
		}
	}
	for _, k := range keys {
		f := l.fails[k]
		if f == nil {
			f = &failWindow{start: now}
			l.fails[k] = f
		}
		f.count++
	}
}

func (l *limiter) reset(keys ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, k := range keys {
		delete(l.fails, k)
	}
}
