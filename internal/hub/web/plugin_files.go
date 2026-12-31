package web

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"mime/multipart"
	"net/http"
	"time"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
	"github.com/skromesch/mcplogview-go/internal/pluginmgr"
)

// The files of a plugin come from its repository, from a zip file that a system
// administrator uploads, or from the plugin folder of the server. What a plugin
// may do comes from its block only, whichever way its files came.

// shelfWait is how long a page waits for the plugin folder of the server.
const shelfWait = 500 * time.Millisecond

// pluginFiles is what the page of a plugin tells about its files.
type pluginFiles struct {
	project.PluginFiles
	Shelf    *project.ShelfPlugin // nil when the server's folder has nothing for it
	Same     bool                 // the folder has the installed files
	Live     liveState            // whether the files are still those that were installed
	NoChange string               // why no files can be installed; "" when they can
}

// version names installed files for people.
type version struct{ ID, Full, From string }

func versionOf(e pluginmgr.LockEntry) (v version) {
	switch {
	case e.Commit != "":
		v = version{Full: e.Commit, From: lang.T("from the git repository", "a git repóból")}
	case e.SHA256 != "":
		v = version{Full: e.SHA256, From: lang.T("from an uploaded zip", "feltöltött zipből")}
		if e.From == "folder" {
			v.From = lang.T("from the server's folder", "a szerver mappájából")
		}
	default:
		return version{From: lang.T("files copied by hand", "kézzel bemásolt fájlok")}
	}
	v.ID = shortID(v.Full)
	return v
}

func (f pluginFiles) Changed() bool   { return f.Live == liveChanged }
func (f pluginFiles) Unknown() bool   { return f.Live == liveUnknown }
func (f pluginFiles) Now() version    { return versionOf(f.Entry) }
func (f pluginFiles) Before() version { return versionOf(f.Previous.Entry) }

func shortID(s string) string { return s[:min(12, len(s))] }

// onShelf looks for the plugins without a repository in the plugin folder of
// the server and marks the rows whose files differ from what is there.
func (h *Handler) onShelf(rows []pluginRow, set pluginSet, installed map[string]pluginmgr.LockEntry, live liveCheck) map[string]project.ShelfPlugin {
	var names []string
	for _, e := range set.Entries {
		if e.Key != "" && e.Ref.Git == "" {
			names = append(names, e.Key)
		}
	}
	found := h.shelf.Look(names, shelfWait)
	for i, e := range set.Entries {
		if e.Key == "" || e.Ref.Git != "" {
			continue
		}
		// Of files that were copied by hand nobody knows whether they differ.
		on, was := found[e.Key], installed[e.Key]
		if on.Digest == "" || was == (pluginmgr.LockEntry{}) {
			continue
		}
		if rows[i].Differs = was.SHA256 != on.Digest; !rows[i].Differs {
			now := live(e.Key)
			rows[i].Differs, rows[i].Unknown = now == liveChanged, now == liveUnknown
		}
	}
	return found
}

// liveState tells whether a plugin's files are still those that the hub installed.
type liveState int

const (
	liveSame liveState = iota // also when there is nothing to compare with
	liveChanged
	liveUnknown // the time was over
)

// liveCheck tells it for one page.
type liveCheck func(name string) liveState

// liveFiles returns the check for one page: all its answers together take no
// longer than liveWait, and no plugin is looked at twice.
func (h *Handler) liveFiles(paths project.Paths, installed map[string]pluginmgr.LockEntry) liveCheck {
	end := time.Now().Add(h.liveWait)
	known := map[string]liveState{}
	return func(name string) liveState {
		was := installed[name].SHA256
		if was == "" {
			return liveSame
		}
		if st, ok := known[name]; ok {
			return st
		}
		st := liveSame
		if sum, ok := h.live.Digest(paths, name, time.Until(end)); !ok {
			st = liveUnknown
		} else if sum != was {
			st = liveChanged
		}
		known[name] = st
		return st
	}
}

// addFiles adds what only system administrators may know of the files. log is
// false when the page is about an error that is in the log already.
func (h *Handler) addFiles(row *pluginRow, p store.Project, set pluginSet, at int, shelf map[string]project.ShelfPlugin, live liveCheck, log bool) {
	e := set.Entries[at]
	if e.Key == "" {
		return
	}
	files, err := project.FilesOfPlugin(set.paths, e.Key)
	if err != nil {
		if log {
			h.d.Log.Error("the files of a plugin of the project "+p.ID+" could not be looked at", project.Detail(err))
		}
		return
	}
	row.Files = &pluginFiles{PluginFiles: files, NoChange: e.Refused, Live: live(e.Key)}
	if on, ok := shelf[e.Key]; ok && (on.There || on.Pending) {
		if on.Error != "" {
			on.Error = sentence(errors.New(on.Error))
		}
		row.Files.Shelf, row.Files.Same = &on, on.Digest != "" && on.Digest == files.Entry.SHA256 && row.Files.Live == liveSame
	}
}

// takesUpload lets the form of the route have a large file. Whoever may not
// send it is refused before it is read.
func (h *Handler) takesUpload(rt route) route {
	rt.upload = func(w http.ResponseWriter, r *http.Request) (leave func(), ok bool) {
		if h.foreign(r) {
			h.errorPage(w, r, http.StatusForbidden, msgCSRF)
			return nil, false
		}
		_, may, err := h.projectRights(userFrom(r.Context()), r.PathValue("p"))
		if !h.allowed(w, r, rt.action, may, err) {
			return nil, false
		}
		if leave, ok = h.uploads.enter(""); !ok {
			h.errorPage(w, r, http.StatusTooManyRequests, lang.T("Others are uploading plugins too. Try again a little later.", "Most mások is töltenek fel plugint. Próbáld újra kicsit később."))
		}
		return leave, ok
	}
	return rt
}

// fileChange is one way to change the files of a plugin.
type fileChange struct {
	action, args string // for the audit log
	done         string // a key of doneTexts
	late         string // what to say when the time was over
	// get puts the new files into an empty folder. Its error goes to the page.
	get func(ctx context.Context, dir string) (pluginmgr.LockEntry, error)
	// restore is the ID of the previous version, which is to come back instead.
	restore string
	// check tells whether the block, as it is right before the change, still
	// allows it.
	check func(now project.PluginEntry) error
	// source and content are for the question before files are replaced that
	// were copied by hand. With askAgain the form must be sent again as a whole.
	source, content string
	path            string // where that question is sent; "" for the address of the request
	askAgain        string
}

// changeFiles changes the files of the plugin that a form names in the way that
// plan returns. This may take long, so what allowed it is checked again before
// the new files run on trial and right before they go live.
func (h *Handler) changeFiles(w http.ResponseWriter, r *http.Request, p store.Project, plan filePlan) {
	leave, ok := h.syncs.enter(p.ID)
	if !ok {
		h.showPlugins(w, r, p, http.StatusConflict, msgSyncRunning)
		return
	}
	defer leave()
	if set, e := h.chosenPlugin(w, r, p); e != nil {
		h.putFiles(w, r, p, set, e, plan, "")
	}
}

// filePlan says how the files of a plugin are to change.
type filePlan func(set pluginSet, e *project.PluginEntry) (fileChange, error)

// putFiles is changeFiles for the block e. The caller holds the project's place in
// h.syncs. before is said first when the files cannot be changed.
func (h *Handler) putFiles(w http.ResponseWriter, r *http.Request, p store.Project, set pluginSet, e *project.PluginEntry, plan filePlan, before string) {
	c, err := plan(set, e)
	if err == nil && e.Refused != "" {
		err = formError(e.Refused)
	}
	if err != nil {
		h.showPlugins(w, r, p, http.StatusBadRequest, before+err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.syncWait)
	defer cancel()
	allowed := func() error {
		if !h.stillMay(w, r, p, SystemAdmin) {
			return errAnswered
		}
		return h.sameBlock(p, *e, c.check)
	}
	log := func(msg string, err error) { h.d.Log.Error("project "+p.ID+": "+msg, err) }
	why, lacks := "", "" // the new files do not load, and what they ask for
	try := func(ctx context.Context, dir string) error {
		if err := allowed(); err != nil {
			return err
		}
		if !e.Ref.IsEnabled() {
			return h.d.Manager.CheckNewFiles(p.ID, e.Key, dir)
		}
		res, err := h.d.Manager.TryPlugin(ctx, p.ID, e.Key, dir)
		if why = res.Error; err != nil {
			if m, _ := project.ManifestIn(dir); m != nil {
				if lacks = project.MissingSettings(m, e.Ref); lacks != "" {
					lacks = " " + lang.T("In the new version ", "Az új változatban ") + ended(lacks)
				}
			}
		}
		return err
	}
	var entry pluginmgr.LockEntry
	if c.get != nil {
		entry, err = project.InstallPlugin(ctx, set.paths, project.PluginInstall{Name: e.Key, Replace: r.PostForm.Get("confirm") == "yes", Get: c.get, Try: try, Allowed: allowed, Log: log})
	} else {
		entry, err = project.RestorePlugin(ctx, set.paths, project.PluginRestore{Name: e.Key, ID: c.restore, Try: try, Allowed: allowed, Log: log})
	}
	if errors.Is(err, project.ErrPluginFolder) {
		if c.askAgain != "" {
			h.showPlugins(w, r, p, http.StatusConflict, before+c.askAgain)
			return
		}
		h.confirm(w, r, confirmation{
			Title:  lang.T("Replace a plugin that was copied by hand", "Kézzel bemásolt plugin lecserélése"),
			Text:   []string{lang.T("The folder of the plugin ", "A(z) ") + e.Name + lang.T(" has files that were not put there by ", " plugin mappájában olyan fájlok vannak, amelyeket nem ") + c.source + lang.T(". If you continue, they are replaced by ", " tett oda. Ha folytatod, ") + c.content + lang.T(". The present files are kept as the previous version.", " kerül a helyükre. A mostani fájlok előző változatként megmaradnak.")},
			Action: cmp.Or(c.path, r.URL.Path), Button: lang.T("Replace files", "Fájlok lecserélése"), Back: address("/projects/"+p.ID+"/plugins", filterOf(r), "name", e.Name),
			Fields: append(kept(r), field{"digest", set.Digest}, field{"name", e.Key}, field{"confirm", "yes"}),
		})
		return
	}
	if err != nil {
		h.auditPlugin(r, p, c.action, e.Name, c.args, "error")
		// The page is for those who may see it now, not when the change began.
		if errors.Is(err, errAnswered) || !h.stillMay(w, r, p, SystemAdmin) {
			return
		}
		code, msg := http.StatusBadRequest, sentence(err)
		switch {
		case errors.Is(err, project.ErrConflict):
			code, msg = http.StatusConflict, msgConflict+"."
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			msg = c.late
		case errors.Is(err, project.ErrPluginTrial) && e.Ref.IsEnabled():
			msg = lang.T("The plugin does not start with the new files: ", "A plugin az új fájlokkal nem indul el: ") + ended(why) + lacks + lang.T(" If the new version needs new settings, switch the plugin off, install the files, enter the settings, try the plugin, then switch it on.", " Ha az új változatnak új beállítás kell, kapcsold ki a plugint, telepítsd a fájlokat, add meg a beállítást, próbáld ki, majd kapcsold be.")
		case errors.Is(err, project.ErrStorage):
			h.d.Log.Error("a plugin of the project "+p.ID+" could not be installed", project.Detail(err))
			code = http.StatusInternalServerError
		}
		h.showPlugins(w, r, p, code, before+msg+whatStays(set.paths, e.Key))
		return
	}
	switch {
	case entry.Commit != "":
		c.args += " commit=" + entry.Commit
	case entry.SHA256 != "":
		c.args += " sha256=" + shortID(entry.SHA256)
	}
	h.updates.forget(p.ID, e.Key)
	h.auditPlugin(r, p, c.action, e.Name, c.args, "ok")
	if !e.Ref.IsEnabled() { // nothing that runs has changed
		c.done = "plugin-files-off"
	} else if err := h.rebuild(p.ID); err != nil {
		h.d.Log.Error("the project "+p.ID+" could not be rebuilt", project.Detail(err))
		c.done = "plugin-not-live"
	}
	doneAt(w, r, "/projects/"+p.ID+"/plugins", c.done, "name", e.Name)
}

// whatStays tells after a failure which files the plugin has.
func whatStays(paths project.Paths, name string) string {
	if f, err := project.FilesOfPlugin(paths, name); err == nil && !f.Any {
		return msgNothingYet
	}
	return msgOldStays
}

// sameBlock makes sure that the block is still the one that the new files were
// chosen for and are tried with.
func (h *Handler) sameBlock(p store.Project, e project.PluginEntry, check func(project.PluginEntry) error) error {
	paths, err := h.d.Manager.Paths(p.ID)
	if err != nil {
		return err
	}
	g, err := h.d.Store.Grants(p.ID)
	if err != nil {
		return err
	}
	now, err := project.ReadPlugins(paths, g)
	if err != nil {
		return project.ErrConflict
	}
	n := now.Find(e.Key)
	if n < 0 || !bytes.Equal(now.Entries[n].Raw, e.Raw) || now.Entries[n].Refused != "" {
		return project.ErrConflict
	}
	if check != nil && check(now.Entries[n]) != nil {
		return project.ErrConflict
	}
	return nil
}

// explained turns an error about a folder or zip file into one for the page.
func explained(e pluginmgr.LockEntry, err error) (pluginmgr.LockEntry, error) {
	if err != nil {
		err = project.ExplainPluginFiles(err)
	}
	return e, err
}

var msgInstallLate = lang.T("The installation took too long.", "A telepítés túllépte az időkorlátot.")

// uploadPlugin installs the plugin from the zip file in the form.
func (h *Handler) uploadPlugin(w http.ResponseWriter, r *http.Request, p store.Project) {
	h.changeFiles(w, r, p, h.fromUpload(r))
}

// zipOfForm returns the zip file in the form.
func zipOfForm(r *http.Request) (*multipart.FileHeader, error) {
	if r.MultipartForm == nil || len(r.MultipartForm.File["file"]) != 1 || r.MultipartForm.File["file"][0].Size == 0 {
		return nil, formError(lang.T("Choose a zip file.", "Válassz ki egy zip fájlt."))
	}
	return r.MultipartForm.File["file"][0], nil
}

func (h *Handler) fromUpload(r *http.Request) filePlan {
	return func(set pluginSet, e *project.PluginEntry) (fileChange, error) {
		c := fileChange{action: "plugin install", args: " from=upload", done: "plugin-installed", late: msgInstallLate,
			askAgain: lang.T("The folder of the plugin ", "A(z) ") + e.Name + lang.T(" has files that were copied by hand. To replace them, tick this at the upload and choose the zip again.", " plugin mappájában kézzel bemásolt fájlok vannak. Ha le akarod cserélni őket, jelöld be ezt a feltöltésnél, és válaszd ki újra a zipet.")}
		head, err := zipOfForm(r)
		if err != nil {
			return c, err
		}
		c.get = func(ctx context.Context, dir string) (pluginmgr.LockEntry, error) {
			f, err := head.Open()
			if err != nil {
				return explained(pluginmgr.LockEntry{}, err)
			}
			defer f.Close()
			return explained(project.UnpackPlugin(ctx, f, head.Size, dir))
		}
		return c, nil
	}
}

// installPlugin installs the plugin from the plugin folder of the server: what
// is there now, which may be newer than what the page showed.
func (h *Handler) installPlugin(w http.ResponseWriter, r *http.Request, p store.Project) {
	h.changeFiles(w, r, p, h.fromFolder(p))
}

func (h *Handler) fromFolder(p store.Project) filePlan {
	return func(set pluginSet, e *project.PluginEntry) (fileChange, error) {
		c := fileChange{action: "plugin install", args: " from=folder", path: "/projects/" + p.ID + "/plugins/install", done: "plugin-installed", late: msgInstallLate,
			source: lang.T("an installation", "a telepítés"), content: lang.T("the contents of the server's plugin folder", "a szerver pluginmappájának tartalma"),
			get: func(ctx context.Context, dir string) (pluginmgr.LockEntry, error) {
				return explained(h.shelf.Get(ctx, p.ID, e.Key, dir))
			}}
		switch {
		case !h.shelf.On():
			return c, formError(lang.T("The server has no plugin folder (HUB_PLUGIN_DIR).", "A szervernek nincs pluginmappája (HUB_PLUGIN_DIR)."))
		case e.Ref.Git != "":
			return c, formError(lang.T("The block of this plugin gives a git address, so it cannot be installed from the server's folder.", "Ennek a pluginnek a blokkja git címet ad meg, ezért a szerver mappájából nem telepíthető."))
		}
		return c, nil
	}
}

// restorePlugin swaps the files with those before the last installation.
func (h *Handler) restorePlugin(w http.ResponseWriter, r *http.Request, p store.Project) {
	h.changeFiles(w, r, p, func(set pluginSet, e *project.PluginEntry) (fileChange, error) {
		return fileChange{action: "plugin restore", done: "plugin-restored", late: lang.T("Restoring took too long.", "A visszaállítás túllépte az időkorlátot."), restore: r.PostForm.Get("previous")}, nil
	})
}
