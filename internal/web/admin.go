package web

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/nicklasos/telegram-mcp/internal/users"
)

// --- first-run setup ---

type setupData struct {
	Token    string // valid token from the link, carried in the form
	Username string
	NoToken  bool // the server was started with users, or no token given
}

func (h *handler) validSetupToken(token string) bool {
	return h.setupToken != "" && subtle.ConstantTimeCompare([]byte(token), []byte(h.setupToken)) == 1
}

func (h *handler) setupPage(w http.ResponseWriter, r *http.Request) {
	has, err := h.users.HasUsers(r.Context())
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if has {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	token := r.URL.Query().Get("token")
	data := setupData{Token: token, NoToken: !h.validSetupToken(token)}
	if data.NoToken {
		data.Token = ""
	}
	h.render(w, r, "setup", http.StatusOK, view{Title: "Set up", Data: data})
}

func (h *handler) setup(w http.ResponseWriter, r *http.Request) {
	ipKey := "setup:" + h.clientIP(r)
	if h.loginLimit.blocked(ipKey) {
		http.Error(w, "Too many failed attempts. Wait 15 minutes and try again.", http.StatusTooManyRequests)
		return
	}
	token := r.PostFormValue("token")
	if !h.validSetupToken(token) {
		h.loginLimit.fail(ipKey)
		h.render(w, r, "setup", http.StatusForbidden, view{
			Title: "Set up", Error: "The setup link is not valid. Use the link from the server log.",
			Data: setupData{NoToken: true},
		})
		return
	}
	username := r.PostFormValue("username")
	form := setupData{Token: token, Username: username}
	password := r.PostFormValue("password")
	if password != r.PostFormValue("password2") {
		h.render(w, r, "setup", http.StatusUnprocessableEntity, view{Title: "Set up", Error: "The passwords do not match.", Data: form})
		return
	}

	h.setupMu.Lock()
	u, err := h.users.CreateFirstAdmin(r.Context(), username, password)
	h.setupMu.Unlock()
	switch {
	case errors.Is(err, users.ErrSetupDone):
		h.flash(w, "This server is already set up. Log in.")
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	case err != nil:
		if msg, ok := userMistake(err); ok {
			h.render(w, r, "setup", http.StatusUnprocessableEntity, view{Title: "Set up", Error: msg, Data: form})
			return
		}
		h.serverError(w, r, err)
		return
	}
	h.log.Info("first admin created on the setup page", "username", u.Username)
	session, err := h.users.CreateSession(r.Context(), u.ID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	h.setSessionCookie(w, session, sessionMaxAge)
	h.flash(w, "Welcome, "+u.Username+". You are the admin: add people on the Users page.")
	http.Redirect(w, r, "/accounts", http.StatusSeeOther)
}

// userMistake picks out errors caused by what was typed into a form.
func userMistake(err error) (string, bool) {
	msg := err.Error()
	for _, prefix := range []string{"username must", "password must", "user "} {
		if strings.HasPrefix(msg, prefix) {
			return strings.ToUpper(msg[:1]) + msg[1:] + ".", true
		}
	}
	if errors.Is(err, users.ErrLastAdmin) || errors.Is(err, users.ErrNotFound) {
		return strings.ToUpper(msg[:1]) + msg[1:] + ".", true
	}
	return "", false
}

// --- admin: users ---

type userRow struct {
	users.User
	Accounts int
	Self     bool
}

func (h *handler) usersPage(w http.ResponseWriter, r *http.Request) {
	list, err := h.users.List(r.Context())
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	me := sessionFrom(r.Context())
	rows := make([]userRow, 0, len(list))
	for _, u := range list {
		accts, err := h.accounts.List(r.Context(), u.ID)
		if err != nil {
			h.serverError(w, r, err)
			return
		}
		rows = append(rows, userRow{User: u, Accounts: len(accts), Self: u.ID == me.UserID})
	}
	h.render(w, r, "users", http.StatusOK, view{Title: "Users", Data: rows})
}

// adminDone flashes the outcome of an admin action and goes back to the list.
func (h *handler) adminDone(w http.ResponseWriter, r *http.Request, err error, ok string) {
	if err == nil {
		h.flash(w, ok)
	} else {
		msg, mistake := userMistake(err)
		if !mistake {
			h.serverError(w, r, err)
			return
		}
		h.flash(w, msg)
	}
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
}

func (h *handler) createUser(w http.ResponseWriter, r *http.Request) {
	admin := r.PostFormValue("admin") == "on"
	u, err := h.users.Create(r.Context(), r.PostFormValue("username"), r.PostFormValue("password"), admin)
	if err == nil {
		h.log.Info("user created on the web", "by", sessionFrom(r.Context()).Username, "username", u.Username, "admin", admin)
	}
	role := "user"
	if admin {
		role = "admin"
	}
	h.adminDone(w, r, err, "Created "+role+" "+u.Username+". They can log in at "+h.origin+"/login")
}

func (h *handler) resetPassword(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	err := h.users.SetPassword(r.Context(), name, r.PostFormValue("password"))
	if err == nil {
		h.log.Info("password reset on the web", "by", sessionFrom(r.Context()).Username, "username", name)
	}
	h.adminDone(w, r, err, "Changed the password of "+name+" and logged out their browsers.")
}

func (h *handler) setAdmin(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	admin := r.PostFormValue("admin") == "on"
	if !admin && strings.EqualFold(name, sessionFrom(r.Context()).Username) {
		h.adminDone(w, r, errors.New("user "+name+" is you: ask another admin to remove your admin rights"), "")
		return
	}
	err := h.users.SetAdmin(r.Context(), name, admin)
	ok := name + " is now an admin."
	if !admin {
		ok = name + " is no longer an admin."
	}
	if err == nil {
		h.log.Info("admin rights changed on the web", "by", sessionFrom(r.Context()).Username, "username", name, "admin", admin)
	}
	h.adminDone(w, r, err, ok)
}

func (h *handler) deleteUser(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if strings.EqualFold(name, sessionFrom(r.Context()).Username) {
		h.adminDone(w, r, errors.New("user "+name+" is you: ask another admin to delete your account"), "")
		return
	}
	if err := h.users.CheckDelete(r.Context(), name); err != nil {
		h.adminDone(w, r, err, "")
		return
	}
	u, err := h.users.Get(r.Context(), name)
	if err != nil {
		h.adminDone(w, r, err, "")
		return
	}

	// Log the server out of their Telegram accounts first, so the sessions
	// do not linger in their device lists.
	accts, err := h.accounts.List(r.Context(), u.ID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	var stuck []string
	for _, a := range accts {
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		if err := h.tg.Logout(ctx, a.ID); err != nil {
			h.log.Warn("telegram logout on user delete failed", "account_id", a.ID, "error", err)
			stuck = append(stuck, a.Label())
		}
		cancel()
	}
	if err := h.users.Delete(r.Context(), name); err != nil {
		h.adminDone(w, r, err, "")
		return
	}
	h.log.Info("user deleted on the web", "by", sessionFrom(r.Context()).Username, "username", u.Username)
	msg := "Deleted " + u.Username + "."
	if len(stuck) > 0 {
		msg += " The server could not log out of " + strings.Join(stuck, ", ") + ": remove “telegram-mcp” in Telegram → Settings → Devices."
	}
	h.adminDone(w, r, nil, msg)
}

// SetupURL is the link the server prints when it starts without users.
func SetupURL(publicURL, token string) string {
	return strings.TrimRight(publicURL, "/") + "/setup?token=" + url.QueryEscape(token)
}
