package web

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

var (
	msgLastAdmin  = lang.T("This is the last working system administrator, so they cannot be blocked or demoted. Give somebody else system administrator rights first.", "Ez az utolsó működő rendszeradmin, ezért nem tiltható le és nem fokozható le. Előbb adj rendszeradmin jogot valaki másnak.")
	msgOwnRow     = lang.T("You cannot block your own access or take away your own system administrator rights. Ask another system administrator to do it.", "A saját hozzáférésedet nem tilthatod le, és a saját rendszeradmin jogodat nem veheted el. Kérj meg rá egy másik rendszeradmint.")
	msgLocalAdmin = lang.T("The rights of the local administrator come from the settings of the server and cannot be changed here.", "A helyi admin jogát a szerver beállításai adják, itt nem módosítható.")
)

type userRow struct {
	store.User
	Provider    string
	Own, Local  bool
	Unavailable bool // cannot sign in with the providers configured now
}

func (h *Handler) providerLabel(id string) string {
	if id == "local" {
		return lang.T("local administrator", "helyi admin")
	}
	if p, ok := h.provider(id); ok {
		return p.Label
	}
	return id
}

// userLabel names a user for administrators. Names are not unique and come
// from the provider, so the address or id goes with them.
func (h *Handler) userLabel(u store.User) string {
	if u.ID == store.LocalAdminID {
		return u.Name
	}
	who := u.Email
	if who == "" {
		who = u.Subject
	} else if !u.EmailUsable {
		who += lang.T(" not verified", " nem ellenőrzött")
	}
	return fmt.Sprintf("%s (%s, %s)", u.Name, who, h.providerLabel(u.Provider))
}

func (h *Handler) usersPage(w http.ResponseWriter, r *http.Request) {
	h.showUsers(w, r, http.StatusOK, "")
}

func (h *Handler) showUsers(w http.ResponseWriter, r *http.Request, code int, msg string) {
	users, err := h.d.Store.Users()
	if err != nil {
		h.internal(w, r, "the users could not be read", err)
		return
	}
	d := struct {
		problem
		List            *listView
		Row             *userRow // the selected one
		Admins, Blocked int
	}{problem: problem{msg}, List: newList(r, "/users", lang.T("Users", "Felhasználók"))}
	id, asked := r.PathValue("id"), true // of a change that was refused
	if id == "" {
		id, asked = r.URL.Query().Get("id"), r.URL.Query().Has("id")
	}
	g := &listGroup{}
	for _, u := range users {
		row := userRow{User: u, Provider: h.providerLabel(u.Provider), Own: u.ID == userFrom(r.Context()).ID,
			Local: u.ID == store.LocalAdminID, Unavailable: !h.d.Settings.Accepts(u)}
		it := listItem{Name: u.Name, Sub: row.Address(), Dot: "ok", State: lang.T("allowed", "engedélyezve"), URL: d.List.at("id", u.ID), On: u.ID == id}
		if it.Sub == "" {
			it.Sub = row.Provider // names are not unique
		}
		if u.SysAdmin {
			d.Admins++
			it.Note = lang.T("system administrator", "rendszeradmin")
		}
		switch {
		case u.Disabled:
			d.Blocked++
			it.Dot, it.State, it.Note = "bad", "", lang.T("blocked", "letiltva")
		case row.Unavailable:
			it.Dot, it.State, it.Note = "warn", "", lang.T("cannot sign in", "nem tud belépni")
		}
		it.Text = strings.Join([]string{u.Name, it.Sub, row.Provider, it.State, it.Note}, " ")
		if g.Items = append(g.Items, it); it.On {
			d.Row = &row
		}
	}
	d.List.Groups = append(d.List.Groups, g)
	d.List.done()
	d.List.Find = lang.T("Filter ", "Szűrés ") + lang.Count(d.List.Total, "user", "users", "felhasználó között")
	title := lang.T("Users", "Felhasználók")
	if d.Row != nil {
		d.List.pick("id", id)
		title = d.Row.Name + lang.T(", users", ", felhasználók")
	} else if asked && code == http.StatusOK {
		h.notFound(w, r)
		return
	}
	h.render(w, r, code, "users.html", title, d)
}

// Address is the user's e-mail address; anybody can claim one that the
// provider did not verify, so that goes with it.
func (u userRow) Address() string {
	if u.Email != "" && !u.EmailUsable {
		return u.Email + lang.T(" (not verified)", " (nem ellenőrzött)")
	}
	return u.Email
}

// lastAdmin reports whether nobody could administer the hub without id. The
// store has the last word on it; this is for the message, which comes before
// the one about the own row.
func (h *Handler) lastAdmin(users []store.User, id string) bool {
	if h.d.Settings.LocalAdmin() {
		return false
	}
	target := false
	for _, u := range users {
		if !u.SysAdmin || u.Disabled {
			continue
		}
		if u.ID == id {
			target = true
		} else if h.d.Settings.Accepts(u) {
			return false
		}
	}
	return target
}

func (h *Handler) setDisabled(w http.ResponseWriter, r *http.Request) {
	h.changeUser(w, r, true, h.d.Store.SetDisabled, [2]string{"user enable", "user disable"})
}

func (h *Handler) setSysAdmin(w http.ResponseWriter, r *http.Request) {
	h.changeUser(w, r, false, h.d.Store.SetSysAdmin, [2]string{"sysadmin revoke", "sysadmin grant"})
}

// changeUser sets a flag of a user to the form's value, 0 or 1. takes is the
// value that takes something away; actions are the audit actions for 0 and 1.
func (h *Handler) changeUser(w http.ResponseWriter, r *http.Request, takes bool, set func(string, bool) error, actions [2]string) {
	v := r.PostForm.Get("value")
	if v != "0" && v != "1" {
		h.showUsers(w, r, http.StatusBadRequest, lang.T("The submitted form is invalid.", "A beküldött űrlap hibás."))
		return
	}
	on, action := v == "1", actions[v[0]-'0']
	// Two administrators may take the right from each other at the same time:
	// the second one has lost it by now.
	h.change.Lock()
	defer h.change.Unlock()
	actor, err := h.d.Store.User(userFrom(r.Context()).ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		h.internal(w, r, "the user could not be read", err)
		return
	}
	if err != nil || !actor.SysAdmin || actor.Disabled {
		h.forbidden(w, r)
		return
	}
	u, err := h.d.Store.User(r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		h.notFound(w, r)
		return
	}
	if err != nil {
		h.internal(w, r, "the user could not be read", err)
		return
	}
	if on == takes {
		users, err := h.d.Store.Users()
		if err != nil {
			h.internal(w, r, "the users could not be read", err)
			return
		}
		msg := ""
		switch {
		case u.ID == store.LocalAdminID:
			msg = msgLocalAdmin
		case h.lastAdmin(users, u.ID):
			msg = msgLastAdmin
		case u.ID == actor.ID:
			msg = msgOwnRow
		}
		if msg != "" {
			h.showUsers(w, r, http.StatusConflict, msg)
			return
		}
	}
	switch err := set(u.ID, on); {
	case errors.Is(err, store.ErrLastAdmin):
		h.showUsers(w, r, http.StatusConflict, msgLastAdmin)
	case errors.Is(err, store.ErrLocalAdmin):
		h.showUsers(w, r, http.StatusConflict, msgLocalAdmin)
	case errors.Is(err, store.ErrNotFound):
		h.notFound(w, r)
	case err != nil:
		h.internal(w, r, "the user could not be changed", err)
	default:
		h.auditChange(r, "", action, fmt.Sprintf("user=%s name=%q", u.ID, u.Name))
		doneAt(w, r, "/users", "saved", "id", u.ID)
	}
}
