package web

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

var (
	tokenDays = []int{30, 90, 180, 365}
	tokenLife = 90 // the default, in days
)

type tokenRow struct {
	store.Token
	Owner, State string
	Live         bool
}

type lifetime struct {
	Days     int
	Selected bool
}

type tokensData struct {
	problem
	Own, Others []tokenRow
	All         bool // Others is for system administrators only
	Lifetimes   []lifetime
	Form        url.Values

	// Only in the answer to the request that made a token.
	Secret, SecretName string
	Connect            []connection
}

func (h *Handler) tokensPage(w http.ResponseWriter, r *http.Request) {
	h.showTokens(w, r, http.StatusOK, tokensData{})
}

func (h *Handler) showTokens(w http.ResponseWriter, r *http.Request, code int, d tokensData) {
	u := userFrom(r.Context())
	users := []store.User{u}
	if d.All = u.SysAdmin; d.All {
		var err error
		if users, err = h.d.Store.Users(); err != nil {
			h.internal(w, r, "the users could not be read", err)
			return
		}
	}
	for _, o := range users {
		tokens, err := h.d.Store.Tokens(o.ID)
		if err != nil {
			h.internal(w, r, "the tokens could not be read", err)
			return
		}
		slices.Reverse(tokens)
		for _, t := range tokens {
			row := tokenRow{Token: t, Owner: h.userLabel(o), State: lang.T("valid", "érvényes"), Live: true}
			if t.Revoked {
				row.State, row.Live = lang.T("revoked", "visszavonva"), false
			} else if h.d.Now().After(t.Expires) {
				row.State, row.Live = lang.T("expired", "lejárt"), false
			}
			if o.ID == u.ID {
				d.Own = append(d.Own, row)
			} else {
				d.Others = append(d.Others, row)
			}
		}
	}
	days, _ := strconv.Atoi(r.PostForm.Get("days"))
	if d.Secret != "" || !slices.Contains(tokenDays, days) {
		days = tokenLife
	}
	for _, n := range tokenDays {
		d.Lifetimes = append(d.Lifetimes, lifetime{n, n == days})
	}
	if d.Secret == "" {
		d.Form = r.PostForm
	}
	h.render(w, r, code, "tokens.html", lang.T("Tokens", "Tokenek"), d)
}

// createToken shows the secret in its answer, the only place it ever appears;
// that is why there is no redirect.
func (h *Handler) createToken(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	name := strings.TrimSpace(r.PostForm.Get("name"))
	days, err := strconv.Atoi(r.PostForm.Get("days"))
	refuse := func(msg string) { h.showTokens(w, r, http.StatusBadRequest, tokensData{problem: problem{msg}}) }
	if !store.ValidName(name) {
		refuse(msgName)
		return
	}
	if err != nil || !slices.Contains(tokenDays, days) {
		refuse(lang.T("Choose an expiry from the list.", "Válassz lejáratot a listából."))
		return
	}
	// Before the token is made: a failure later would lose it.
	projects, err := h.visible(u)
	if err != nil {
		h.internal(w, r, "the projects could not be read", err)
		return
	}
	secret, t, err := h.d.Store.CreateToken(u.ID, name, days)
	if err != nil {
		h.internal(w, r, "the token could not be created", err)
		return
	}
	h.auditChange(r, "", "token create", fmt.Sprintf("id=%d name=%q days=%d", t.ID, t.Name, days))
	d := tokensData{Secret: secret, SecretName: t.Name}
	for _, rows := range projects {
		for _, p := range rows {
			d.Connect = append(d.Connect, connect(h.d.Settings.PublicURL, p.ID, secret))
		}
	}
	slices.SortFunc(d.Connect, func(a, b connection) int { return cmp.Compare(a.ID, b.ID) })
	h.showTokens(w, r, http.StatusOK, d)
}

func (h *Handler) revokeToken(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		h.notFound(w, r)
		return
	}
	args := "id=" + itoa(id)
	if u.SysAdmin {
		if owner := h.tokenOwner(id); owner != "" {
			args += " owner=" + owner
		}
	}
	if err := h.d.Store.RevokeToken(id, u.ID, u.SysAdmin); errors.Is(err, store.ErrNotFound) {
		h.notFound(w, r)
		return
	} else if err != nil {
		h.internal(w, r, "the token could not be revoked", err)
		return
	}
	h.auditChange(r, "", "token revoke", args)
	done(w, r, "/tokens", "token-revoked")
}

// tokenOwner is for the audit row only, so a failure must not stop the
// revocation.
func (h *Handler) tokenOwner(id int64) string {
	users, err := h.d.Store.Users()
	if err != nil {
		return ""
	}
	for _, o := range users {
		tokens, err := h.d.Store.Tokens(o.ID)
		if err == nil && slices.ContainsFunc(tokens, func(t store.Token) bool { return t.ID == id }) {
			return o.ID
		}
	}
	return ""
}

// tokenTable is what the template token-rows shows.
type tokenTable struct {
	Rows  []tokenRow
	Owner bool
	CSRF  string
}

func (d tokensData) List(others bool, csrf string) tokenTable {
	if others {
		return tokenTable{d.Others, true, csrf}
	}
	return tokenTable{d.Own, false, csrf}
}
