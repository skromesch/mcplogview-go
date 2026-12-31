package web

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

const (
	// maxAllHosts is maxOtherHosts for system administrators.
	maxAllHosts = 2000
	// maxDownloads is how many may run at once in the whole hub.
	maxDownloads = 4
	// sendWait is how long a browser may take to get its file, which is in
	// memory until then.
	sendWait = 10 * time.Minute
)

var (
	msgDownloadRunning = lang.T("You still have a download running. Wait for its end or cancel it in the browser, then try again.", "Még tart egy letöltésed. Várd meg a végét, vagy szakítsd meg a böngészőben, és próbáld újra.")
	msgDownloadsFull   = lang.T("Others are downloading too, and only a few downloads can run at a time. Try again in a few minutes.", "Most mások is letöltenek, és egyszerre csak néhány letöltés futhat. Próbáld újra pár perc múlva.")
)

func (h *Handler) downloadPage(w http.ResponseWriter, r *http.Request, p store.Project) {
	h.showDownload(w, r, p, http.StatusOK, "")
}

func (h *Handler) showDownload(w http.ResponseWriter, r *http.Request, p store.Project, code int, msg string) {
	hd, ok := h.head(w, r, p, "/download")
	if !ok {
		return
	}
	system := hd.rights.may(SystemAdmin)
	paths, _, ok := h.projectRules(w, r, p)
	if !ok {
		return
	}
	var n project.ExportCounts
	var err error
	count := code != http.StatusTooManyRequests // it is part of the work that there is no place for
	if count {
		n, err = project.CountExport(paths, system)
	}
	if err != nil && msg == "" {
		h.d.Log.Error("the project "+p.ID+" could not be read for a download", project.Detail(err))
		msg = sentence(err)
		if errors.Is(err, project.ErrStorage) {
			code = http.StatusInternalServerError
		}
	}
	h.render(w, r, code, "download.html", p.Name+lang.T(": download", ": letöltés"), struct {
		problem
		Head    projectHead
		System  bool
		Counted bool
		Count   project.ExportCounts
	}{problem{msg}, hd, system, count && err == nil, n})
}

// download sends what may leave the hub of a project, see project.ReadExport.
// It is a POST because it leaves a row in the audit log, without which nothing
// is sent.
func (h *Handler) download(w http.ResponseWriter, r *http.Request, p store.Project) {
	paths, _, ok := h.projectRules(w, r, p)
	if !ok {
		return
	}
	leave, ok := h.downloads.enter(userFrom(r.Context()).ID)
	if !ok {
		h.showDownload(w, r, p, http.StatusTooManyRequests, msgDownloadRunning)
		return
	}
	defer leave()
	leaveAll, ok := h.allDownloads.enter("")
	if !ok {
		h.showDownload(w, r, p, http.StatusTooManyRequests, msgDownloadsFull)
		return
	}
	defer leaveAll()
	need, hosts, plugins := ManageProject, maxOtherHosts, "left out"
	system := userFrom(r.Context()).SysAdmin
	if system {
		need, hosts, plugins = SystemAdmin, maxAllHosts, "included"
	}
	ex, err := project.ReadExport(paths, system, hosts, languageOf(r))
	var data []byte
	if err == nil {
		data, err = ex.Zip(h.d.Now())
	}
	if err != nil {
		h.d.Log.Error("the project "+p.ID+" could not be downloaded", project.Detail(err))
		code := http.StatusConflict
		if errors.Is(err, project.ErrStorage) {
			code = http.StatusInternalServerError
		}
		h.audit(store.AuditRow{User: userFrom(r.Context()).ID, Project: p.ID, Action: "project download", Args: "plugins " + plugins, Result: "error"})
		h.showDownload(w, r, p, code, sentence(err))
		return
	}
	// The right that decided about the plugins may have ended meanwhile.
	if !h.stillMay(w, r, p, need) {
		return
	}
	if err := h.d.Store.Audit(store.AuditRow{User: userFrom(r.Context()).ID, Project: p.ID, Action: "project download", Result: "ok",
		Args: fmt.Sprintf("plugins %s: sources=%d skills=%d plugins=%d known_hosts=%d", plugins, ex.Sources, ex.Skills, ex.Plugins, ex.Hosts)}); err != nil {
		h.internal(w, r, "the audit row of a download could not be written, so nothing was sent", err)
		return
	}
	hd := w.Header()
	hd.Set("Content-Type", "application/zip")
	hd.Set("Content-Disposition", `attachment; filename="`+p.ID+`-mcplogview.zip"`)
	hd.Set("Content-Length", strconv.Itoa(len(data)))
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(sendWait)) // best effort, as in parseForm
	if _, err := w.Write(data); err == nil && rc.Flush() == nil {
		_ = rc.SetWriteDeadline(time.Time{})
	}
}
