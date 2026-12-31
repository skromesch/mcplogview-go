package web

import (
	"errors"
	"net/http"
	"os/exec"
	"strings"

	"github.com/skromesch/mcplogview-go/internal/configure"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
	"github.com/skromesch/mcplogview-go/internal/pluginmgr"
)

// The access token with which the hub fetches a plugin from a private repository
// is entered here and never shown. It has nothing to do with the API token of
// the plugin. Only system administrators learn that there is one.

// gitTokenView is what the page of a plugin tells about it.
type gitTokenView struct {
	project.GitTokenInfo
	Error string // why this is not known
	Now   string // the host of the address in the block; "" when it has no usable one
}

func (h *Handler) gitTokenOf(p store.Project, set pluginSet, e project.PluginEntry) *gitTokenView {
	if e.Key == "" {
		return nil
	}
	v := &gitTokenView{}
	v.Now, _ = project.PluginGitHost(e.Ref.Git, h.d.Settings.PluginGitHosts)
	var err error
	if v.GitTokenInfo, err = project.GitTokenOf(set.paths, e.Key, e.Ref.Git); err != nil {
		h.d.Log.Error("the access token of a plugin of the project "+p.ID+" could not be looked at", project.Detail(err))
		v.Error = sentence(err)
	}
	if v.Now == "" && v.Since.IsZero() && v.Error == "" {
		return nil
	}
	return v
}

// repoForm is the form for the repository of a plugin.
type repoForm struct {
	URL, Ref, Subdir string
	Open             bool // it was refused
}

func gitFormOf(r *http.Request) *repoForm {
	text := func(key string) string {
		return strings.TrimSpace(strings.ToValidUTF8(r.PostForm.Get(key), "\uFFFD"))
	}
	return &repoForm{URL: text("git"), Ref: text("ref"), Subdir: strings.TrimSuffix(text("subdir"), "/"), Open: true}
}

// gitFormFor returns nil for a plugin without an address, unless one was entered.
func gitFormFor(r *http.Request, e project.PluginEntry) *repoForm {
	if e.Key == "" || e.Ref.Git == "" {
		return nil
	}
	if !safeMethod(r) && r.PostForm.Has("git") {
		return gitFormOf(r)
	}
	f := &repoForm{URL: e.Ref.Git, Ref: e.Ref.Ref, Subdir: e.Ref.Subdir}
	if _, err := project.PluginGitHost(f.URL, nil); err != nil {
		f.URL = "" // it may have a password
	}
	return f
}

// setGitOf changes where a plugin comes from and leaves the rest of its block,
// and its files, as they are.
func (h *Handler) setGitOf(w http.ResponseWriter, r *http.Request, p store.Project) {
	set, e := h.chosenPlugin(w, r, p)
	if e == nil {
		return
	}
	refuse := func(code int, msg string) { h.showPlugins(w, r, p, code, msg) }
	f, ref := gitFormOf(r), e.Ref
	ref.Git, ref.Ref, ref.Subdir = f.URL, f.Ref, f.Subdir
	var err error
	switch {
	case e.Ref.Git == "":
		err = errors.New(lang.T("This plugin has no git address. Add one by editing its block.", "Ennek a pluginnek nincs git címe. A blokkja szerkesztésével adhatsz meg egyet."))
	case f.URL == "":
		err = errors.New(msgNoGit)
	default:
		// The key could be there twice, or misspelled.
		if _, _, err = project.ParsePluginBlock(string(e.Raw)); err == nil {
			err = h.checkBlock(set, pluginFormPage{Edit: true, Name: e.Key}, ref, e.Ref.Git)
		}
	}
	if err != nil {
		refuse(http.StatusBadRequest, err.Error())
		return
	}
	if !h.editFile(set.paths, set.Digest, r.PostForm.Get("digest"), func(file *configure.File) error {
		if file.SetPluginGit(e.Key, ref.Git, ref.Ref, ref.Subdir) != nil {
			return formError(lang.T("The plugin's block cannot be saved.", "A plugin blokkja nem menthető."))
		}
		return nil
	}, refuse) {
		return
	}
	h.updates.forget(p.ID, e.Key)
	h.auditPlugin(r, p, "plugin edit", e.Name, "", "ok")
	h.refresh(p.ID)
	doneAt(w, r, "/projects/"+p.ID+"/plugins", "plugin-git-saved", "name", e.Name)
}

func (h *Handler) setGitToken(w http.ResponseWriter, r *http.Request, p store.Project) {
	set, e := h.chosenPlugin(w, r, p)
	if e == nil {
		return
	}
	if _, err := project.PluginGitHost(e.Ref.Git, h.d.Settings.PluginGitHosts); err != nil {
		h.showPlugins(w, r, p, http.StatusBadRequest, lang.T("The access token cannot be saved. ", "A hozzáférési token nem menthető. ")+err.Error())
		return
	}
	if err := h.saveGitToken(r, p, set, e.Key, e.Ref.Git); err != nil {
		h.refuseToken(w, r, p, err)
		return
	}
	doneAt(w, r, "/projects/"+p.ID+"/plugins", "plugin-git-token-set", "name", e.Name)
}

// saveGitToken stores the access token of the form.
func (h *Handler) saveGitToken(r *http.Request, p store.Project, set pluginSet, name, address string) error {
	if err := project.SetGitToken(set.paths, name, address, gitUserOf(r), r.PostForm.Get("git-token")); err != nil {
		return err
	}
	h.updates.forget(p.ID, name)
	h.auditPlugin(r, p, "plugin git token set", name, "", "ok")
	return nil
}

func (h *Handler) deleteGitToken(w http.ResponseWriter, r *http.Request, p store.Project) {
	set, e := h.chosenPlugin(w, r, p)
	if e == nil {
		return
	}
	if r.PostForm.Get("confirm") != "yes" {
		h.confirm(w, r, confirmation{Title: lang.T("Delete access token", "Hozzáférési token törlése"),
			Text:   []string{lang.T("Delete the access token for the repository of the plugin ", "Törlöd a(z) ") + e.Name + lang.T("? The installed files stay, but the hub cannot fetch new ones from a private repository until you enter a token again. The token cannot be restored.", " plugin repójának hozzáférési tokenjét? A telepített fájlok megmaradnak, de privát repóból a hub nem tud újat letölteni, amíg nem adsz meg újra tokent. A token nem állítható vissza.")},
			Action: r.URL.Path, Button: lang.T("Delete access token", "Hozzáférési token törlése"), Back: address("/projects/"+p.ID+"/plugins", filterOf(r), "name", e.Name),
			Fields: append(kept(r), field{"digest", r.PostForm.Get("digest")}, field{"name", e.Key}, field{"confirm", "yes"})})
		return
	}
	if err := project.DeleteGitToken(set.paths, e.Key); err != nil {
		h.refuseToken(w, r, p, err)
		return
	}
	h.updates.forget(p.ID, e.Key)
	h.auditPlugin(r, p, "plugin git token delete", e.Name, "", "ok")
	doneAt(w, r, "/projects/"+p.ID+"/plugins", "plugin-git-token-deleted", "name", e.Name)
}

// dropGitToken takes away the access token of a plugin that is gone, so that
// another one that gets its name does not use it.
func (h *Handler) dropGitToken(r *http.Request, p store.Project, paths project.Paths, name string) {
	defer h.updates.forget(p.ID, name)
	switch err := project.DeleteGitToken(paths, name); {
	case err == nil:
		h.auditPlugin(r, p, "plugin git token delete", name, "", "ok")
	case !errors.Is(err, project.ErrNoToken):
		h.d.Log.Error("the access token of a plugin of the project "+p.ID+" could not be deleted", project.Detail(err))
	}
}

// explainFetch turns an error of pluginmgr.Fetch or Latest for the plugin e into a text.
// What git said goes to the log only, as the remote side may have written it.
// check is true when the hub only looked for a newer version.
func (h *Handler) explainFetch(p store.Project, e *project.PluginEntry, token project.GitTokenInfo, err error, check bool) string {
	folder := ""
	if e.Ref.Subdir != "" {
		folder = lang.T("“", "„") + e.Ref.Subdir + "”"
	}
	switch {
	case errors.Is(err, pluginmgr.ErrRef) && check: // it was there when the plugin was installed
		return lang.T("This branch or tag no longer exists in the repository: ", "Ez az ág vagy címke már nincs meg a repóban: ") + e.Ref.Ref + "."
	case errors.Is(err, pluginmgr.ErrRef):
		return lang.T("The repository has no such branch, tag or commit (ref). A commit needs its full ID.", "A repóban nincs ilyen ág, címke vagy commit (ref). Commitnak a teljes azonosítója kell.")
	case errors.Is(err, pluginmgr.ErrSubdir):
		return lang.T("The repository has no such folder (subdir): ", "A repóban nincs ilyen mappa (subdir): ") + folder + "."
	case errors.Is(err, pluginmgr.ErrTree) && folder != "":
		return lang.T("The folder in the repository has a symbolic link or a submodule, so it cannot be installed: ", "A repón belüli mappában szimbolikus link vagy almodul van, ezért nem telepíthető: ") + folder + "."
	case errors.Is(err, pluginmgr.ErrTree):
		return lang.T("The repository has a symbolic link or a submodule, so it cannot be installed.", "A repóban szimbolikus link vagy almodul van, ezért nem telepíthető.")
	case errors.Is(err, pluginmgr.ErrNoPlugin) && folder != "":
		return lang.T("There is no init.lua directly in the folder of the repository, so it is not a plugin: ", "A repó megadott mappájában közvetlenül nincs init.lua, ezért nem plugin: ") + folder + "."
	case errors.Is(err, pluginmgr.ErrNoPlugin):
		return lang.T("There is no init.lua at the root of the repository, so it is not a plugin. If the plugin is in a folder, enter that folder on the page of the plugin.", "A repó gyökerében nincs init.lua, ezért nem plugin. Ha a plugin egy mappában van, add meg azt a plugin oldalán.")
	case errors.Is(err, pluginmgr.ErrTooLarge):
		return lang.T("The repository is too large or has too many files.", "A repó túl nagy vagy túl sok fájl van benne.")
	}
	if check {
		h.d.Log.Error("the repository of a plugin of the project "+p.ID+" could not be checked", err)
	} else {
		h.d.Log.Error("a plugin of the project "+p.ID+" could not be fetched", err)
	}
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return lang.T("git is not installed on the hub's server.", "A hub szerverén nincs telepítve a git.")
	case errors.Is(err, pluginmgr.ErrSignIn):
		msg := lang.T("The sign-in was refused, or there is no such repository: hosts give the same answer for both. ", "A hoszt elutasította a belépést, vagy nincs ilyen repó: a hosztok a kettőre ugyanazt válaszolják. ")
		switch {
		case token.Fits:
			return msg + lang.T("Check the address, the user name, and whether the access token is still valid and may read this repository.", "Ellenőrizd a címet, a felhasználónevet, és hogy a hozzáférési token még érvényes-e, és olvashatja-e ezt a repót.")
		case !token.Since.IsZero():
			return msg + lang.T("The hub did not send the access token, because it was entered for another host: ", "A hub nem küldte el a hozzáférési tokent, mert azt másik hoszthoz adták meg: ") + token.Host + lang.T(". Enter a new one below.", ". Lent adj meg újat.")
		}
		return msg + lang.T("Check the address. If the repository is private, enter an access token for it below.", "Ellenőrizd a címet. Ha a repó privát, lent adj meg hozzá hozzáférési tokent.")
	case errors.Is(err, pluginmgr.ErrRedirect):
		return lang.T("The host sends this address on to another one, which the hub does not follow. Enter the address for cloning, which often ends in .git.", "A hoszt ezt a címet egy másikra irányítja át, a hub pedig nem követ átirányítást. A klónozáshoz való címet add meg, sok helyen .git a vége.")
	case errors.Is(err, pluginmgr.ErrUnreachable):
		return lang.T("The hub cannot reach the host of the repository. Check the address, and whether the hub's server gets to that host.", "A hub nem éri el a repó hosztját. Ellenőrizd a címet, és hogy a hub szervere eljut-e addig a hosztig.")
	case errors.Is(err, pluginmgr.ErrCertificate):
		return lang.T("The hub does not trust the certificate of the host. If it is from your company's own certificate authority, the server administrator can add that one with SSL_CERT_FILE; the hub's guide tells how.", "A hub nem bízik meg a hoszt tanúsítványában. Ha azt a cég saját tanúsítványkiadója adta ki, a szerver üzemeltetője az SSL_CERT_FILE beállítással veheti fel; a hub útmutatója leírja, hogyan.")
	case errors.Is(err, pluginmgr.ErrNotGit):
		return lang.T("There is no git repository at this address, or it is empty.", "Ezen a címen nincs git repó, vagy üres.")
	}
	if check {
		return msgUncheckable
	}
	return lang.T("The repository cannot be fetched. The details are in the hub's log.", "A repó nem tölthető le. A részletek a hub naplójában vannak.")
}

func gitUserOf(r *http.Request) string {
	if user := r.PostForm.Get("git-user"); user != "" {
		return user
	}
	return project.GitUser
}
