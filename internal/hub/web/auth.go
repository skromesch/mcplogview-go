package web

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/oidc"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

const (
	attemptCookie = "hub_attempt"
	formCookie    = "hub_login" // ties the login form to the browser
	formLife      = sessionLife
	maxNext       = 1024

	reasonLocked = "locked"
)

var (
	msgAgain = lang.T("The sign-in failed or took too long. Start again with the link “Sign in again”.", "A belépés nem sikerült, vagy túl sokáig tartott. Kezdd újra az „Új belépés” hivatkozással.")
	msgDown  = lang.T("The sign-in provider is not available now. Try again later.", "A belépési szolgáltató most nem érhető el. Próbáld újra később.")
)

// localPath returns s if it is a path on this site to go to after a sign-in,
// else "/". Browsers read a backslash as a slash and skip control characters,
// so anything unusual is refused.
func localPath(s string) string {
	if len(s) > maxNext || !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") {
		return "/"
	}
	for _, c := range []byte(s) {
		if c <= ' ' || c > '~' || c == '\\' {
			return "/"
		}
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "" || u.Host != "" || u.Path == "/login" || u.Path == "/logout" || strings.HasPrefix(u.Path, "/auth/") {
		return "/"
	}
	return s
}

type loginData struct {
	Providers []loginLink
	Local     bool
	FormCSRF  string
	Next      string
	Message   string
}

type loginLink struct{ Label, URL, Logo string } // Logo: a static file, or none

func (h *Handler) loginPage(w http.ResponseWriter, r *http.Request) {
	next := localPath(r.URL.Query().Get("next"))
	if _, err := h.session(r); err == nil {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	h.showLogin(w, r, http.StatusOK, next, "")
}

func (h *Handler) showLogin(w http.ResponseWriter, r *http.Request, status int, next, msg string) {
	d := loginData{Local: h.admin != nil, Next: next, Message: msg}
	for _, p := range h.d.Settings.Providers {
		// A link and not a form: form-action would stop the redirect.
		l := loginLink{Label: p.Label, URL: "/auth/" + p.ID + "/start"}
		if logo := "login-" + p.Kind + ".svg"; staticFiles[logo].content != nil {
			l.Logo = logo
		}
		if next != "/" {
			l.URL += "?next=" + url.QueryEscape(next)
		}
		d.Providers = append(d.Providers, l)
	}
	if d.Local {
		c, err := r.Cookie(formCookie)
		if err != nil || len(c.Value) != len(rand.Text()) {
			c = h.cookie(formCookie, rand.Text(), "/login", formLife, http.SameSiteStrictMode)
			http.SetCookie(w, c)
		}
		d.FormCSRF = h.formCSRF(c.Value)
	}
	h.render(w, r, status, "login.html", lang.T("Sign in", "Belépés"), d)
}

// formCSRF is the value the login form must send along with its cookie.
func (h *Handler) formCSRF(cookie string) string {
	mac := hmac.New(sha256.New, h.key)
	mac.Write([]byte("login form " + cookie))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (h *Handler) localLogin(w http.ResponseWriter, r *http.Request) {
	if h.admin == nil {
		h.notFound(w, r)
		return
	}
	if !h.parseForm(w, r, h.formWait) {
		return
	}
	c, err := r.Cookie(formCookie)
	if h.foreign(r) || err != nil || !hmac.Equal([]byte(r.PostForm.Get("csrf")), []byte(h.formCSRF(c.Value))) {
		h.errorPage(w, r, http.StatusForbidden, msgCSRF)
		return
	}
	next := localPath(r.PostForm.Get("next"))
	res, named := h.admin.try(r.PostForm.Get("user"), r.PostForm.Get("password"), h.clientAddr(r), h.d.Now())
	// The name as typed is not kept: people type passwords into that field.
	user := ""
	if named {
		user = store.LocalAdminID
	}
	switch res {
	case loginOK:
		h.signIn(w, r, "local", store.User{ID: store.LocalAdminID}, next)
	case loginLocked:
		h.auditLogin(r, "local", user, reasonLocked)
		h.showLogin(w, r, http.StatusTooManyRequests, next, lang.T("Too many failed attempts. Wait 15 minutes, then try again.", "Túl sok hibás próbálkozás. Várj 15 percet, majd próbáld újra."))
	default:
		h.auditLogin(r, "local", user, "wrong name or password")
		h.showLogin(w, r, http.StatusUnauthorized, next, lang.T("Wrong user name or password.", "Hibás felhasználónév vagy jelszó."))
	}
}

func (h *Handler) startLogin(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("provider")
	if !h.d.OIDC.Has(id) {
		h.notFound(w, r)
		return
	}
	to, a, err := h.d.OIDC.Start(id)
	if err != nil {
		h.d.Log.Error("sign-in through "+id+" could not start", err)
		h.errorPage(w, r, http.StatusBadGateway, msgDown)
		return
	}
	v, err := h.seal(attempt{a, []byte(localPath(r.URL.Query().Get("next")))})
	if err != nil {
		h.d.Log.Error("sign-in through "+id+" could not start", err)
		h.errorPage(w, r, http.StatusInternalServerError, msgInternal)
		return
	}
	http.SetCookie(w, h.cookie(attemptCookie, v, "/auth/", oidc.AttemptLife, http.SameSiteLaxMode))
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func (h *Handler) finishLogin(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("provider")
	if !h.d.OIDC.Has(id) {
		h.notFound(w, r)
		return
	}
	q := r.URL.Query()
	a, ok := h.takeAttempt(r, id, q.Get("state"))
	if !ok {
		h.auditLogin(r, id, "", "no such attempt")
		h.errorPage(w, r, http.StatusBadRequest, msgAgain)
		return
	}
	http.SetCookie(w, h.cookie(attemptCookie, "", "/auth/", 0, http.SameSiteLaxMode))
	u, err := h.d.OIDC.Finish(r.Context(), a.Attempt, q)
	if err != nil {
		h.d.Log.Error("sign-in through "+id+" failed", err)
		if errors.Is(err, oidc.ErrUnavailable) {
			h.auditLogin(r, id, "", "provider not available")
			h.errorPage(w, r, http.StatusBadGateway, msgDown)
			return
		}
		h.auditLogin(r, id, "", "refused by the provider or a check")
		h.errorPage(w, r, http.StatusBadRequest, msgAgain)
		return
	}
	if u, err = h.d.Store.UpsertLogin(u); err != nil {
		h.d.Log.Error("the sign-in could not be saved", err)
		h.auditLogin(r, id, "", "internal error")
		h.errorPage(w, r, http.StatusInternalServerError, msgInternal)
		return
	}
	h.signIn(w, r, id, u, localPath(string(a.Next)))
}

// takeAttempt returns the attempt of this browser that belongs to the callback
// and marks it as used. A callback that does not fit leaves the attempt alone,
// so a link on another site cannot spoil a sign-in.
func (h *Handler) takeAttempt(r *http.Request, provider, state string) (attempt, bool) {
	c, err := r.Cookie(attemptCookie)
	if err != nil {
		return attempt{}, false
	}
	a, err := h.open(c.Value)
	now := h.d.Now()
	if err != nil || a.Provider != provider || !now.Before(a.Expiry) || a.State == "" || !hmac.Equal([]byte(a.State), []byte(state)) {
		return attempt{}, false
	}
	return a, h.used.claim(a.State, clientNet(h.clientAddr(r)), a.Expiry, now)
}

// signIn gives the browser a new session in place of its old one.
func (h *Handler) signIn(w http.ResponseWriter, r *http.Request, provider string, u store.User, next string) {
	refuse := func() {
		h.auditLogin(r, provider, u.ID, "disabled")
		h.errorPage(w, r, http.StatusForbidden, lang.T("A system administrator has blocked your access. If you think this is a mistake, contact them.", "A hozzáférésedet egy rendszeradmin letiltotta. Ha szerinted ez tévedés, fordulj hozzá."))
	}
	if u.Disabled {
		refuse()
		return
	}
	id, _, err := h.d.Store.CreateSession(u.ID)
	if errors.Is(err, store.ErrNotFound) { // disabled or removed a moment ago
		refuse()
		return
	}
	if err != nil {
		h.d.Log.Error("the session could not be made", err)
		h.auditLogin(r, provider, u.ID, "internal error")
		h.errorPage(w, r, http.StatusInternalServerError, msgInternal)
		return
	}
	if c, err := r.Cookie(sessionCookie); err == nil {
		if err := h.d.Store.DeleteSession(c.Value); err != nil {
			h.d.Log.Error("the previous session could not be deleted", err)
		}
	}
	h.auditLogin(r, provider, u.ID, "")
	http.SetCookie(w, h.cookie(sessionCookie, id, "/", sessionLife, http.SameSiteLaxMode))
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (h *Handler) logout(w http.ResponseWriter, r *http.Request) {
	l := loginFrom(r.Context())
	if err := h.d.Store.DeleteSession(l.id); err != nil {
		h.d.Log.Error("the session could not be deleted", err)
		h.errorPage(w, r, http.StatusInternalServerError, msgInternal)
		return
	}
	h.audit(store.AuditRow{User: l.user.ID, Action: "logout", Result: "ok"})
	http.SetCookie(w, h.cookie(sessionCookie, "", "/", 0, http.SameSiteLaxMode))
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// auditLogin records a sign-in, refused if there is a reason. The reason is a
// fixed text: nothing a client or provider sent goes into the row. Refusals
// that anybody can cause at will get one row per client network and window, and
// a second one with the count of the others once the window is over.
func (h *Handler) auditLogin(r *http.Request, provider, user, reason string) {
	now, addr := h.d.Now(), h.clientAddr(r)
	row := func(provider, addr, user, reason string) store.AuditRow {
		return store.AuditRow{User: user, Action: "login", Result: "refused", Args: "provider=" + provider + " addr=" + addr + " reason=" + reason}
	}
	for _, o := range h.refused.over(now) {
		w := row(o.provider, o.net.String(), o.user, o.reason)
		w.Args += fmt.Sprintf(" repeated=%d", o.left)
		h.audit(w)
	}
	switch {
	case reason == "":
		h.audit(store.AuditRow{User: user, Action: "login", Result: "ok", Args: "provider=" + provider + " addr=" + addr.String()})
	case user != "" && reason != reasonLocked, // bounded by the lock or needs an account
		h.refused.first(refusal{clientNet(addr), provider, user, reason}, now):
		h.audit(row(provider, addr.String(), user, reason))
	}
}

func (h *Handler) audit(row store.AuditRow) {
	if err := h.d.Store.Audit(row); err != nil {
		h.d.Log.Error("the audit row could not be written", err)
	}
}
