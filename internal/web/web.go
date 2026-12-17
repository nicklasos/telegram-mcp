// Package web serves the browser pages: log in, link Telegram accounts and
// choose which chats the MCP tools may read.
package web

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"rsc.io/qr"

	"github.com/nicklasos/telegram-mcp/internal/accounts"
	"github.com/nicklasos/telegram-mcp/internal/telegram"
	"github.com/nicklasos/telegram-mcp/internal/users"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// Logins runs Telegram logins (telegram.Logins).
type Logins interface {
	StartQR(userID int64)
	StartPhone(userID int64, phone string)
	Submit(userID int64, value string) error
	State(userID int64) (telegram.LoginState, bool)
	Cancel(userID int64)
}

// Telegram reads from linked accounts (telegram.Pool).
type Telegram interface {
	Dialogs(ctx context.Context, accountID int64, fresh bool) ([]telegram.Dialog, error)
	Logout(ctx context.Context, accountID int64) error
}

// Deps is what the pages need.
type Deps struct {
	Users     *users.Service
	Accounts  *accounts.Service
	Logins    Logins
	Telegram  Telegram
	Log       *slog.Logger
	PublicURL string
	// TrustProxy uses X-Real-IP (set by nginx) as the client address.
	TrustProxy bool
	// SetupToken opens the first-run setup page (/setup?token=...) while the
	// server has no users. Empty disables it.
	SetupToken string
	// OAuth and Connections serve the consent and Connect pages.
	OAuth       OAuth
	Connections Connections
}

type handler struct {
	users      *users.Service
	accounts   *accounts.Service
	logins     Logins
	tg         Telegram
	log        *slog.Logger
	origin     string
	secure     bool
	trustProxy bool
	pages      map[string]*template.Template
	loginLimit *limiter
	setupToken string
	setupMu    sync.Mutex

	oauth       OAuth
	connections Connections
}

// New returns the web handler. It panics if the embedded templates are
// broken, which tests catch.
func New(d Deps) http.Handler {
	u, err := url.Parse(d.PublicURL)
	if err != nil {
		panic(err)
	}
	h := &handler{
		users: d.Users, accounts: d.Accounts, logins: d.Logins, tg: d.Telegram, log: d.Log,
		origin: u.Scheme + "://" + u.Host, secure: u.Scheme == "https", trustProxy: d.TrustProxy,
		pages: parsePages(), loginLimit: newLimiter(10, 15*time.Minute),
		setupToken: d.SetupToken, oauth: d.OAuth, connections: d.Connections,
	}

	static, _ := fs.Sub(staticFS, "static")
	mux := http.NewServeMux()
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	mux.HandleFunc("GET /login", h.loginPage)
	mux.HandleFunc("POST /login", h.login)
	mux.HandleFunc("POST /logout", h.requireUser(h.logout))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/accounts", http.StatusSeeOther)
	})
	mux.HandleFunc("GET /accounts", h.requireUser(h.accountsPage))
	mux.HandleFunc("POST /accounts/{id}/default", h.requireUser(h.makeDefault))
	mux.HandleFunc("POST /accounts/{id}/unlink", h.requireUser(h.unlink))
	mux.HandleFunc("GET /accounts/{id}/chats", h.requireUser(h.chatsPage))
	mux.HandleFunc("POST /accounts/{id}/chats", h.requireUser(h.saveChats))
	mux.HandleFunc("GET /link", h.requireUser(h.linkPage))
	mux.HandleFunc("POST /link/qr", h.requireUser(h.linkQR))
	mux.HandleFunc("POST /link/phone", h.requireUser(h.linkPhone))
	mux.HandleFunc("POST /link/answer", h.requireUser(h.linkAnswer))
	mux.HandleFunc("POST /link/cancel", h.requireUser(h.linkCancel))
	mux.HandleFunc("GET /link/state", h.requireUser(h.linkState))
	mux.HandleFunc("GET /link/qr.png", h.requireUser(h.linkQRImage))
	mux.HandleFunc("GET /setup", h.setupPage)
	mux.HandleFunc("POST /setup", h.setup)
	mux.HandleFunc("GET /admin/users", h.requireAdmin(h.usersPage))
	mux.HandleFunc("POST /admin/users", h.requireAdmin(h.createUser))
	mux.HandleFunc("POST /admin/users/{name}/password", h.requireAdmin(h.resetPassword))
	mux.HandleFunc("POST /admin/users/{name}/admin", h.requireAdmin(h.setAdmin))
	mux.HandleFunc("POST /admin/users/{name}/delete", h.requireAdmin(h.deleteUser))
	mux.HandleFunc("GET /oauth/authorize", h.requireUser(h.authorizePage))
	mux.HandleFunc("POST /oauth/authorize", h.requireUser(h.authorize))
	mux.HandleFunc("GET /connect", h.requireUser(h.connectPage))
	mux.HandleFunc("POST /connect/{id}/disconnect", h.requireUser(h.disconnect))
	return securityHeaders(h.sameOrigin(mux))
}

func parsePages() map[string]*template.Template {
	funcs := template.FuncMap{
		"kindLabel": kindLabel,
		"date": func(t time.Time) string {
			if t.IsZero() {
				return ""
			}
			return t.Format("2006-01-02")
		},
	}
	pages := map[string]*template.Template{}
	for _, name := range []string{"login", "accounts", "link", "chats", "setup", "users", "authorize", "connect"} {
		pages[name] = template.Must(template.New("layout.html").Funcs(funcs).
			ParseFS(templateFS, "templates/layout.html", "templates/"+name+".html"))
	}
	return pages
}

// view is the data every page gets.
type view struct {
	Nav     string // the menu item to highlight
	Title   string
	User    string
	IsAdmin bool
	CSRF    string
	Flash   string
	Error   string
	Data    any
}

func (h *handler) render(w http.ResponseWriter, r *http.Request, page string, status int, v view) {
	sess := sessionFrom(r.Context())
	v.User, v.IsAdmin, v.CSRF = sess.Username, sess.IsAdmin, sess.CSRFToken
	v.Nav = navFor(r.URL.Path)
	if v.Flash == "" {
		v.Flash = h.takeFlash(w, r)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := h.pages[page].Execute(w, v); err != nil {
		h.log.Error("render page", "page", page, "error", err)
	}
}

// navFor names the menu item a page belongs to.
func navFor(path string) string {
	switch {
	case strings.HasPrefix(path, "/accounts"), strings.HasPrefix(path, "/link"):
		return "accounts"
	case strings.HasPrefix(path, "/connect"), strings.HasPrefix(path, "/oauth"):
		return "connect"
	case strings.HasPrefix(path, "/admin"):
		return "users"
	}
	return ""
}

func (h *handler) serverError(w http.ResponseWriter, r *http.Request, err error) {
	h.log.Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err)
	http.Error(w, "Something went wrong on the server.", http.StatusInternalServerError)
}

// --- login ---

func (h *handler) loginPage(w http.ResponseWriter, r *http.Request) {
	if has, err := h.users.HasUsers(r.Context()); err == nil && !has {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	h.render(w, r, "login", http.StatusOK, view{Title: "Log in", Data: r.URL.Query().Get("next")})
}

func (h *handler) login(w http.ResponseWriter, r *http.Request) {
	username := strings.ToLower(strings.TrimSpace(r.PostFormValue("username")))
	next := r.PostFormValue("next")
	keys := []string{"u:" + username, "ip:" + h.clientIP(r)}
	if h.loginLimit.blocked(keys...) {
		h.render(w, r, "login", http.StatusTooManyRequests, view{Title: "Log in", Error: "Too many failed attempts. Wait 15 minutes and try again.", Data: next})
		return
	}
	user, err := h.users.Authenticate(r.Context(), username, r.PostFormValue("password"))
	if errors.Is(err, users.ErrBadCredentials) {
		h.loginLimit.fail(keys...)
		h.log.Warn("failed login", "username", username, "ip", h.clientIP(r))
		h.render(w, r, "login", http.StatusUnauthorized, view{Title: "Log in", Error: "Wrong username or password.", Data: next})
		return
	}
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	h.loginLimit.reset(keys[0])
	token, err := h.users.CreateSession(r.Context(), user.ID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	h.setSessionCookie(w, token, sessionMaxAge)
	http.Redirect(w, r, safeNext(next), http.StatusSeeOther)
}

func (h *handler) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		_ = h.users.DeleteSession(r.Context(), c.Value)
	}
	h.setSessionCookie(w, "", -time.Second)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// --- accounts ---

type accountRow struct {
	accounts.Account
	Chats int64
}

func (h *handler) accountsPage(w http.ResponseWriter, r *http.Request) {
	sess := sessionFrom(r.Context())
	list, err := h.accounts.List(r.Context(), sess.UserID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	rows := make([]accountRow, 0, len(list))
	for _, a := range list {
		n, err := h.accounts.CountAllowedChats(r.Context(), a.ID)
		if err != nil {
			h.serverError(w, r, err)
			return
		}
		rows = append(rows, accountRow{Account: a, Chats: n})
	}
	h.render(w, r, "accounts", http.StatusOK, view{Title: "Telegram accounts", Data: rows})
}

// ownAccount loads the account in the URL if it belongs to the user.
func (h *handler) ownAccount(w http.ResponseWriter, r *http.Request) (accounts.Account, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return accounts.Account{}, false
	}
	acct, err := h.accounts.Get(r.Context(), sessionFrom(r.Context()).UserID, id)
	if errors.Is(err, accounts.ErrNotFound) {
		http.NotFound(w, r)
		return accounts.Account{}, false
	}
	if err != nil {
		h.serverError(w, r, err)
		return accounts.Account{}, false
	}
	return acct, true
}

func (h *handler) makeDefault(w http.ResponseWriter, r *http.Request) {
	acct, ok := h.ownAccount(w, r)
	if !ok {
		return
	}
	if err := h.accounts.SetDefault(r.Context(), acct.UserID, acct.ID); err != nil {
		h.serverError(w, r, err)
		return
	}
	h.flash(w, acct.Label()+" is now the default account.")
	http.Redirect(w, r, "/accounts", http.StatusSeeOther)
}

func (h *handler) unlink(w http.ResponseWriter, r *http.Request) {
	acct, ok := h.ownAccount(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	logoutErr := h.tg.Logout(ctx, acct.ID)
	cancel()
	if err := h.accounts.Delete(r.Context(), acct.UserID, acct.ID); err != nil {
		h.serverError(w, r, err)
		return
	}
	if logoutErr != nil {
		h.log.Warn("telegram logout on unlink failed", "account_id", acct.ID, "error", logoutErr)
		h.flash(w, "Unlinked "+acct.Label()+". The server could not end its Telegram session: remove “telegram-mcp” in Telegram → Settings → Devices.")
	} else {
		h.flash(w, "Unlinked "+acct.Label()+" and ended the server's Telegram session.")
	}
	http.Redirect(w, r, "/accounts", http.StatusSeeOther)
}

// --- chats ---

type chatRow struct {
	telegram.Dialog
	Ref     string
	Allowed bool
	Missing bool // allowed, but not in the loaded chat list
}

type chatsData struct {
	Account  accounts.Account
	Rows     []chatRow
	Selected int
	Capped   bool
	Problem  string
	Relink   bool
}

func (h *handler) chatsPage(w http.ResponseWriter, r *http.Request) {
	acct, ok := h.ownAccount(w, r)
	if !ok {
		return
	}
	allowed, err := h.accounts.AllowedChats(r.Context(), acct.ID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	data := chatsData{Account: acct, Selected: len(allowed)}

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	dialogs, err := h.tg.Dialogs(ctx, acct.ID, r.URL.Query().Get("refresh") == "1")
	if err != nil {
		data.Problem, data.Relink = h.telegramProblem(acct, err)
	}
	data.Capped = len(dialogs) >= telegram.MaxDialogs

	isAllowed := map[string]bool{}
	for _, c := range allowed {
		isAllowed[c.Ref()] = true
	}
	seen := map[string]bool{}
	for _, d := range dialogs {
		ref := d.Ref()
		seen[ref] = true
		data.Rows = append(data.Rows, chatRow{Dialog: d, Ref: ref, Allowed: isAllowed[ref]})
	}
	for _, c := range allowed {
		if !seen[c.Ref()] {
			data.Rows = append(data.Rows, chatRow{Dialog: telegram.Dialog{Chat: c}, Ref: c.Ref(), Allowed: true, Missing: true})
		}
	}
	h.render(w, r, "chats", http.StatusOK, view{Title: "Chats for " + acct.Label(), Data: data})
}

func (h *handler) saveChats(w http.ResponseWriter, r *http.Request) {
	acct, ok := h.ownAccount(w, r)
	if !ok {
		return
	}
	allowed, err := h.accounts.AllowedChats(r.Context(), acct.ID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	known := map[string]accounts.Chat{}
	for _, c := range allowed {
		known[c.Ref()] = c
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	dialogs, err := h.tg.Dialogs(ctx, acct.ID, false)
	if err != nil {
		problem, _ := h.telegramProblem(acct, err)
		h.flash(w, "Nothing was saved. "+problem)
		http.Redirect(w, r, "/accounts/"+strconv.FormatInt(acct.ID, 10)+"/chats", http.StatusSeeOther)
		return
	}
	for _, d := range dialogs {
		known[d.Ref()] = d.Chat // fresh title and access hash
	}

	var chosen []accounts.Chat
	seen := map[string]bool{}
	for _, ref := range r.PostForm["chat"] {
		if c, ok := known[ref]; ok && !seen[ref] {
			seen[ref] = true
			chosen = append(chosen, c)
		}
	}
	if err := h.accounts.SetAllowedChats(r.Context(), acct.ID, chosen); err != nil {
		h.serverError(w, r, err)
		return
	}
	h.flash(w, fmt.Sprintf("Saved. AI apps can read %d %s from %s.", len(chosen), plural(len(chosen), "chat", "chats"), acct.Label()))
	http.Redirect(w, r, "/accounts", http.StatusSeeOther)
}

// telegramProblem explains a failed Telegram call and says whether the
// account must be linked again.
func (h *handler) telegramProblem(acct accounts.Account, err error) (string, bool) {
	var re *telegram.RelinkError
	if errors.As(err, &re) {
		return "Telegram no longer accepts this account's session: " + re.Reason + ". Link it again.", true
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "Telegram took too long to answer. Try again in a minute.", false
	}
	h.log.Warn("load telegram chats", "account_id", acct.ID, "error", err)
	return "Could not load the chat list from Telegram. Try again in a minute.", false
}

// --- linking ---

var phoneRe = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

func normalizePhone(s string) (string, bool) {
	s = strings.Map(func(r rune) rune {
		if strings.ContainsRune(" -()./", r) {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	if strings.HasPrefix(s, "00") {
		s = "+" + s[2:]
	}
	return s, phoneRe.MatchString(s)
}

type linkData struct {
	State  telegram.LoginState
	Active bool
	Phone  string
}

func (h *handler) linkPage(w http.ResponseWriter, r *http.Request) {
	st, active := h.logins.State(sessionFrom(r.Context()).UserID)
	h.render(w, r, "link", http.StatusOK, view{Title: "Link a Telegram account", Data: linkData{State: st, Active: active}})
}

func (h *handler) linkQR(w http.ResponseWriter, r *http.Request) {
	h.logins.StartQR(sessionFrom(r.Context()).UserID)
	http.Redirect(w, r, "/link", http.StatusSeeOther)
}

func (h *handler) linkPhone(w http.ResponseWriter, r *http.Request) {
	phone, ok := normalizePhone(r.PostFormValue("phone"))
	if !ok {
		h.render(w, r, "link", http.StatusUnprocessableEntity, view{
			Title: "Link a Telegram account",
			Error: "Enter the phone number in international format, starting with + and the country code, for example +380501234567.",
			Data:  linkData{Phone: r.PostFormValue("phone")},
		})
		return
	}
	h.logins.StartPhone(sessionFrom(r.Context()).UserID, phone)
	http.Redirect(w, r, "/link", http.StatusSeeOther)
}

func (h *handler) linkAnswer(w http.ResponseWriter, r *http.Request) {
	value := r.PostFormValue("answer")
	if value == "" {
		http.Redirect(w, r, "/link", http.StatusSeeOther)
		return
	}
	if err := h.logins.Submit(sessionFrom(r.Context()).UserID, value); err != nil {
		h.flash(w, "The login was not waiting for that. Check where it is now.")
	}
	http.Redirect(w, r, "/link", http.StatusSeeOther)
}

func (h *handler) linkCancel(w http.ResponseWriter, r *http.Request) {
	h.logins.Cancel(sessionFrom(r.Context()).UserID)
	to := "/link"
	if r.PostFormValue("to") == "accounts" {
		to = "/accounts"
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func (h *handler) linkState(w http.ResponseWriter, r *http.Request) {
	st, _ := h.logins.State(sessionFrom(r.Context()).UserID)
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"step":%q,"version":%d}`, st.Step, st.Version)
}

func (h *handler) linkQRImage(w http.ResponseWriter, r *http.Request) {
	st, ok := h.logins.State(sessionFrom(r.Context()).UserID)
	if !ok || st.Step != telegram.StepQR || st.QRURL == "" {
		http.NotFound(w, r)
		return
	}
	code, err := qr.Encode(st.QRURL, qr.M)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	code.Scale = 6
	w.Header().Set("Content-Type", "image/png")
	_, _ = w.Write(code.PNG())
}

// --- helpers ---

func kindLabel(kind string) string {
	switch kind {
	case telegram.KindDM:
		return "Direct"
	case telegram.KindBot:
		return "Bot"
	case telegram.KindSaved:
		return "Saved"
	case telegram.KindGroup, telegram.KindSupergroup:
		return "Group"
	case telegram.KindChannel:
		return "Channel"
	}
	return kind
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
