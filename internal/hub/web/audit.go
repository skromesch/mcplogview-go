package web

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

// auditPage is how many rows a page of the audit log has.
const auditPage = 100

type auditRow struct {
	store.AuditRow
	Who string
}

type auditList struct {
	Rows          []auditRow
	Older, Newest string // addresses; empty when there is nothing there
	All           bool   // with the project of each row
}

// auditChange records a change by the signed-in user.
func (h *Handler) auditChange(r *http.Request, project, action, args string) {
	h.audit(store.AuditRow{User: userFrom(r.Context()).ID, Project: project, Action: action, Args: args, Result: "ok"})
}

// auditProjectChange records a change that the admins of the project may know
// of, but not in full: details, such as other groups and paths of the server,
// go into a second row without a project, for system administrators.
func (h *Handler) auditProjectChange(r *http.Request, project, action, args, details string) {
	h.auditChange(r, project, action, args)
	h.auditChange(r, "", action, "project="+project+" "+details)
}

func (h *Handler) auditList(r *http.Request, project string, read func(string, int, int64) ([]store.AuditRow, int64, error)) (auditList, error) {
	before, err := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	if err != nil || before < 0 {
		before = 0
	}
	rows, next, err := read(project, auditPage, before)
	if err != nil {
		return auditList{}, err
	}
	users, err := h.d.Store.Users()
	if err != nil {
		return auditList{}, err
	}
	names := map[string]string{}
	for _, u := range users {
		names[u.ID] = h.userLabel(u)
	}
	var out auditList
	for _, a := range rows {
		who := names[a.User]
		if who == "" {
			who = a.User
		}
		out.Rows = append(out.Rows, auditRow{a, who})
	}
	link := func(before int64) string {
		q := url.Values{}
		if r.URL.Path == "/audit" && project != "" {
			q.Set("project", project)
		}
		if before > 0 {
			q.Set("before", itoa(before))
		}
		if len(q) == 0 {
			return r.URL.Path
		}
		return r.URL.Path + "?" + q.Encode()
	}
	if next > 0 {
		out.Older = link(next)
	}
	if before > 0 {
		out.Newest = link(0)
	}
	return out, nil
}

func (h *Handler) projectAudit(w http.ResponseWriter, r *http.Request, p store.Project) {
	hd, ok := h.head(w, r, p, "/audit")
	if !ok {
		return
	}
	l, err := h.auditList(r, p.ID, h.d.Store.ProjectAudit)
	if err != nil {
		h.internal(w, r, "the audit log could not be read", err)
		return
	}
	h.render(w, r, http.StatusOK, "project_audit.html", p.Name+lang.T(": audit log", ": projekt naplója"), struct {
		Head  projectHead
		Audit auditList
	}{hd, l})
}

func (h *Handler) auditPage(w http.ResponseWriter, r *http.Request) {
	filter := strings.TrimSpace(r.URL.Query().Get("project"))
	l, err := h.auditList(r, filter, h.d.Store.AuditLog)
	if err != nil {
		h.internal(w, r, "the audit log could not be read", err)
		return
	}
	l.All = true
	projects, err := h.d.Store.Projects()
	if err != nil {
		h.internal(w, r, "the projects could not be read", err)
		return
	}
	h.render(w, r, http.StatusOK, "audit.html", lang.T("Audit log", "Napló"), struct {
		Audit    auditList
		Filter   string
		Projects []store.Project
	}{l, filter, projects})
}
