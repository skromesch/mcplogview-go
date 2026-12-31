package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/skromesch/mcplogview-go/internal/hub/access"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

var (
	msgID       = lang.T("The ID can have 1–63 characters: lower-case letters without accents, digits and hyphens, and cannot start with a hyphen.", "Az azonosító 1–63 karakter lehet: ékezet nélküli kisbetű, számjegy és kötőjel, és nem kezdődhet kötőjellel.")
	msgName     = lang.T("The name cannot be empty, longer than 200 bytes, or have a line break.", "A név nem lehet üres, legfeljebb 200 bájt hosszú, és nem lehet benne sortörés.")
	msgConflict = lang.T("The settings have changed in the meantime; reload the page.", "A beállítás közben megváltozott, töltsd újra.")
)

// status is how a project is doing, with details only for its admins.
type status struct {
	Text, Class      string
	Sources, Plugins int
	Admin            bool
	Error            string
	Issues           []project.Issue
}

func statusFor(st project.Status, admin bool) status {
	out := status{Text: lang.T("OK", "rendben"), Class: "ok", Sources: st.Sources, Plugins: st.Givers}
	if !st.OK {
		out.Text, out.Class = lang.T("error", "hiba"), "bad"
	}
	if !admin {
		return out
	}
	out.Admin, out.Error, out.Issues, out.Plugins = true, st.Error, st.Issues, st.Plugins
	if st.OK && len(st.Issues) > 0 {
		out.Text, out.Class = lang.Count(len(st.Issues), "warning", "warnings", "figyelmeztetés"), "warn"
	}
	return out
}

// note is what a list tells of the project: first of all that something is wrong.
func (s status) note() string {
	if s.Class != "ok" {
		return s.Text
	}
	return s.Contents()
}

func roleName(r access.Role) string {
	switch r {
	case access.Admin:
		return lang.T("project administrator", "projektadmin")
	case access.Reader:
		return lang.T("reader", "olvasó")
	}
	return ""
}

type projectRow struct {
	ID, Name, Role string
	Status         status
}

type homeGroup struct {
	Group    store.Group
	Manage   bool
	Projects []projectRow
}

// visible lists the projects the user has a role in.
func (h *Handler) visible(u store.User) (map[string][]projectRow, error) {
	projects, err := h.d.Store.Projects()
	if err != nil {
		return nil, err
	}
	out := map[string][]projectRow{}
	for _, p := range projects {
		role, err := h.d.Store.Role(u, p.ID)
		if errors.Is(err, store.ErrNotFound) || err == nil && roleName(role) == "" { // deleted a moment ago, or none
			continue
		}
		if err != nil {
			return nil, err
		}
		out[p.GroupID] = append(out[p.GroupID], projectRow{p.ID, p.Name, roleName(role), statusFor(h.d.Manager.Status(p.ID), role == access.Admin)})
	}
	return out, nil
}

// projectGroups lists the groups that u can see something of.
func (h *Handler) projectGroups(u store.User) (out []homeGroup, err error) {
	projects, err := h.visible(u)
	if err != nil {
		return nil, err
	}
	groups, err := h.d.Store.Groups()
	if err != nil {
		return nil, err
	}
	for _, g := range groups {
		role, err := h.d.Store.GroupRole(u, g.ID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		// An empty group is of use only to those who can add to it.
		if v := (homeGroup{g, role == access.Admin, projects[g.ID]}); v.Manage || len(v.Projects) > 0 {
			out = append(out, v)
		}
	}
	return out, nil
}

// projectList is the list of projects, with the one of the id current selected.
// It answers the request itself when it cannot be built.
func (h *Handler) projectList(w http.ResponseWriter, r *http.Request, current string) (*listView, bool) {
	groups, err := h.projectGroups(userFrom(r.Context()))
	if err != nil {
		h.internal(w, r, "the projects could not be read", err)
		return nil, false
	}
	l := newList(r, "/", lang.T("Projects", "Projektek"))
	if current != "" {
		l.pick()
		l.Action = "/projects/" + current
	}
	l.NewLabel = lang.T("New project", "Új projekt")
	var adding []*listGroup // those that the user may add a project to
	for _, g := range groups {
		lg := &listGroup{Name: g.Group.Name, Empty: lang.T("There are no projects yet.", "Még nincs projekt.")}
		if g.Manage {
			lg.URL = "/groups/" + g.Group.ID
			lg.New = lg.URL + "#project-new"
			adding = append(adding, lg)
		}
		for _, p := range g.Projects {
			lg.Items = append(lg.Items, listItem{Name: p.Name, Note: p.Status.note(), Dot: p.Status.Class, State: p.Status.Text + lang.T(", your role: ", ", szereped ") + p.Role,
				URL: address("/projects/"+p.ID, l.Q), On: p.ID == current, Text: p.Name + " " + p.ID + " " + g.Group.Name + " " + p.Status.Text})
		}
		l.Groups = append(l.Groups, lg)
	}
	if len(adding) == 1 { // nothing to choose
		l.New, adding[0].New = adding[0].New, ""
	}
	l.done()
	l.Find = lang.T("Filter ", "Szűrés ") + lang.Count(l.Total, "project", "projects", "projekt között")
	return l, true
}

func (h *Handler) home(w http.ResponseWriter, r *http.Request) {
	l, ok := h.projectList(w, r, "")
	if !ok {
		return
	}
	h.render(w, r, http.StatusOK, "home.html", lang.T("Projects", "Projektek"), struct {
		List     *listView
		Problems []listItem
	}{l, l.problems()})
}

type tab struct {
	Label, URL string
	Current    bool
}

// projectTabs are the pages of a project beside its own, which the project's
// name leads to. Each is shown to those who may do
// its action, which must be the one of its route.
var projectTabs = []struct {
	path, label string
	action      Action
}{
	{"/sources", lang.T("Sources", "Források"), ViewProject},
	{"/keys", lang.T("SSH keys", "SSH kulcsok"), ManageProject},
	{"/plugins", lang.T("Plugins", "Pluginek"), ManageProject},
	{"/skills", lang.T("Skills", "Skillek"), ManageProject},
	{"/members", lang.T("Members", "Tagok"), ManageProject},
	{"/audit", lang.T("Project audit log", "Projekt naplója"), ManageProject},
	{"/settings", lang.T("Settings", "Beállítások"), ManageGroup},
}

// projectHead is what all pages of a project have: the template project-nav
// shows it from the field Head.
type projectHead struct {
	Project   store.Project
	Group     store.Group
	LinkGroup bool
	Tabs      []tab
	rights    rights
}

// head answers the request itself when it cannot be built. current is the path
// of the tab.
func (h *Handler) head(w http.ResponseWriter, r *http.Request, p store.Project, current string) (projectHead, bool) {
	p, rt, err := h.projectRights(userFrom(r.Context()), p.ID)
	if !h.allowed(w, r, ViewProject, rt, err) {
		return projectHead{}, false
	}
	g, err := h.d.Store.Group(p.GroupID)
	if err != nil {
		h.internal(w, r, "the group could not be read", err)
		return projectHead{}, false
	}
	return newHead(p, g, rt, current), true
}

func newHead(p store.Project, g store.Group, rt rights, current string) projectHead {
	hd := projectHead{Project: p, Group: g, LinkGroup: rt.may(ManageGroup), rights: rt}
	for _, t := range projectTabs {
		if rt.may(t.action) {
			hd.Tabs = append(hd.Tabs, tab{t.label, "/projects/" + p.ID + t.path, t.path == current})
		}
	}
	return hd
}

// connection is how a client is set up for a project.
type connection struct{ ID, URL, Command string }

var plainURL = regexp.MustCompile(`^[a-z0-9:/.-]+$`)

// connect builds the command to paste into a shell. Ids and tokens consist of
// letters, digits, "-" and "_". The address comes from the settings, which take
// host names with characters that mean something to a shell.
func connect(public, id, token string) connection {
	c := connection{ID: id, URL: public + "/p/" + id + "/mcp"}
	arg := c.URL
	if !plainURL.MatchString(arg) {
		arg = "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
	}
	c.Command = "claude mcp add --transport http " + id + " " + arg + ` --header "Authorization: Bearer ` + token + `"`
	return c
}

// Shared is an .mcp.json for a repository. Everybody who uses it sets the token
// as an environment variable, so there is none in it.
func (c connection) Shared() string {
	type server struct {
		Type    string            `json:"type"`
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers"`
	}
	b, _ := json.MarshalIndent(map[string]any{"mcpServers": map[string]server{c.ID: {"http", c.URL,
		map[string]string{"Authorization": "Bearer ${MCPLOGVIEW_TOKEN}"}}}}, "", "  ") // cannot fail
	return string(b)
}

func (h *Handler) projectPage(w http.ResponseWriter, r *http.Request, p store.Project) {
	hd, ok := h.head(w, r, p, "")
	if !ok {
		return
	}
	l, ok := h.projectList(w, r, p.ID)
	if !ok {
		return
	}
	h.render(w, r, http.StatusOK, "project.html", p.Name, struct {
		Head    projectHead
		List    *listView
		Role    string
		Status  status
		Connect connection
	}{hd, l, roleName(hd.rights.role), statusFor(h.d.Manager.Status(p.ID), hd.rights.may(ManageProject)), connect(h.d.Settings.PublicURL, p.ID, "mlv_…")})
}

func (h *Handler) projectSettings(w http.ResponseWriter, r *http.Request, p store.Project) {
	h.showSettings(w, r, p, http.StatusOK, "")
}

func (h *Handler) showSettings(w http.ResponseWriter, r *http.Request, p store.Project, code int, msg string) {
	hd, ok := h.head(w, r, p, "/settings")
	if !ok {
		return
	}
	h.render(w, r, code, "settings.html", p.Name+lang.T(": settings", ": beállítások"), struct {
		problem
		Head projectHead
	}{problem{msg}, hd})
}

func (h *Handler) renameProject(w http.ResponseWriter, r *http.Request, p store.Project) {
	name := strings.TrimSpace(r.PostForm.Get("name"))
	if !store.ValidName(name) {
		h.showSettings(w, r, p, http.StatusBadRequest, msgName)
		return
	}
	if err := h.d.Store.RenameProject(p.ID, name); errors.Is(err, store.ErrNotFound) {
		h.notFound(w, r)
		return
	} else if err != nil {
		h.internal(w, r, "the project could not be renamed", err)
		return
	}
	h.auditChange(r, p.ID, "project rename", fmt.Sprintf("from=%q to=%q", p.Name, name))
	done(w, r, "/projects/"+p.ID+"/settings", "saved")
}

func (h *Handler) deleteProject(w http.ResponseWriter, r *http.Request, p store.Project) {
	if r.PostForm.Get("confirm") != p.ID {
		h.showSettings(w, r, p, http.StatusBadRequest, lang.T("To delete the project, type exactly its ID: ", "A törléshez pontosan a projekt azonosítóját írd be: ")+p.ID)
		return
	}
	leave, ok := h.syncs.enter(p.ID) // git would write into the folder that goes
	if !ok {
		h.showSettings(w, r, p, http.StatusConflict, msgSyncRunning)
		return
	}
	defer leave()
	err := h.d.Manager.Delete(p.ID)
	h.updates.forget(p.ID, "")
	if errors.Is(err, store.ErrNotFound) {
		h.notFound(w, r)
		return
	}
	if err != nil {
		if _, gone := h.d.Store.Project(p.ID); !errors.Is(gone, store.ErrNotFound) {
			h.internal(w, r, "the project "+p.ID+" could not be deleted", err)
			return
		}
		h.d.Log.Error("the folder of the deleted project "+p.ID+" could not be removed", project.Detail(err))
		h.auditChange(r, p.ID, store.ActionProjectDelete, "the folder was not removed completely")
		h.errorPage(w, r, http.StatusInternalServerError, lang.T("You deleted the project, but its folder could not be removed completely. Tell a system administrator: keys may have been left in the folder.", "A projektet törölted, de a mappája nem távolítható el teljesen. Szólj egy rendszeradminnak: a mappában kulcsok maradhattak."))
		return
	}
	h.auditProjectChange(r, p.ID, store.ActionProjectDelete, fmt.Sprintf("name=%q", p.Name), "group="+p.GroupID)
	done(w, r, "/groups/"+p.GroupID, "project-deleted")
}

func (h *Handler) groupPage(w http.ResponseWriter, r *http.Request, g store.Group) {
	h.showGroup(w, r, g, http.StatusOK, "")
}

func (h *Handler) showGroup(w http.ResponseWriter, r *http.Request, g store.Group, code int, msg string) {
	projects, err := h.visible(userFrom(r.Context()))
	if err != nil {
		h.internal(w, r, "the projects could not be read", err)
		return
	}
	m, err := h.members(store.Scope{Kind: "group", ID: g.ID}, "/groups/"+g.ID+"/members", r.PostForm)
	if err != nil {
		h.internal(w, r, "the members could not be read", err)
		return
	}
	h.render(w, r, code, "group.html", g.Name, struct {
		problem
		Group    store.Group
		Projects []projectRow
		Form     url.Values
		Members  members
	}{problem{msg}, g, projects[g.ID], r.PostForm, m})
}

func (h *Handler) createProject(w http.ResponseWriter, r *http.Request, g store.Group) {
	p := store.Project{ID: strings.TrimSpace(r.PostForm.Get("id")), GroupID: g.ID, Name: strings.TrimSpace(r.PostForm.Get("name"))}
	refuse := func(code int, msg string) { h.showGroup(w, r, g, code, msg) }
	switch {
	case !store.ValidID(p.ID):
		refuse(http.StatusBadRequest, msgID)
		return
	case !store.ValidName(p.Name):
		refuse(http.StatusBadRequest, msgName)
		return
	}
	// Not Create, which would adopt a folder with the keys in it.
	if err := h.d.Manager.CreateNew(p); errors.Is(err, store.ErrExists) {
		refuse(http.StatusConflict, lang.T("This ID is taken; choose another one.", "Ez az azonosító már foglalt, válassz másikat."))
		return
	} else if errors.Is(err, project.ErrFolderExists) {
		refuse(http.StatusConflict, lang.T("There is already a folder for this ID on the server, perhaps with keys in it. Choose another ID, or ask a system administrator to adopt the folder on the System page.", "Ehhez az azonosítóhoz már van mappa a szerveren, benne akár kulcsokkal. Válassz másik azonosítót, vagy kérj meg egy rendszeradmint, hogy a Rendszer oldalon vegye fel a mappát."))
		return
	} else if errors.Is(err, store.ErrNotFound) { // the group is gone
		h.notFound(w, r)
		return
	} else if err != nil {
		h.internal(w, r, "the project "+p.ID+" could not be created", err)
		return
	}
	h.auditProjectChange(r, p.ID, store.ActionProjectCreate, fmt.Sprintf("name=%q", p.Name), "group="+p.GroupID)
	done(w, r, "/projects/"+p.ID, "project-created")
}
