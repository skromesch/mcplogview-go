package web

import (
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

// A plugin chooses its hosts during a call, so nobody can check them as those
// of sources. The project's admins can trust a host before that, but only one
// that the plugin itself could reach, at the port of its block. The hub never
// logs in there for this, and no page tells which addresses the block allows.

const (
	maxHostArg = 64 // characters of a refused address in the audit log
)

var (
	msgPluginHost = lang.T("This plugin may not reach this server, so the hub did not look for it. Enter the IPv4 address of the server, without a name or port. If the address is right, ask the system administrator to allow it for the plugin.", "Ezt a szervert ez a plugin nem érheti el, ezért a hub nem kereste meg. A szerver IPv4-címét add meg, név és port nélkül. Ha a cím helyes, kérd meg a rendszeradmint, hogy engedélyezze a pluginnek.")
)

// pluginHost finds the plugin and the host that a form names, with the block
// and the grants as they are now. It returns nil when it answered the request.
func (h *Handler) pluginHost(w http.ResponseWriter, r *http.Request, p store.Project) (project.Paths, *checkResult) {
	set, ok := h.pluginSet(w, r, p)
	if !ok {
		return set.paths, nil
	}
	name, host := r.PostForm.Get("name"), strings.TrimSpace(r.PostForm.Get("host"))
	n := set.FindSSH(name)
	if n < 0 {
		h.notFound(w, r)
		return set.paths, nil
	}
	c := &checkResult{Plugin: name, N: n, Host: host, Again: []field{{"name", name}, {"host", host}}}
	if c.Port, ok = set.Entries[n].SSHTarget(host); !ok {
		if short := []rune(host); len(short) > maxHostArg {
			host = string(short[:maxHostArg]) + "…"
		}
		h.auditHost(r, p, c, "host key fetch", fmt.Sprintf("host=%q", host), "refused")
		h.showPlugins(w, r, p, http.StatusBadRequest, msgPluginHost)
		return set.paths, nil
	}
	c.Target = net.JoinHostPort(host, strconv.Itoa(c.Port))
	return set.paths, c
}

// checkPluginHost asks a host for its key and shows it.
func (h *Handler) checkPluginHost(w http.ResponseWriter, r *http.Request, p store.Project) {
	paths, c := h.pluginHost(w, r, p)
	if c == nil {
		return
	}
	ctx, leave, ok := h.contact(r)
	if !ok {
		h.showPlugins(w, r, p, http.StatusTooManyRequests, msgBusy)
		return
	}
	defer leave()
	h.askKey(ctx, r, p, paths, c)
	if !h.stillManages(w, r, p) {
		return
	}
	if c.State == "" {
		c.State = "trusted"
	}
	h.showCheck(w, r, p, http.StatusOK, c)
}

// trustPluginHost is trustHost for a plugin, without a login afterwards.
func (h *Handler) trustPluginHost(w http.ResponseWriter, r *http.Request, p store.Project) {
	paths, c := h.pluginHost(w, r, p)
	if c == nil {
		return
	}
	ctx, leave, ok := h.contact(r)
	if !ok {
		h.showPlugins(w, r, p, http.StatusTooManyRequests, msgBusy)
		return
	}
	defer leave()
	if h.acceptKey(ctx, w, r, p, paths, c) {
		c.State = "trusted"
		h.showCheck(w, r, p, http.StatusOK, c)
	}
}
