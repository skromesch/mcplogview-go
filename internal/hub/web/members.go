package web

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/skromesch/mcplogview-go/internal/hub/access"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/settings"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

const maxRuleValue = 320

// members is the list of rules of a project or group with the form for a new
// one; the template members shows it. It has email addresses, so it is only
// for admins of that project or group.
type members struct {
	Rows      []memberRow
	Action    string // where the form goes; a rule is deleted at Action/{id}/delete
	Providers []settings.Provider
	Form      url.Values
	Main      bool // the form is the main one of its page
}

type memberRow struct {
	ID                                int64
	Kind, Provider, Value, Role, Note string
	Inherited                         bool
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func (h *Handler) provider(id string) (settings.Provider, bool) {
	i := slices.IndexFunc(h.d.Settings.Providers, func(p settings.Provider) bool { return p.ID == id })
	if i < 0 {
		return settings.Provider{}, false
	}
	return h.d.Settings.Providers[i], true
}

func (h *Handler) memberRow(m store.Member) memberRow {
	row := memberRow{ID: m.ID, Kind: lang.T("e-mail address", "e-mail-cím"), Provider: m.Rule.Provider, Value: m.Rule.Value, Role: roleName(m.Rule.Role)}
	if m.Rule.Kind == access.KindIDPGroup {
		row.Kind = lang.T("company group", "céges csoport")
	}
	p, ok := h.provider(m.Rule.Provider)
	switch {
	case !ok:
		row.Note = lang.T("No effect: this provider is not configured.", "Nem hat: ez a szolgáltató nincs beállítva.")
	case m.Rule.Kind == access.KindEmail && p.Kind == settings.KindEntra && !p.TrustEmail:
		row.Note = lang.T("No effect: this provider does not give verified e-mail addresses. Use a company group.", "Nem hat: ez a szolgáltató nem ad ellenőrzött e-mail-címet. Használj céges csoportot.")
	}
	if ok {
		row.Provider = p.Label
	}
	return row
}

func (h *Handler) members(sc store.Scope, action string, form url.Values) (members, error) {
	out := members{Action: action, Providers: h.d.Settings.Providers, Form: form}
	rules, err := h.d.Store.Members(sc)
	if err != nil {
		return members{}, err
	}
	for _, m := range rules {
		out.Rows = append(out.Rows, h.memberRow(m))
	}
	return out, nil
}

func (h *Handler) projectMembers(w http.ResponseWriter, r *http.Request, p store.Project) {
	h.showMembers(w, r, p, http.StatusOK, "")
}

func (h *Handler) showMembers(w http.ResponseWriter, r *http.Request, p store.Project, code int, msg string) {
	hd, ok := h.head(w, r, p, "/members")
	if !ok {
		return
	}
	m, err := h.members(store.Scope{Kind: "project", ID: p.ID}, "/projects/"+p.ID+"/members", r.PostForm)
	if err != nil {
		h.internal(w, r, "the members could not be read", err)
		return
	}
	group, err := h.d.Store.Members(store.Scope{Kind: "group", ID: hd.Project.GroupID})
	if err != nil {
		h.internal(w, r, "the members could not be read", err)
		return
	}
	var inherited []memberRow
	for _, g := range group {
		row := h.memberRow(g)
		row.Inherited = true
		inherited = append(inherited, row)
	}
	m.Rows, m.Main = append(inherited, m.Rows...), true
	h.render(w, r, code, "members.html", p.Name+lang.T(": members", ": tagok"), struct {
		problem
		Head    projectHead
		Members members
	}{problem{msg}, hd, m})
}

// ruleFrom reads the form of a new rule. text is the reason of a refusal.
func (h *Handler) ruleFrom(f url.Values) (rule access.Rule, text string) {
	if _, ok := h.provider(f.Get("provider")); !ok {
		return rule, lang.T("Choose a configured provider.", "Válassz egy beállított szolgáltatót.")
	}
	role, err := access.ParseRole(f.Get("role"))
	if err != nil || role == access.None {
		return rule, lang.T("Choose a role: reader or project administrator.", "Válassz szerepet: olvasó vagy projektadmin.")
	}
	kind := access.RuleKind(f.Get("kind"))
	if kind != access.KindEmail && kind != access.KindIDPGroup {
		return rule, lang.T("Choose whether you give an e-mail address or a company group.", "Válaszd ki, hogy e-mail-címet vagy céges csoportot adsz meg.")
	}
	rule, err = access.Rule{Kind: kind, Provider: f.Get("provider"), Value: f.Get("value"), Role: role}.Normalize()
	if err != nil || len(rule.Value) > maxRuleValue || !utf8.ValidString(rule.Value) || strings.ContainsFunc(rule.Value, unicode.IsControl) {
		if kind == access.KindEmail {
			return rule, lang.T("This is not a valid e-mail address.", "Ez nem érvényes e-mail-cím.")
		}
		return rule, lang.T("Give the name or ID of the company group as the provider sends it.", "Add meg a céges csoport nevét vagy azonosítóját úgy, ahogy a szolgáltató küldi.")
	}
	return rule, ""
}

func ruleArgs(r access.Rule) string {
	return fmt.Sprintf("kind=%s provider=%s value=%q role=%s", r.Kind, r.Provider, r.Value, r.Role)
}

// addMember adds the rule of the form. refuse shows the page the form is on.
func (h *Handler) addMember(w http.ResponseWriter, r *http.Request, sc store.Scope, back string, refuse func(code int, msg string)) {
	rule, text := h.ruleFrom(r.PostForm)
	if text != "" {
		refuse(http.StatusBadRequest, text)
		return
	}
	switch err := h.d.Store.AddMember(sc, rule); {
	case errors.Is(err, store.ErrExists):
		refuse(http.StatusConflict, lang.T("This member is already on the list with this role.", "Ez a tag ezzel a szereppel már szerepel a listán."))
	case errors.Is(err, store.ErrNotFound):
		h.notFound(w, r)
	case err != nil:
		h.internal(w, r, "the member could not be added", err)
	default:
		h.auditMember(r, sc, "member add", rule)
		done(w, r, back, "member-added")
	}
}

func (h *Handler) auditMember(r *http.Request, sc store.Scope, action string, rule access.Rule) {
	if sc.Kind == "group" {
		h.auditChange(r, "", action, "group="+sc.ID+" "+ruleArgs(rule))
		return
	}
	h.auditChange(r, sc.ID, action, ruleArgs(rule))
}

// deleteMember deletes a rule of the scope. inherited are the rules that also
// count for it. A user who would lose the right to manage it is asked first.
func (h *Handler) deleteMember(w http.ResponseWriter, r *http.Request, sc store.Scope, inherited []store.Member, back, name string) {
	rules, err := h.d.Store.Members(sc)
	if err != nil {
		h.internal(w, r, "the members could not be read", err)
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	i := slices.IndexFunc(rules, func(m store.Member) bool { return m.ID == id })
	if err != nil || i < 0 {
		h.notFound(w, r)
		return
	}
	rule := rules[i].Rule
	var left []access.Rule
	for _, m := range append(slices.Delete(slices.Clone(rules), i, i+1), inherited...) {
		left = append(left, m.Rule)
	}
	leaves := access.Effective(userFrom(r.Context()).Principal(), left, nil) != access.Admin
	if leaves && r.PostForm.Get("confirm") != "yes" {
		h.confirm(w, r, confirmation{
			Title: lang.T("Take away your own rights", "Saját jog elvétele"),
			Text: []string{lang.T("This rule gives you your project administrator rights here: ", "Ez a szabály adja a te projektadmin jogodat itt: ") + name + ".",
				lang.T("You will lose them: you will not be able to manage the members and settings, and cannot give the rights back to yourself.", "Elveszíted vele: nem tudod majd kezelni a tagokat és a beállításokat, és magadnak nem tudod visszaadni.")},
			Action: r.URL.Path, Fields: []field{{"confirm", "yes"}}, Button: lang.T("Remove and lose my rights", "Eltávolítás, a jogom elvesztésével"), Back: back,
		})
		return
	}
	switch err := h.d.Store.DeleteMember(sc, id); {
	case errors.Is(err, store.ErrNotFound):
		h.notFound(w, r)
		return
	case err != nil:
		h.internal(w, r, "the member could not be deleted", err)
		return
	}
	h.auditMember(r, sc, "member delete", rule)
	if leaves {
		back = "/"
	}
	done(w, r, back, "member-deleted")
}

func (h *Handler) addProjectMember(w http.ResponseWriter, r *http.Request, p store.Project) {
	h.addMember(w, r, store.Scope{Kind: "project", ID: p.ID}, "/projects/"+p.ID+"/members", func(code int, msg string) { h.showMembers(w, r, p, code, msg) })
}

func (h *Handler) deleteProjectMember(w http.ResponseWriter, r *http.Request, p store.Project) {
	inherited, err := h.d.Store.Members(store.Scope{Kind: "group", ID: p.GroupID})
	if err != nil {
		h.internal(w, r, "the members could not be read", err)
		return
	}
	h.deleteMember(w, r, store.Scope{Kind: "project", ID: p.ID}, inherited, "/projects/"+p.ID+"/members", p.Name)
}

func (h *Handler) addGroupMember(w http.ResponseWriter, r *http.Request, g store.Group) {
	h.addMember(w, r, store.Scope{Kind: "group", ID: g.ID}, "/groups/"+g.ID, func(code int, msg string) { h.showGroup(w, r, g, code, msg) })
}

func (h *Handler) deleteGroupMember(w http.ResponseWriter, r *http.Request, g store.Group) {
	h.deleteMember(w, r, store.Scope{Kind: "group", ID: g.ID}, nil, "/groups/"+g.ID, g.Name)
}

// confirmation is a page that repeats a request with something added.
type confirmation struct {
	Title  string
	Text   []string
	Action string
	Fields []field
	Button string
	Back   string
	Head   *projectHead // of the project that the request is about
}

type field struct{ Name, Value string }

func (h *Handler) confirm(w http.ResponseWriter, r *http.Request, c confirmation) {
	if id := r.PathValue("p"); id != "" {
		part, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/projects/"+id+"/"), "/")
		p, rt, err := h.projectRights(userFrom(r.Context()), id)
		var g store.Group
		if err == nil {
			g, err = h.d.Store.Group(p.GroupID)
		}
		if err == nil { // else the page has no navigation of the project
			hd := newHead(p, g, rt, "/"+part)
			c.Head = &hd
		}
	}
	title := c.Title
	if c.Head != nil {
		title = c.Head.Project.Name + ": " + title
	}
	h.render(w, r, http.StatusOK, "confirm.html", title, c)
}
