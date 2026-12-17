package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/nicklasos/telegram-mcp/internal/oauth"
)

// OAuth checks and answers authorization requests (oauth.Server).
type OAuth interface {
	ParseAuthorize(ctx context.Context, v url.Values) (*oauth.AuthRequest, error)
	Approve(ctx context.Context, ar *oauth.AuthRequest, userID int64) (string, error)
	Deny(ar *oauth.AuthRequest) string
	ErrorRedirect(e *oauth.AuthError) string
	Resource() string
}

// Connections lists and ends a user's connected apps (oauth.Service).
type Connections interface {
	Grants(ctx context.Context, userID int64) ([]oauth.Grant, error)
	Disconnect(ctx context.Context, userID, grantID int64) error
}

// authorizeParams are the request parameters the consent form carries back.
var authorizeParams = []string{
	"response_type", "client_id", "redirect_uri", "state", "scope",
	"code_challenge", "code_challenge_method", "resource",
}

type consent struct {
	AppName      string
	Destination  string
	Params       url.Values
	Accounts     int
	ChatsAllowed int
}

// authorizePage asks the logged-in user whether an app may read their chats.
func (h *handler) authorizePage(w http.ResponseWriter, r *http.Request) {
	ar, ok := h.parseAuthorize(w, r, r.URL.Query())
	if !ok {
		return
	}
	sess := sessionFrom(r.Context())
	c := consent{
		AppName: ar.Client.Name, Destination: oauth.RedirectLabel(ar.RedirectURI),
		Params: url.Values{},
	}
	for _, k := range authorizeParams {
		if v := r.URL.Query().Get(k); v != "" {
			c.Params.Set(k, v)
		}
	}
	list, err := h.accounts.List(r.Context(), sess.UserID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	c.Accounts = len(list)
	for _, a := range list {
		n, err := h.accounts.CountAllowedChats(r.Context(), a.ID)
		if err != nil {
			h.serverError(w, r, err)
			return
		}
		c.ChatsAllowed += int(n)
	}
	// The form's answer redirects to the app, so the page may send the
	// browser there.
	w.Header().Set("Content-Security-Policy", cspWithFormAction("'self' "+oauth.RedirectOrigin(ar.RedirectURI)))
	h.render(w, r, "authorize", http.StatusOK, view{Title: "Allow " + ar.Client.Name, Data: c})
}

// authorize records the user's answer and sends the browser back to the app.
func (h *handler) authorize(w http.ResponseWriter, r *http.Request) {
	v := url.Values{}
	for _, k := range authorizeParams {
		if val := r.PostFormValue(k); val != "" {
			v.Set(k, val)
		}
	}
	ar, ok := h.parseAuthorize(w, r, v)
	if !ok {
		return
	}
	if r.PostFormValue("decision") != "allow" {
		http.Redirect(w, r, h.oauth.Deny(ar), http.StatusSeeOther)
		return
	}
	sess := sessionFrom(r.Context())
	target, err := h.oauth.Approve(r.Context(), ar, sess.UserID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	h.log.Info("app connected", "user", sess.Username, "client_id", ar.Client.ID, "app", ar.Client.Name)
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// parseAuthorize checks the request. Problems the app can handle go back to
// it; the rest (unknown app, wrong redirect address) are shown here.
func (h *handler) parseAuthorize(w http.ResponseWriter, r *http.Request, v url.Values) (*oauth.AuthRequest, bool) {
	ar, err := h.oauth.ParseAuthorize(r.Context(), v)
	if err == nil {
		return ar, true
	}
	var ae *oauth.AuthError
	if !errors.As(err, &ae) {
		h.serverError(w, r, err)
		return nil, false
	}
	if ae.RedirectURI != "" {
		http.Redirect(w, r, h.oauth.ErrorRedirect(ae), http.StatusSeeOther)
		return nil, false
	}
	h.render(w, r, "authorize", http.StatusBadRequest, view{Title: "Cannot connect", Error: ae.Description})
	return nil, false
}

type connectPage struct {
	MCPURL string
	Grants []oauth.Grant
}

// connectPage shows the connector address and the connected apps.
func (h *handler) connectPage(w http.ResponseWriter, r *http.Request) {
	grants, err := h.connections.Grants(r.Context(), sessionFrom(r.Context()).UserID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	h.render(w, r, "connect", http.StatusOK, view{Title: "Connect", Data: connectPage{MCPURL: h.oauth.Resource(), Grants: grants}})
}

func (h *handler) disconnect(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	err = h.connections.Disconnect(r.Context(), sessionFrom(r.Context()).UserID, id)
	switch {
	case errors.Is(err, oauth.ErrNotFound):
		h.flash(w, "That app was already disconnected.")
	case err != nil:
		h.serverError(w, r, err)
		return
	default:
		h.flash(w, "Disconnected. The app can no longer read your chats; remove the connector there too.")
	}
	http.Redirect(w, r, "/connect", http.StatusSeeOther)
}
