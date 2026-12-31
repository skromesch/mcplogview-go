package web

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

// The token of a plugin that reads a web API is written here and never shown.
// Only system administrators see whether it is set; the admins of the project
// see in their audit log that it was changed.

// pluginToken is what the page of a plugin tells about its token.
type pluginToken struct {
	Since  time.Time // zero: not set
	Error  string    // why this is not known
	Shared []string  // other plugins that send the same one
	Plain  bool      // it goes over http://
}

func (h *Handler) tokenOf(p store.Project, set pluginSet, at int) *pluginToken {
	file, ok := set.Entries[at].TokenFile()
	if !ok {
		return nil
	}
	t := &pluginToken{Plain: strings.HasPrefix(strings.ToLower(set.Entries[at].Ref.HTTP.BaseURL), "http:")}
	for i, e := range set.Entries {
		if other, ok := e.TokenFile(); ok && i != at && strings.EqualFold(other, file) {
			t.Shared = append(t.Shared, e.Name)
		}
	}
	var err error
	if t.Since, err = project.TokenSince(set.paths, file); err != nil {
		h.d.Log.Error("the token of a plugin of the project "+p.ID+" could not be looked at", project.Detail(err))
		t.Error = sentence(err)
	}
	return t
}

// chosenToken is chosenPlugin for one that has a tokenFile.
func (h *Handler) chosenToken(w http.ResponseWriter, r *http.Request, p store.Project) (set pluginSet, e *project.PluginEntry, file string) {
	if set, e = h.chosenPlugin(w, r, p); e == nil {
		return set, nil, ""
	}
	file, ok := e.TokenFile()
	if !ok {
		h.showPlugins(w, r, p, http.StatusBadRequest, lang.T("The block of this plugin gives no usable http.tokenFile, so there is nowhere to save the token.", "Ennek a pluginnek a blokkja nem ad meg használható http.tokenFile értéket, ezért nincs hová menteni a tokent."))
		return set, nil, ""
	}
	return set, e, file
}

// refuseToken shows an error of the package project, which never quotes a token.
func (h *Handler) refuseToken(w http.ResponseWriter, r *http.Request, p store.Project, err error) {
	code := http.StatusBadRequest
	if errors.Is(err, project.ErrStorage) {
		h.d.Log.Error("the token of a plugin of the project "+p.ID+" could not be changed", project.Detail(err))
		code = http.StatusInternalServerError
	}
	h.showPlugins(w, r, p, code, sentence(err))
}

func (h *Handler) setPluginToken(w http.ResponseWriter, r *http.Request, p store.Project) {
	set, e, file := h.chosenToken(w, r, p)
	if e == nil {
		return
	}
	if err := project.SetToken(set.paths, file, []byte(r.PostForm.Get("token"))); err != nil {
		h.refuseToken(w, r, p, err)
		return
	}
	h.d.Manager.TokensChanged(p.ID)
	h.auditPlugin(r, p, "plugin token set", e.Name, "", "ok")
	// A plugin that runs reads the token at its next request. One that could not
	// load may have waited for it.
	if e.Ref.IsEnabled() && pluginState(*e, set.Entries, h.d.Manager.Status(p.ID)).Class != "ok" {
		if err := h.d.Manager.Rebuild(p.ID); err != nil {
			h.d.Log.Error("the project "+p.ID+" could not be rebuilt", project.Detail(err))
		}
	}
	doneAt(w, r, "/projects/"+p.ID+"/plugins", "plugin-token-set", "name", e.Name)
}

func (h *Handler) deletePluginToken(w http.ResponseWriter, r *http.Request, p store.Project) {
	set, e, file := h.chosenToken(w, r, p)
	if e == nil {
		return
	}
	if r.PostForm.Get("confirm") != "yes" {
		text := []string{lang.T("Delete the token of the plugin ", "Törlöd a(z) ") + e.Name + lang.T("? The plugin cannot reach the API until you enter a new one. The token cannot be restored.", " plugin tokenjét? A plugin nem éri el az API-t, amíg nem adsz meg újat. A token nem állítható vissza.")}
		for i := range set.Entries {
			if &set.Entries[i] == e {
				if t := h.tokenOf(p, set, i); t != nil && len(t.Shared) > 0 {
					text = append(text, lang.T("The same token is used by: ", "Ugyanezt a tokent használja: ")+strings.Join(t.Shared, ", ")+".")
				}
			}
		}
		h.confirm(w, r, confirmation{Title: lang.T("Delete token", "Token törlése"), Text: text, Action: r.URL.Path, Button: lang.T("Delete token", "Token törlése"),
			Back:   address("/projects/"+p.ID+"/plugins", filterOf(r), "name", e.Name),
			Fields: append(kept(r), field{"digest", r.PostForm.Get("digest")}, field{"name", e.Key}, field{"confirm", "yes"})})
		return
	}
	if err := project.DeleteToken(set.paths, file); err != nil {
		h.refuseToken(w, r, p, err)
		return
	}
	h.auditPlugin(r, p, "plugin token delete", e.Name, "", "ok")
	doneAt(w, r, "/projects/"+p.ID+"/plugins", "plugin-token-deleted", "name", e.Name)
}
