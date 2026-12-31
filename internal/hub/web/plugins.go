package web

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/configure"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
	"github.com/skromesch/mcplogview-go/internal/manifest"
	"github.com/skromesch/mcplogview-go/internal/pluginmgr"
)

// A plugin runs on the server and reaches what its block allows, so only
// system administrators see and change the blocks. The project's admins see
// names, descriptions, states, load errors and what a plugin registered, and
// the hub puts no path of the server into any of these.

const (
	syncWait = 2 * time.Minute
	maxSyncs = 1 // of one project at the same time
)

var (
	msgPluginsLocked = lang.T("A source or plugin in the settings file cannot be read, so the plugins cannot be changed here. This can be fixed on the server, in the file mcplogview.json.", "A beállításfájl egyik forrása vagy pluginje olvashatatlan, ezért a pluginek itt nem módosíthatók. Javítani a szerveren, a mcplogview.json fájlban lehet.")
	msgSyncRunning   = lang.T("A sync or an installation is running in this project. Wait until it ends, then try again.", "Ebben a projektben épp fut egy szinkronizálás vagy telepítés. Várd meg, amíg véget ér, és próbáld újra.")
	msgOldStays      = lang.T(" The present version of the plugin stays in effect.", " A plugin eddigi változata maradt érvényben.")
	msgNothingYet    = lang.T(" The plugin still has no files.", " A pluginnek továbbra sincsenek fájljai.")
)

// newPluginBlock is what the form for a new plugin starts with.
const newPluginBlock = "{\n  \"name\": \"\",\n  \"description\": \"\",\n  \"allow\": [],\n  \"opts\": {}\n}"

// pluginSet is what the plugins of a project are checked with, and the blocks
// as they are now. broken tells why the config file cannot be read.
type pluginSet struct {
	project.PluginFile
	paths  project.Paths
	grants store.Grants
	broken string
}

// pluginSet answers the request itself when it fails.
func (h *Handler) pluginSet(w http.ResponseWriter, r *http.Request, p store.Project) (s pluginSet, ok bool) {
	s.paths, s.grants, ok = h.projectRules(w, r, p)
	if !ok {
		return s, false
	}
	var err error
	if s.PluginFile, err = project.ReadPlugins(s.paths, s.grants); err != nil {
		s.broken = sentence(err)
	}
	return s, true
}

type pluginRow struct {
	Name, State, Class, Error string
	ID                        string // as in the address of its page
	N                         int    // its place, for the same
	SSH                       string // name in the form for a new host; "" without ssh
	Description               string
	Runs                      bool // the next four are of the running plugin
	Sources                   []pluginSource
	Tools                     []toolRow
	MoreSources, MoreTools    int // that are not in the lists

	// For system administrators only.
	Key     string // "" for a block that cannot be changed here
	Off     bool
	Nets    []string // that an ssh plugin may reach
	MoreNet int      // that are not among them
	Git     string   // host of the repository; "" when it has no usable address
	Ref     string
	Subdir  string
	Commit  string        // of the files that the last sync installed
	Other   bool          // these came from another address, ref or folder than the block names
	Token   *pluginToken  // nil without a tokenFile
	Change  *repoForm     // of its repository; nil without one
	Access  *gitTokenView // for its repository; nil without one
	NoSync  string        // why it cannot be synced; "" when it can
	Files   *pluginFiles  // nil when they cannot be looked at
	Update  *updateView   // nil when there is nothing to compare with its repository
	News    string        // what the list notes of its repository
	Differs bool          // from what the plugin folder of the server has
	Unknown bool          // whether it differs
	Steps   *pluginSteps  // of one that is switched off
	Log     *pluginLogView

	Settings      *settingsForm // that the plugin asks for; nil when they cannot be changed here
	manifest      *manifest.Manifest
	manifestError string // why there is none although the plugin has the file
}

// pluginState tells how the block e is doing.
func pluginState(e project.PluginEntry, all []project.PluginEntry, st project.Status) (row pluginRow) {
	row = pluginRow{Name: e.Name, State: lang.T("running", "fut"), Class: "ok", Error: e.Refused}
	if row.Name == "" {
		row.Name = lang.T("(unnamed)", "(névtelen)")
	}
	switch {
	case !e.Ref.IsEnabled():
		row.State, row.Class = lang.T("switched off", "kikapcsolva"), "off"
	case e.Refused != "":
		row.State, row.Class = lang.T("not working", "nem működik"), "bad"
	case !st.OK:
		row.State, row.Class, row.Error = lang.T("unknown", "nem ismert"), "off", st.Error
	default:
		for _, i := range st.Issues {
			// An issue with the name may be about another block of that name.
			if i.Kind == "plugin" && i.ID == e.Name && !slices.ContainsFunc(all, func(o project.PluginEntry) bool { return o.Name == i.ID && o.Refused == i.Msg }) {
				row.State, row.Class, row.Error = lang.T("error", "hiba"), "bad", i.Msg
			}
		}
	}
	return row
}

func (h *Handler) pluginsPage(w http.ResponseWriter, r *http.Request, p store.Project) {
	h.showPlugins(w, r, p, http.StatusOK, "")
}

// at returns the place of the block that an address or form names, or -1. The
// place tells blocks of the same name apart, as for sources.
func (s pluginSet) at(name, place string) int {
	if n, err := strconv.Atoi(place); err == nil && n >= 0 && n < len(s.Entries) && s.Entries[n].Name == name {
		return n
	}
	if name == "" {
		return -1
	}
	return slices.IndexFunc(s.Entries, func(e project.PluginEntry) bool { return e.Name == name || e.Key == name })
}

func pluginKey(name string, n int) []string { return []string{"name", name, "n", strconv.Itoa(n)} }

// pluginRows has what all admins of the project may know.
func (h *Handler) pluginRows(p store.Project, set pluginSet) (out []pluginRow) {
	st := h.d.Manager.Status(p.ID)
	given, known := h.offers(p, set.Entries)
	for i, e := range set.Entries {
		row := pluginState(e, set.Entries, st)
		row.ID, row.N, row.Description = e.Name, i, e.Description
		m, err := project.PluginManifest(set.paths, e.Key)
		if row.manifest = m; err != nil {
			row.manifestError = err.Error()
		} else if m != nil && row.Description == "" {
			row.Description = project.Words(m.Description)
		}
		row.addOffers(p, given, known)
		if e.UsesSSH() {
			row.SSH = e.Ref.Name
		}
		out = append(out, row)
	}
	return out
}

func pluginList(r *http.Request, p store.Project, rows []pluginRow, at int) *listView {
	l := newList(r, "/projects/"+p.ID+"/plugins", lang.T("Plugins", "Pluginek"))
	g := &listGroup{}
	for _, row := range rows {
		note := row.State
		if row.Differs {
			note += lang.T(", differs", ", eltér")
		} else if row.Unknown {
			note += lang.T(", cannot be checked", ", nem ellenőrizhető")
		}
		note += row.News
		g.Items = append(g.Items, listItem{Name: row.Name, Sub: lang.Each(row.Description, func(s string) string { return beginning(s, 80) }), Note: note, Dot: row.Class, URL: l.at(pluginKey(row.ID, row.N)...), On: row.N == at,
			Text: strings.Join([]string{row.Name, note, row.Error, row.Description}, " ")})
	}
	l.Groups = append(l.Groups, g)
	l.done()
	l.Find, l.Empty = lang.T("Filter ", "Szűrés ")+lang.Count(l.Total, "plugin", "plugins", "plugin között"), lang.T("There are no plugins yet.", "Még nincs plugin.")
	return l
}

func (h *Handler) showPlugins(w http.ResponseWriter, r *http.Request, p store.Project, code int, msg string) {
	hd, ok := h.head(w, r, p, "/plugins")
	if !ok {
		return
	}
	set, ok := h.pluginSet(w, r, p)
	if !ok {
		return
	}
	d := struct {
		problem
		Head     projectHead
		List     *listView
		Broken   string
		System   bool
		Row      *pluginRow // the selected one
		SSH      bool       // a plugin has it
		Host     string     // the host that was refused
		Digest   string     // the rest is for system administrators only
		Editable bool
		Hosts    []string
		Shelf    bool // the server has a plugin folder
	}{problem: problem{msg}, Head: hd, Broken: set.broken, System: hd.rights.may(SystemAdmin)}
	if !safeMethod(r) {
		d.Host = r.PostForm.Get("host")
	}
	at, v := -1, values(r)
	asked := v.Has("name") || v.Has("n")
	if asked {
		at = set.at(v.Get("name"), v.Get("n"))
	}
	rows := h.pluginRows(p, set)
	var installed map[string]pluginmgr.LockEntry
	var shelf map[string]project.ShelfPlugin
	var live liveCheck
	if d.System {
		var err error
		if installed, err = project.InstalledPlugins(set.paths); err != nil && d.text == "" { // else it is in the log already
			h.d.Log.Error("the plugins of the project "+p.ID+" could not be read", project.Detail(err))
			d.text = sentence(err)
		}
		live = h.liveFiles(set.paths, installed)
		if at >= 0 {
			live(set.Entries[at].Key) // first, as the page is about this one
		}
		shelf = h.onShelf(rows, set, installed, live)
		h.markUpdates(p, rows, set, installed, live)
	}
	d.List = pluginList(r, p, rows, at)
	d.SSH = slices.ContainsFunc(rows, func(row pluginRow) bool { return row.SSH != "" })
	if at >= 0 {
		d.Row = &rows[at]
		d.List.pick(pluginKey(d.Row.ID, at)...)
	} else if asked && code == http.StatusOK && set.broken == "" {
		h.notFound(w, r)
		return
	}
	if d.System {
		d.Digest, d.Editable, d.Hosts, d.Shelf = set.Digest, set.Editable, h.d.Settings.PluginGitHosts, h.shelf.On()
		if d.Editable {
			d.List.New, d.List.NewLabel = address(d.List.Base+"/new", d.List.Q), lang.T("New plugin", "Új plugin")
		} else if d.Broken == "" {
			d.Broken = msgPluginsLocked
		}
		if d.Row != nil {
			h.addBlock(d.Row, set.Entries[at], installed)
			if installed != nil {
				h.addFiles(d.Row, p, set, at, shelf, live, d.text == "")
			}
			d.Row.Update = h.updateOf(p, set, set.Entries[at], installed[set.Entries[at].Key], live, safeMethod(r) && code == http.StatusOK)
			d.Row.Token = h.tokenOf(p, set, at)
			d.Row.Change = gitFormFor(r, set.Entries[at])
			d.Row.Access = h.gitTokenOf(p, set, set.Entries[at])
			h.addSettings(d.Row, r, set, set.Entries[at])
			h.addLog(d.Row, r, p, set, at)
			if d.Row.Off {
				d.Row.Steps = stepsOf(d.Row, set.Entries[at], d.Row.Settings != nil && d.Row.Settings.Refused)
			}
		}
	}
	title := p.Name + lang.T(": plugins", ": pluginek")
	if d.Row != nil {
		title = d.Row.Name + ", " + title
	}
	h.render(w, r, code, "plugins.html", title, d)
}

// maxNets is how many networks of a plugin its page names beside a field.
const maxNets = 5

// addBlock adds what only system administrators may know of the block e.
func (h *Handler) addBlock(row *pluginRow, e project.PluginEntry, installed map[string]pluginmgr.LockEntry) {
	from := installed[e.Key]
	row.Key, row.Off, row.Ref, row.Subdir, row.Commit = e.Key, !e.Ref.IsEnabled(), e.Ref.Ref, e.Ref.Subdir, from.Commit
	row.Other = fromElsewhere(e, from)
	if e.UsesSSH() && e.Ref.SSH != nil {
		row.Nets = e.Ref.SSH.AllowedCIDRs[:min(len(e.Ref.SSH.AllowedCIDRs), maxNets)]
		row.MoreNet = len(e.Ref.SSH.AllowedCIDRs) - len(row.Nets)
	}
	if e.Ref.Git != "" {
		host, err := h.syncable(e)
		if row.Git = host; err != nil {
			row.NoSync = err.Error()
		}
	}
}

// syncable returns the host that a plugin may be installed from.
func (h *Handler) syncable(e project.PluginEntry) (host string, err error) {
	if host, err = project.PluginGitHost(e.Ref.Git, h.d.Settings.PluginGitHosts); err == nil && e.Refused != "" {
		err = formError(e.Refused)
	}
	return host, err
}

// pluginFormPage is the editor for the block of the plugin Name, or for a new
// one. The block goes to system administrators only.
type pluginFormPage struct {
	problem
	Head   projectHead
	List   *listView
	Cancel string // address of the page before
	Title  string
	Action string
	Edit   bool
	Name   string
	Digest string
	Block  string
	Hosts  []string

	// Of a new plugin.
	From, Git, Ref string
	Subdir, User   string   // of the repository and of its access token, which is never sent back
	Pasted         bool     // the block was sent, not the fields
	Shelf          bool     // the server has a plugin folder
	Names          []string // plugins there that the project does not have
}

func (h *Handler) showPluginForm(w http.ResponseWriter, r *http.Request, p store.Project, code int, d pluginFormPage) {
	hd, ok := h.head(w, r, p, "/plugins")
	if !ok {
		return
	}
	if !hd.rights.may(SystemAdmin) { // the right was lost a moment ago
		h.forbidden(w, r)
		return
	}
	d.Head, d.Hosts = hd, h.d.Settings.PluginGitHosts
	set, ok := h.pluginSet(w, r, p)
	if !ok {
		return
	}
	at := -1
	if d.Edit {
		at = set.at(d.Name, "")
	}
	if !d.Edit {
		d.Shelf, d.From, d.User = h.shelf.On(), cmp.Or(d.From, "upload"), cmp.Or(d.User, project.GitUser)
		for _, name := range h.shelf.Names(shelfWait) {
			if set.at(name, "") < 0 && len(d.Names) < maxNames {
				d.Names = append(d.Names, name)
			}
		}
	}
	d.List = pluginList(r, p, h.pluginRows(p, set), at)
	d.List.pick()
	d.Title, d.Action, d.Cancel = lang.T("New plugin", "Új plugin"), "/projects/"+p.ID+"/plugins", d.List.Back()
	if at >= 0 {
		d.Cancel = d.List.at(pluginKey(set.Entries[at].Name, at)...)
	}
	if d.Edit {
		d.Title, d.Action = lang.T("Edit plugin: ", "Plugin szerkesztése: ")+d.Name, d.Action+"/edit"
	}
	h.render(w, r, code, "plugin_form.html", p.Name+": "+strings.ToLower(d.Title), d)
}

// editablePlugins is pluginSet for a page that is about to change the file.
func (h *Handler) editablePlugins(w http.ResponseWriter, r *http.Request, p store.Project) (pluginSet, bool) {
	set, ok := h.pluginSet(w, r, p)
	if ok && !set.Editable {
		h.showPlugins(w, r, p, http.StatusConflict, lang.T("The plugins cannot be changed now.", "A pluginek most nem módosíthatók."))
		return set, false
	}
	return set, ok
}

func (h *Handler) newPluginPage(w http.ResponseWriter, r *http.Request, p store.Project) {
	if set, ok := h.editablePlugins(w, r, p); ok {
		h.showPluginForm(w, r, p, http.StatusOK, pluginFormPage{Digest: set.Digest, Block: newPluginBlock})
	}
}

func (h *Handler) editPluginPage(w http.ResponseWriter, r *http.Request, p store.Project) {
	set, ok := h.editablePlugins(w, r, p)
	if !ok {
		return
	}
	n := set.Find(r.URL.Query().Get("name"))
	if n < 0 {
		h.notFound(w, r)
		return
	}
	var b bytes.Buffer
	if json.Indent(&b, set.Entries[n].Raw, "", "  ") != nil {
		b.Reset()
		b.Write(set.Entries[n].Raw)
	}
	h.showPluginForm(w, r, p, http.StatusOK, pluginFormPage{Edit: true, Name: set.Entries[n].Key, Digest: set.Digest, Block: b.String()})
}

func (h *Handler) createPlugin(w http.ResponseWriter, r *http.Request, p store.Project) {
	if r.PostForm.Has("block") {
		h.savePlugin(w, r, p, false)
	} else {
		h.addPlugin(w, r, p)
	}
}

func (h *Handler) editPlugin(w http.ResponseWriter, r *http.Request, p store.Project) {
	h.savePlugin(w, r, p, true)
}

func (h *Handler) savePlugin(w http.ResponseWriter, r *http.Request, p store.Project, edit bool) {
	set, ok := h.pluginSet(w, r, p)
	if !ok {
		return
	}
	v := r.PostForm
	page := pluginFormPage{Edit: edit, Pasted: true, Digest: v.Get("digest"), Block: strings.ToValidUTF8(v.Get("block"), "\uFFFD")}
	refuse := func(code int, msg string) {
		page.problem = problem{msg}
		h.showPluginForm(w, r, p, code, page)
	}
	if edit {
		page.Name = v.Get("name")
	}
	if set.Digest != page.Digest {
		refuse(http.StatusConflict, msgConflict)
		return
	}
	if !set.Editable {
		h.showPlugins(w, r, p, http.StatusConflict, lang.T("The plugins cannot be changed now.", "A pluginek most nem módosíthatók."))
		return
	}
	old, wasOff := "", false
	if edit {
		n := set.Find(page.Name)
		if n < 0 {
			h.notFound(w, r)
			return
		}
		old, wasOff = set.Entries[n].Ref.Git, !set.Entries[n].Ref.IsEnabled()
	}
	raw, ref, err := project.ParsePluginBlock(v.Get("block"))
	if err == nil {
		err = project.CheckDescription(raw)
	}
	if err == nil {
		err = h.checkBlock(set, page, ref, old)
	}
	if err == nil && !edit {
		err = checkSwitch(raw)
	}
	if err != nil {
		refuse(http.StatusBadRequest, err.Error())
		return
	}
	// Without the key a plugin that is off stays off.
	off := ref.Enabled == nil && (wasOff || !edit)
	if wasOff && !off && ref.IsEnabled() { // as with the button
		leave, ok := h.syncs.enter(p.ID)
		if !ok {
			refuse(http.StatusConflict, msgSyncRunning)
			return
		}
		defer leave()
		stays := func(code int, msg string) {
			if code == http.StatusBadRequest {
				msg += lang.T(" The hub did not save the block. To save it switched off, take this out of it: \"enabled\": true.", " A hub nem mentette a blokkot. Ha kikapcsolva mented, vedd ki belőle ezt: \"enabled\": true.")
			}
			refuse(code, msg)
		}
		if !h.mayEnable(w, r, p, ref, raw, stays) {
			return
		}
	}
	if !h.editFile(set.paths, set.Digest, page.Digest, func(f *configure.File) error {
		if f.SetPlugin(ref.Name, raw) != nil {
			return formError(lang.T("The plugin's block cannot be saved.", "A plugin blokkja nem menthető."))
		}
		if off && f.SetPluginEnabled(ref.Name, false) != nil {
			return formError(lang.T("The plugin's block cannot be saved.", "A plugin blokkja nem menthető."))
		}
		return nil
	}, refuse) {
		return
	}
	if !edit {
		h.dropGitToken(r, p, set.paths, ref.Name) // left by one that was removed on the server
	}
	h.updates.forget(p.ID, ref.Name)
	action, what := "plugin add", "plugin-added"
	if edit {
		action, what = "plugin edit", "saved"
	}
	h.auditPlugin(r, p, action, ref.Name, "", "ok")
	h.refresh(p.ID)
	doneAt(w, r, "/projects/"+p.ID+"/plugins", what, "name", ref.Name)
}

// checkBlock applies the rules to a block that was entered. git is the address
// in the block that it replaces.
func (h *Handler) checkBlock(set pluginSet, page pluginFormPage, ref config.PluginRef, git string) error {
	if page.Edit && ref.Name != page.Name {
		return formError(lang.T("The name of the plugin cannot be changed: ", "A plugin neve nem változtatható: ") + page.Name + lang.T(". For another name, add a new plugin.", ". Más névhez vegyél fel új plugint."))
	}
	if !page.Edit && slices.ContainsFunc(set.Entries, func(e project.PluginEntry) bool { return e.Name == ref.Name || e.Key == ref.Name }) {
		return formError(lang.T("The project already has a plugin with this name.", "Ilyen nevű plugin már van a projektben."))
	}
	if _, err := project.CheckPlugin(set.paths, set.grants, ref); err != nil {
		return err
	}
	rest := slices.Clone(set.Entries)
	if n := set.Find(page.Name); page.Edit && n >= 0 {
		rest = slices.Delete(rest, n, n+1)
	}
	if err := project.CheckSecretUse(ref, rest); err != nil {
		return err
	}
	// An address that stays may be from before the list of hosts. The sync
	// checks it anyway.
	if ref.Git != "" && ref.Git != git {
		_, err := project.PluginGitHost(ref.Git, h.d.Settings.PluginGitHosts)
		return err
	}
	return nil
}

// auditPlugin records what was done to a plugin, never what is in its block.
func (h *Handler) auditPlugin(r *http.Request, p store.Project, action, name, args, result string) {
	h.audit(store.AuditRow{User: userFrom(r.Context()).ID, Project: p.ID, Action: action, Args: fmt.Sprintf("name=%q", name) + args, Result: result})
}

// chosenPlugin finds the block that a form of the list names. It returns nil
// when it answered the request.
func (h *Handler) chosenPlugin(w http.ResponseWriter, r *http.Request, p store.Project) (set pluginSet, e *project.PluginEntry) {
	set, ok := h.pluginSet(w, r, p)
	if !ok {
		return set, nil
	}
	if set.Digest != r.PostForm.Get("digest") {
		h.showPlugins(w, r, p, http.StatusConflict, msgConflict)
		return set, nil
	}
	if !set.Editable {
		h.showPlugins(w, r, p, http.StatusConflict, lang.T("The plugins cannot be changed now.", "A pluginek most nem módosíthatók."))
		return set, nil
	}
	n := set.Find(r.PostForm.Get("name"))
	if n < 0 {
		h.notFound(w, r)
		return set, nil
	}
	return set, &set.Entries[n]
}

func (h *Handler) switchPlugin(w http.ResponseWriter, r *http.Request, p store.Project) {
	v := r.PostForm.Get("value")
	if v != "0" && v != "1" {
		h.errorPage(w, r, http.StatusBadRequest, lang.T("The submitted form is invalid.", "A beküldött űrlap hibás."))
		return
	}
	set, e := h.chosenPlugin(w, r, p)
	if e == nil {
		return
	}
	refuse := func(code int, msg string) { h.showPlugins(w, r, p, code, msg) }
	off := v == "1"
	if !off {
		// A misspelled key could keep the plugin off, or mean something else.
		_, _, err := project.ParsePluginBlock(string(e.Raw))
		if err == nil && e.Refused != "" {
			err = formError(e.Refused)
		}
		if err != nil {
			refuse(http.StatusBadRequest, msgStaysOff+err.Error())
			return
		}
		leave, ok := h.syncs.enter(p.ID)
		if !ok {
			refuse(http.StatusConflict, msgSyncRunning)
			return
		}
		defer leave()
		if !h.mayEnable(w, r, p, e.Ref, nil, refuse) {
			return
		}
	}
	if !h.editFile(set.paths, set.Digest, r.PostForm.Get("digest"), func(f *configure.File) error {
		if f.SetPluginEnabled(e.Key, !off) != nil {
			return formError(lang.T("The plugin cannot be switched.", "A plugin nem kapcsolható."))
		}
		return nil
	}, refuse) {
		return
	}
	action, what := "plugin enable", doneEnabled
	if off {
		action, what = "plugin disable", "plugin-disabled"
	}
	h.auditPlugin(r, p, action, e.Name, "", "ok")
	h.refresh(p.ID)
	doneAt(w, r, "/projects/"+p.ID+"/plugins", what, "name", e.Name)
}

func (h *Handler) deletePlugin(w http.ResponseWriter, r *http.Request, p store.Project) {
	set, e := h.chosenPlugin(w, r, p)
	if e == nil {
		return
	}
	list := "/projects/" + p.ID + "/plugins"
	if r.PostForm.Get("confirm") != "yes" {
		h.confirm(w, r, confirmation{
			Title: lang.T("Remove plugin", "Plugin eltávolítása"),
			Text: []string{lang.T("Remove this plugin: ", "Eltávolítod ezt a plugint: ") + e.Name + lang.T("? Its settings are lost, and its sources and tools go away. If you only want to pause it, switch it off.", "? A beállításai elvesznek, és a forrásai meg a tooljai megszűnnek. Ha csak szüneteltetni akarod, kapcsold ki."),
				lang.T("The plugin's files stay on the server, in the project's plugins folder.", "A plugin fájljai a szerveren, a projekt plugins mappájában maradnak.") + tokenStays(*e) + accessGoes(set, *e)},
			Action: r.URL.Path, Button: lang.T("Remove plugin", "Plugin eltávolítása"), Back: address(list, filterOf(r), "name", e.Name),
			Fields: append(kept(r), field{"digest", r.PostForm.Get("digest")}, field{"name", e.Key}, field{"confirm", "yes"}),
		})
		return
	}
	if !h.editFile(set.paths, set.Digest, r.PostForm.Get("digest"), func(f *configure.File) error {
		if f.RemovePlugin(e.Key) != nil {
			return formError(lang.T("The plugin cannot be removed.", "A plugin nem távolítható el."))
		}
		return nil
	}, func(code int, msg string) { h.showPlugins(w, r, p, code, msg) }) {
		return
	}
	h.auditPlugin(r, p, "plugin delete", e.Name, "", "ok")
	h.dropGitToken(r, p, set.paths, e.Key)
	h.refresh(p.ID)
	doneAt(w, r, list, "plugin-deleted")
}

// tokenStays tells before a plugin is removed what becomes of its token.
func tokenStays(e project.PluginEntry) string {
	if _, ok := e.TokenFile(); !ok {
		return ""
	}
	return lang.T(" Its API token stays on the server too; if it is no longer needed, delete it on the page of the plugin first.", " Az API tokenje is a szerveren marad; ha már nem kell, előbb a plugin oldalán töröld.")
}

// accessGoes tells what becomes of the access token for its repository.
func accessGoes(set pluginSet, e project.PluginEntry) string {
	if t, err := project.GitTokenOf(set.paths, e.Key, ""); err != nil || t.Since.IsZero() {
		return ""
	}
	return lang.T(" The access token for its repository is deleted.", " A repójához tartozó hozzáférési token törlődik.")
}

// errAnswered means that the request has its answer already.
var errAnswered = errors.New("answered")

// syncPlugin installs the plugin from its repository.
func (h *Handler) syncPlugin(w http.ResponseWriter, r *http.Request, p store.Project) {
	h.changeFiles(w, r, p, h.fromGit(p))
}

func (h *Handler) fromGit(p store.Project) filePlan {
	return func(set pluginSet, e *project.PluginEntry) (fileChange, error) {
		host, err := h.syncable(*e)
		c := fileChange{
			action: "plugin sync", path: "/projects/" + p.ID + "/plugins/sync", args: " host=" + host, done: "plugin-synced", late: lang.T("The sync took too long.", "A szinkronizálás túllépte az időkorlátot."),
			source: lang.T("a sync", "a szinkronizálás"), content: lang.T("the contents of the repository", "a repó tartalma"),
			get: func(ctx context.Context, dir string) (pluginmgr.LockEntry, error) {
				repo, token, err := repoOf(set.paths, *e)
				if err != nil {
					return pluginmgr.LockEntry{}, err
				}
				commit, err := h.fetch(ctx, repo, dir)
				if err != nil && ctx.Err() == nil {
					err = formError(h.explainFetch(p, e, token, err, false))
				}
				if err != nil {
					return pluginmgr.LockEntry{}, err
				}
				return pluginmgr.LockEntry{Git: e.Ref.Git, Ref: e.Ref.Ref, Subdir: e.Ref.Subdir, Commit: commit}, nil
			},
			check: func(now project.PluginEntry) error { _, err := h.syncable(now); return err },
		}
		return c, err
	}
}
