package web

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

// maxKeyUpload is more than project.AddKey accepts, so that it is the one to
// refuse a larger key.
const maxKeyUpload = 65 << 10

// maxOtherHosts is how many hosts are shown that belong to no source,
// on the page of the keys and in a download by an admin of the project.
const maxOtherHosts = 200

func (h *Handler) keysPage(w http.ResponseWriter, r *http.Request, p store.Project) {
	h.showKeys(w, r, p, http.StatusOK, "")
}

// showKeys never gets the key that was sent, only the name for it.
func (h *Handler) showKeys(w http.ResponseWriter, r *http.Request, p store.Project, code int, msg string) {
	hd, ok := h.head(w, r, p, "/keys")
	if !ok {
		return
	}
	set, ok := h.sourceSet(w, r, p)
	if !ok {
		return
	}
	d := struct {
		problem
		Head      projectHead
		Keys      []project.KeyInfo
		KeysError string
		Hosts     []project.TrustedHost
		HostError string
		Others    []project.TrustedHost // trusted, but not of a source
		MaxOthers int                   // set when there are more
		Hidden    int                   // lines of known_hosts about hosts that cannot be named
		Name      string                // of the refused upload
		Generate  string                // the same for a new pair
	}{problem: problem{msg}, Head: hd}
	if strings.HasSuffix(r.URL.Path, "/generate") {
		d.Generate = r.PostForm.Get("name")
	} else if !strings.HasSuffix(r.URL.Path, "/delete") {
		d.Name = r.PostForm.Get("name")
	}
	var err error
	if d.Keys, err = project.Keys(set.paths); err != nil {
		if msg == "" { // else it is in the log already
			h.d.Log.Error("the keys of the project "+p.ID+" could not be read", project.Detail(err))
		}
		d.KeysError = sentence(err)
	}
	known, err := project.ReadKnownHosts(set.paths)
	if err != nil {
		d.HostError = sentence(err)
	}
	var sources []config.Source
	for _, e := range set.Entries {
		sources = append(sources, e.Source) // as written: the server of a refused source is listed, too
	}
	var more bool
	if d.Hosts, d.Others, more, d.Hidden = known.Trusted(sources, maxOtherHosts); more {
		d.MaxOthers = maxOtherHosts
	}
	h.render(w, r, code, "keys.html", p.Name+lang.T(": SSH keys", ": SSH kulcsok"), d)
}

// sentKey reads the key from the text field or the file of the form.
func sentKey(r *http.Request) ([]byte, error) {
	text := r.PostForm.Get("key")
	var file []byte
	if r.MultipartForm != nil && len(r.MultipartForm.File["file"]) > 0 {
		f, err := r.MultipartForm.File["file"][0].Open()
		if err == nil {
			defer f.Close()
			file, err = io.ReadAll(io.LimitReader(f, maxKeyUpload))
		}
		if err != nil {
			return nil, formError(lang.T("The uploaded file cannot be read.", "A feltöltött fájl nem olvasható."))
		}
	}
	switch pasted := strings.TrimSpace(text) != ""; {
	case pasted && len(file) > 0:
		return nil, formError(lang.T("You chose a file and also pasted a text. Give only one of them.", "Fájlt is választottál, és szöveget is beillesztettél. Csak az egyiket add meg."))
	case pasted:
		return []byte(text), nil
	case len(file) > 0:
		return file, nil
	}
	return nil, formError(lang.T("Choose a key file, or paste the text of the key.", "Válassz egy kulcsfájlt, vagy illeszd be a kulcs szövegét."))
}

func (h *Handler) addKey(w http.ResponseWriter, r *http.Request, p store.Project) {
	key, err := sentKey(r)
	if err != nil {
		h.showKeys(w, r, p, http.StatusBadRequest, err.Error())
		return
	}
	h.storeKey(w, r, p, "key add", "key-added", func(paths project.Paths, name string) (project.KeyInfo, error) {
		return project.AddKey(paths, name, key)
	})
}

func (h *Handler) generateKey(w http.ResponseWriter, r *http.Request, p store.Project) {
	h.storeKey(w, r, p, "key generate", "key-generated", project.GenerateKey)
}

func (h *Handler) storeKey(w http.ResponseWriter, r *http.Request, p store.Project, action, what string, store func(project.Paths, string) (project.KeyInfo, error)) {
	paths, _, ok := h.projectRules(w, r, p)
	if !ok {
		return
	}
	k, err := store(paths, strings.TrimSpace(r.PostForm.Get("name")))
	if err != nil { // the errors never quote the key
		h.refuseKey(w, r, p, err)
		return
	}
	h.auditChange(r, p.ID, action, fmt.Sprintf("name=%q type=%s fingerprint=%s", k.Name, k.Type, k.Fingerprint))
	h.refresh(p.ID) // a source may have waited for it
	done(w, r, "/projects/"+p.ID+"/keys", what)
}

// refuseKey shows an error of the package project. One of the storage is not
// the user's doing, so it is logged.
func (h *Handler) refuseKey(w http.ResponseWriter, r *http.Request, p store.Project, err error) {
	code := http.StatusBadRequest
	if errors.Is(err, project.ErrStorage) {
		h.d.Log.Error("the keys of the project "+p.ID+" could not be read or changed", project.Detail(err))
		code = http.StatusInternalServerError
	}
	h.showKeys(w, r, p, code, sentence(err))
}

func (h *Handler) deleteKey(w http.ResponseWriter, r *http.Request, p store.Project) {
	paths, _, ok := h.projectRules(w, r, p)
	if !ok {
		return
	}
	keys, err := project.Keys(paths)
	if err != nil {
		h.refuseKey(w, r, p, err)
		return
	}
	name := r.PostForm.Get("name")
	i := slices.IndexFunc(keys, func(k project.KeyInfo) bool { return k.Name == name })
	if i < 0 {
		h.notFound(w, r)
		return
	}
	k, list := keys[i], "/projects/"+p.ID+"/keys"
	if len(k.UsedBy) == 0 && r.PostForm.Get("confirm") != "yes" {
		text := []string{lang.T("Delete this key: ", "Törlöd ezt a kulcsot: ") + k.Name + lang.T("? The private key cannot be restored.", "? A privát kulcs nem állítható vissza.")}
		if k.Fingerprint != "" {
			text = append(text, lang.T("Fingerprint: ", "Ujjlenyomat: ")+k.Fingerprint)
		}
		h.confirm(w, r, confirmation{Title: lang.T("Delete SSH key", "SSH kulcs törlése"), Text: text, Action: r.URL.Path, Button: lang.T("Delete key", "Kulcs törlése"), Back: list,
			Fields: []field{{"name", k.Name}, {"confirm", "yes"}}})
		return
	}
	err = project.ErrKeyInUse
	if len(k.UsedBy) == 0 {
		err = project.DeleteKey(paths, name)
	}
	if errors.Is(err, project.ErrKeyInUse) {
		h.showKeys(w, r, p, http.StatusConflict, sentence(err))
		return
	}
	if err != nil {
		h.refuseKey(w, r, p, err)
		return
	}
	h.auditChange(r, p.ID, "key delete", fmt.Sprintf("name=%q fingerprint=%s", k.Name, k.Fingerprint))
	h.refresh(p.ID)
	done(w, r, list, "key-deleted")
}
