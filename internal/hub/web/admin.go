package web

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

type adminGroup struct {
	store.Group
	Projects int
}

func (h *Handler) adminPage(w http.ResponseWriter, r *http.Request) {
	h.showAdmin(w, r, http.StatusOK, "")
}

func (h *Handler) showAdmin(w http.ResponseWriter, r *http.Request, code int, msg string) {
	d := struct {
		problem
		Groups   []adminGroup
		Projects []store.Project
		Unlisted []string
		Form     url.Values
	}{problem: problem{msg}}
	if r.URL.Path == "/admin/groups" {
		d.Form = r.PostForm
	}
	groups, err := h.d.Store.Groups()
	if err == nil {
		d.Projects, err = h.d.Store.Projects()
	}
	if err == nil {
		d.Unlisted, err = h.d.Manager.Unlisted()
	}
	if err != nil {
		h.internal(w, r, "the groups and projects could not be read", err)
		return
	}
	for _, g := range groups {
		n := 0
		for _, p := range d.Projects {
			if p.GroupID == g.ID {
				n++
			}
		}
		d.Groups = append(d.Groups, adminGroup{g, n})
	}
	h.render(w, r, code, "admin.html", lang.T("System", "Rendszer"), d)
}

func (h *Handler) createGroup(w http.ResponseWriter, r *http.Request) {
	g := store.Group{ID: strings.TrimSpace(r.PostForm.Get("id")), Name: strings.TrimSpace(r.PostForm.Get("name"))}
	if !store.ValidID(g.ID) {
		h.showAdmin(w, r, http.StatusBadRequest, msgID)
		return
	}
	if !store.ValidName(g.Name) {
		h.showAdmin(w, r, http.StatusBadRequest, msgName)
		return
	}
	if err := h.d.Store.CreateGroup(g); errors.Is(err, store.ErrExists) {
		h.showAdmin(w, r, http.StatusConflict, lang.T("There is already a group with this ID.", "Ilyen azonosítójú csoport már van."))
		return
	} else if err != nil {
		h.internal(w, r, "the group could not be created", err)
		return
	}
	h.auditChange(r, "", "group create", fmt.Sprintf("group=%s name=%q", g.ID, g.Name))
	done(w, r, "/admin", "group-created")
}

func (h *Handler) renameGroup(w http.ResponseWriter, r *http.Request, g store.Group) {
	name := strings.TrimSpace(r.PostForm.Get("name"))
	if !store.ValidName(name) {
		h.showAdmin(w, r, http.StatusBadRequest, msgName)
		return
	}
	if err := h.d.Store.RenameGroup(g.ID, name); errors.Is(err, store.ErrNotFound) {
		h.notFound(w, r)
		return
	} else if err != nil {
		h.internal(w, r, "the group could not be renamed", err)
		return
	}
	h.auditChange(r, "", "group rename", fmt.Sprintf("group=%s from=%q to=%q", g.ID, g.Name, name))
	done(w, r, "/admin", "saved")
}

func (h *Handler) deleteGroup(w http.ResponseWriter, r *http.Request, g store.Group) {
	switch err := h.d.Store.DeleteGroup(g.ID); {
	case errors.Is(err, store.ErrExists):
		h.showAdmin(w, r, http.StatusConflict, lang.T("Only an empty group can be deleted. Move or delete its projects first.", "Csak üres csoport törölhető. Előbb helyezd át vagy töröld a projektjeit."))
	case errors.Is(err, store.ErrNotFound):
		h.notFound(w, r)
	case err != nil:
		h.internal(w, r, "the group could not be deleted", err)
	default:
		h.auditChange(r, "", "group delete", fmt.Sprintf("group=%s name=%q", g.ID, g.Name))
		done(w, r, "/admin", "group-deleted")
	}
}

func (h *Handler) moveProject(w http.ResponseWriter, r *http.Request, p store.Project) {
	to, err := h.d.Store.Group(r.PostForm.Get("group"))
	if errors.Is(err, store.ErrNotFound) {
		h.showAdmin(w, r, http.StatusBadRequest, lang.T("Choose an existing group.", "Válassz egy létező csoportot."))
		return
	}
	if err == nil {
		err = h.d.Store.MoveProject(p.ID, to.ID)
	}
	if errors.Is(err, store.ErrNotFound) {
		h.notFound(w, r)
		return
	}
	if err != nil {
		h.internal(w, r, "the project could not be moved", err)
		return
	}
	h.auditProjectChange(r, p.ID, "project move", "", "from="+p.GroupID+" to="+to.ID)
	h.refresh(p.ID)
	done(w, r, "/admin", "project-moved")
}

// refresh applies what is stored for a project. A failure is logged only: the
// change is saved, and the manager tries again by itself.
func (h *Handler) refresh(id string) {
	if err := h.d.Manager.Refresh(id); err != nil {
		h.d.Log.Error("the project "+id+" could not be refreshed", project.Detail(err))
	}
}

// adoptProject makes a project of a folder that has none. Whoever gets a role
// in it can use the keys in the folder, so it is asked about first.
func (h *Handler) adoptProject(w http.ResponseWriter, r *http.Request) {
	f := r.PostForm
	p := store.Project{ID: f.Get("id"), GroupID: f.Get("group"), Name: strings.TrimSpace(f.Get("name"))}
	folders, err := h.d.Manager.Unlisted()
	if err != nil {
		h.internal(w, r, "the project folders could not be read", err)
		return
	}
	if !slices.Contains(folders, p.ID) {
		h.showAdmin(w, r, http.StatusBadRequest, lang.T("There is no such folder to adopt.", "Nincs ilyen felvehető mappa."))
		return
	}
	if !store.ValidName(p.Name) {
		h.showAdmin(w, r, http.StatusBadRequest, msgName)
		return
	}
	g, err := h.d.Store.Group(p.GroupID)
	if errors.Is(err, store.ErrNotFound) {
		h.showAdmin(w, r, http.StatusBadRequest, lang.T("Choose an existing group.", "Válassz egy létező csoportot."))
		return
	}
	if err != nil {
		h.internal(w, r, "the group could not be read", err)
		return
	}
	if f.Get("confirm") != p.ID {
		h.confirm(w, r, confirmation{
			Title: lang.T("Adopt an existing folder", "Meglévő mappa felvétele"),
			Text: []string{lang.T("The folder projects/", "A projects/") + p.ID + lang.T(" becomes a project in the group “", " mappából projekt lesz a(z) „") + g.Name + lang.T("”, with everything in it: SSH keys, sources, plugins and skills.", "” csoportban, mindennel, ami benne van: SSH kulcsok, források, pluginek és skillek."),
				lang.T("The administrators of the group and the project can use these keys. Adopt it only if you know whose folder it was.", "A csoport és a projekt adminjai használhatják ezeket a kulcsokat. Csak akkor vedd fel, ha tudod, kié volt a mappa.")},
			Action: "/admin/adopt", Button: lang.T("Adopt projects/"+p.ID, "A projects/"+p.ID+" mappa felvétele"), Back: "/admin",
			Fields: []field{{"id", p.ID}, {"name", p.Name}, {"group", p.GroupID}, {"confirm", p.ID}},
		})
		return
	}
	if err := h.d.Manager.Create(p); errors.Is(err, store.ErrExists) || errors.Is(err, store.ErrNotFound) {
		h.showAdmin(w, r, http.StatusConflict, msgConflict)
		return
	} else if err != nil {
		h.internal(w, r, "the folder "+p.ID+" could not be adopted", err)
		return
	}
	h.auditProjectChange(r, p.ID, store.ActionProjectCreate, fmt.Sprintf("adopted folder name=%q", p.Name), "adopted folder group="+p.GroupID)
	done(w, r, "/admin", "project-adopted")
}

type grantRow struct{ Path, Note string }

type grantsData struct {
	problem
	Head              projectHead
	Digest            string
	Roots, Containers string // as in the text fields
	Notes             []grantRow
}

// grantsDigest names a state of the grants, so that a form that is out of date
// does not undo the change of somebody else.
func grantsDigest(g store.Grants) string {
	b, _ := json.Marshal([2][]string{append([]string{}, g.Roots...), append([]string{}, g.Containers...)})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (h *Handler) grantsPage(w http.ResponseWriter, r *http.Request, p store.Project) {
	g, err := h.d.Store.Grants(p.ID)
	if err != nil {
		h.internal(w, r, "the grants could not be read", err)
		return
	}
	d := grantsData{Digest: grantsDigest(g), Roots: strings.Join(g.Roots, "\n"), Containers: strings.Join(g.Containers, "\n")}
	for _, root := range g.Roots {
		if _, missing, err := project.CheckRoot(h.d.Settings.DataDir, root); err != nil {
			d.Notes = append(d.Notes, grantRow{root, err.Error()})
		} else if missing {
			d.Notes = append(d.Notes, grantRow{root, lang.T("this folder does not exist yet", "ez a mappa még nem létezik")})
		}
	}
	h.showGrants(w, r, p, http.StatusOK, d)
}

func (h *Handler) showGrants(w http.ResponseWriter, r *http.Request, p store.Project, code int, d grantsData) {
	hd, ok := h.head(w, r, p, "/grants")
	if !ok {
		return
	}
	d.Head = hd
	h.render(w, r, code, "grants.html", p.Name+lang.T(": permissions", ": engedélyek"), d)
}

// containerName is what Docker accepts; there are no patterns.
var containerName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,254}$`)

// lines returns the lines of a text field without empty and repeated ones.
func lines(s string) []string {
	var out []string
	for l := range strings.Lines(s) {
		if l = strings.TrimSpace(l); l != "" && !slices.Contains(out, l) {
			out = append(out, l)
		}
	}
	return out
}

func (h *Handler) setGrants(w http.ResponseWriter, r *http.Request, p store.Project) {
	f := r.PostForm
	refuse := func(code int, msg string) {
		// The old digest goes back: sending the form again must not overwrite.
		h.showGrants(w, r, p, code, grantsData{problem: problem{msg}, Digest: f.Get("digest"), Roots: f.Get("roots"), Containers: f.Get("containers")})
	}
	g := store.Grants{Containers: lines(f.Get("containers"))}
	for _, l := range lines(f.Get("roots")) {
		root, _, err := project.CheckRoot(h.d.Settings.DataDir, l)
		if err != nil {
			refuse(http.StatusBadRequest, l+": "+err.Error()+".")
			return
		}
		if !slices.Contains(g.Roots, root) {
			g.Roots = append(g.Roots, root)
		}
	}
	for _, c := range g.Containers {
		if !containerName.MatchString(c) {
			refuse(http.StatusBadRequest, c+lang.T(": this cannot be the exact name of a container.", ": ez nem lehet egy konténer pontos neve."))
			return
		}
	}
	if !h.saveGrants(w, r, p, g, f.Get("digest"), refuse) {
		return
	}
	h.refresh(p.ID)
	done(w, r, "/admin/projects/"+p.ID+"/grants", "saved")
}

// saveGrants replaces the grants if they are still those the form was made
// from. Otherwise it answers the request.
func (h *Handler) saveGrants(w http.ResponseWriter, r *http.Request, p store.Project, g store.Grants, digest string, refuse func(int, string)) bool {
	h.change.Lock()
	defer h.change.Unlock()
	old, err := h.d.Store.Grants(p.ID)
	if err == nil && grantsDigest(old) != digest {
		refuse(http.StatusConflict, msgConflict)
		return false
	}
	if err == nil {
		err = h.d.Store.SetGrants(p.ID, g)
	}
	if errors.Is(err, store.ErrNotFound) {
		h.notFound(w, r)
		return false
	}
	if err != nil {
		h.internal(w, r, "the grants could not be saved", err)
		return false
	}
	h.auditProjectChange(r, p.ID, "grants change", "", fmt.Sprintf("roots=%q containers=%q", g.Roots, g.Containers))
	return true
}
