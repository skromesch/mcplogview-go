package web

import (
	"errors"
	"net/http"
	"strings"

	"github.com/skromesch/mcplogview-go/internal/hub/access"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

// Action is what a route lets its user do.
type Action int

const (
	ViewProject   Action = iota // see that the project exists and how it is doing
	ManageProject               // sources, keys and members of the project
	ManageGroup                 // also the projects and members of the group
	SystemAdmin                 // everything
)

// onProject makes a route for one project. The pattern has the project's id
// as {p}.
func (h *Handler) onProject(method, pattern string, a Action, next func(http.ResponseWriter, *http.Request, store.Project)) route {
	return route{method: method, pattern: pattern, level: levelProject, handler: h.project(a, next), checked: true, action: a}
}

// onGroup makes a route for one group, whose id is {g} in the pattern.
func (h *Handler) onGroup(method, pattern string, a Action, next func(http.ResponseWriter, *http.Request, store.Group)) route {
	return route{method: method, pattern: pattern, level: levelGroup, handler: h.groupFor(a, next), checked: true, action: a}
}

// onSystem makes a route for system administrators.
func (h *Handler) onSystem(method, pattern string, next http.HandlerFunc) route {
	return route{method: method, pattern: pattern, level: levelSystem, checked: true, action: SystemAdmin,
		handler: func(w http.ResponseWriter, r *http.Request) {
			if !userFrom(r.Context()).SysAdmin {
				h.forbidden(w, r)
				return
			}
			next(w, r)
		}}
}

// checkRoute panics when a route is not checked in the way its pattern calls
// for, so that no route can name a project or group, or lie in the part for
// system administrators, with a sign-in only.
func checkRoute(r route) {
	want := r.level
	system := false
	for _, dir := range []string{"/admin", "/users", "/audit"} {
		system = system || r.pattern == dir || strings.HasPrefix(r.pattern, dir+"/")
	}
	switch {
	case strings.Contains(r.pattern, "{p}") || strings.Contains(r.pattern, "/projects/{") || strings.HasPrefix(r.pattern, "/projects/"):
		want = levelProject
	case strings.Contains(r.pattern, "{g}") || strings.Contains(r.pattern, "/groups/{") || strings.HasPrefix(r.pattern, "/groups/"):
		want = levelGroup
	case system:
		want = levelSystem
	}
	both := strings.Contains(r.pattern, "{p}") && strings.Contains(r.pattern, "{g}") // only one would be checked
	limited := r.level == levelProject || r.level == levelGroup || r.level == levelSystem
	if both || r.level != want || r.checked != limited || system && r.action != SystemAdmin ||
		r.level == levelProject && !strings.Contains(r.pattern, "{p}") || r.level == levelGroup && !strings.Contains(r.pattern, "{g}") {
		panic("route " + r.method + " " + r.pattern + " does not have the check its pattern calls for")
	}
}

// rights are what a user may do with one project or group.
type rights struct {
	role  access.Role // on it
	group access.Role // on the group
	sys   bool
}

func (rt rights) may(a Action) bool {
	switch a {
	case ViewProject:
		return rt.role == access.Reader || rt.role == access.Admin
	case ManageProject:
		return rt.role == access.Admin
	case ManageGroup:
		return rt.group == access.Admin
	case SystemAdmin:
		return rt.sys
	}
	return false
}

// projectRights reads the project and the user's current rights on it. A
// project without a role is store.ErrNotFound.
func (h *Handler) projectRights(u store.User, id string) (store.Project, rights, error) {
	p, err := h.d.Store.Project(id)
	if err != nil {
		return store.Project{}, rights{}, err
	}
	rt := rights{sys: u.SysAdmin}
	if rt.role, err = h.d.Store.Role(u, p.ID); err != nil {
		return store.Project{}, rights{}, err
	}
	if !rt.may(ViewProject) {
		return store.Project{}, rights{}, store.ErrNotFound
	}
	if rt.group, err = h.d.Store.GroupRole(u, p.GroupID); err != nil {
		return store.Project{}, rights{}, err
	}
	return p, rt, nil
}

// groupRights is projectRights for a group. A role on some of its projects
// only is no role on the group.
func (h *Handler) groupRights(u store.User, id string) (store.Group, rights, error) {
	g, err := h.d.Store.Group(id)
	if err != nil {
		return store.Group{}, rights{}, err
	}
	role, err := h.d.Store.GroupRole(u, g.ID)
	if err != nil {
		return store.Group{}, rights{}, err
	}
	rt := rights{role: role, group: role, sys: u.SysAdmin}
	if !rt.may(ViewProject) {
		return store.Group{}, rights{}, store.ErrNotFound
	}
	return g, rt, nil
}

// project is the only way a handler gets a store.Project from a request. It
// reads the user's role now. Without one the answer is that for an unknown id;
// with one that is too low it is 403.
func (h *Handler) project(a Action, next func(http.ResponseWriter, *http.Request, store.Project)) http.HandlerFunc {
	checkAction(a)
	return func(w http.ResponseWriter, r *http.Request) {
		p, rt, err := h.projectRights(userFrom(r.Context()), r.PathValue("p"))
		if h.allowed(w, r, a, rt, err) {
			next(w, r, p)
		}
	}
}

// group is the same for a group and those who manage it.
func (h *Handler) group(next func(http.ResponseWriter, *http.Request, store.Group)) http.HandlerFunc {
	return h.groupFor(ManageGroup, next)
}

func (h *Handler) groupFor(a Action, next func(http.ResponseWriter, *http.Request, store.Group)) http.HandlerFunc {
	checkAction(a)
	return func(w http.ResponseWriter, r *http.Request) {
		g, rt, err := h.groupRights(userFrom(r.Context()), r.PathValue("g"))
		if h.allowed(w, r, a, rt, err) {
			next(w, r, g)
		}
	}
}

func checkAction(a Action) {
	if a < ViewProject || a > SystemAdmin {
		panic("unknown action")
	}
}

func (h *Handler) allowed(w http.ResponseWriter, r *http.Request, a Action, rt rights, err error) bool {
	switch {
	case errors.Is(err, store.ErrNotFound):
		h.notFound(w, r)
	case err != nil:
		h.internal(w, r, "the rights could not be read", err)
	case !rt.may(a):
		h.forbidden(w, r)
	default:
		return true
	}
	return false
}

func (h *Handler) forbidden(w http.ResponseWriter, r *http.Request) {
	h.errorPage(w, r, http.StatusForbidden, lang.T("You do not have the rights for this. If you need them, ask a system administrator.", "Ehhez nincs jogod. Ha szükséged van rá, fordulj egy rendszeradminhoz."))
}

// internal logs an error and shows a general text.
func (h *Handler) internal(w http.ResponseWriter, r *http.Request, what string, err error) {
	h.d.Log.Error(what, project.Detail(err))
	h.errorPage(w, r, http.StatusInternalServerError, msgInternal)
}
