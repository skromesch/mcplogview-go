package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/configure"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

// A new plugin is switched off until somebody has set it up, tried it and
// switched it on. Its page leads through these steps and has its log.

const (
	maxNames = 20 // plugins of the server's folder that the form names
)

var (
	msgStaysOff  = lang.T("This plugin cannot be switched on like this. ", "Ez a plugin így nem kapcsolható be. ")
	msgAddedOnly = lang.T("You added the plugin switched off, but its files are not in place. ", "A plugint kikapcsolva felvetted, de a fájljai nem kerültek a helyükre. ")
	msgNoGit     = lang.T("Enter the address of the git repository.", "Add meg a git repó címét.")
	msgTryLate   = lang.T("The trial took too long.", "A kipróbálás túllépte az időkorlátot.")
)

// addPlugin adds the plugin of the form with a block that has little more than
// its name, and installs its files if the form tells where they are.
func (h *Handler) addPlugin(w http.ResponseWriter, r *http.Request, p store.Project) {
	set, ok := h.pluginSet(w, r, p)
	if !ok {
		return
	}
	v := r.PostForm
	text := func(key string) string { return strings.TrimSpace(strings.ToValidUTF8(v.Get(key), "\uFFFD")) }
	page := pluginFormPage{Digest: v.Get("digest"), Block: newPluginBlock, Name: text("name"), From: v.Get("from"), Git: text("git"), Ref: text("ref"), Subdir: strings.TrimSuffix(text("subdir"), "/"), User: text("git-user")}
	withToken := page.From == "git" && strings.TrimSpace(v.Get("git-token")) != ""
	refuse := func(code int, msg string) {
		if _, err := zipOfForm(r); page.From == "upload" && err == nil {
			msg += lang.T(" The zip has to be chosen again.", " A zipet újra ki kell választani.")
		}
		if withToken {
			msg += lang.T(" The access token has to be entered again.", " A hozzáférési tokent újra meg kell adni.")
		}
		page.problem = problem{msg}
		h.showPluginForm(w, r, p, code, page)
	}
	leave, ok := h.syncs.enter(p.ID)
	if !ok {
		refuse(http.StatusConflict, msgSyncRunning)
		return
	}
	defer leave()
	if set.Digest != page.Digest {
		refuse(http.StatusConflict, msgConflict)
		return
	}
	if !set.Editable {
		h.showPlugins(w, r, p, http.StatusConflict, lang.T("The plugins cannot be changed now.", "A pluginek most nem módosíthatók."))
		return
	}
	off := false
	ref := config.PluginRef{Name: page.Name, Enabled: &off}
	if page.From == "git" {
		ref.Git, ref.Ref, ref.Subdir = page.Git, page.Ref, page.Subdir
	}
	var plan filePlan
	var err error
	if page.From == "git" && page.Git == "" {
		err = formError(msgNoGit)
	}
	if err == nil {
		err = h.checkBlock(set, page, ref, "")
	}
	if err == nil && withToken {
		if err = project.CheckGitToken(gitUserOf(r), v.Get("git-token")); err != nil {
			err = formError(sentence(err))
		}
	}
	if err == nil {
		plan, err = h.planOf(r, p, page)
	}
	if err != nil {
		refuse(http.StatusBadRequest, err.Error())
		return
	}
	raw, err := configure.Encode(ref)
	if err != nil {
		h.internal(w, r, "the block of a plugin could not be made", err)
		return
	}
	if !h.editFile(set.paths, set.Digest, page.Digest, func(f *configure.File) error {
		if f.SetPlugin(ref.Name, raw) != nil {
			return formError(lang.T("The plugin's block cannot be saved.", "A plugin blokkja nem menthető."))
		}
		return nil
	}, refuse) {
		return
	}
	h.auditPlugin(r, p, "plugin add", ref.Name, "", "ok")
	h.dropGitToken(r, p, set.paths, ref.Name) // left by one that was removed on the server
	if withToken {
		err = h.saveGitToken(r, p, set, ref.Name, ref.Git)
	}
	h.refresh(p.ID)
	if plan == nil {
		doneAt(w, r, "/projects/"+p.ID+"/plugins", "plugin-added", "name", ref.Name)
		return
	}
	v.Set("name", ref.Name) // which the page for an error shows
	if set, ok = h.pluginSet(w, r, p); !ok {
		return
	}
	n := set.Find(ref.Name)
	if n < 0 {
		h.showPlugins(w, r, p, http.StatusConflict, msgAddedOnly+msgConflict+".")
		return
	}
	if err != nil {
		h.d.Log.Error("the access token of a plugin of the project "+p.ID+" could not be saved", project.Detail(err))
		h.showPlugins(w, r, p, http.StatusInternalServerError, msgAddedOnly+sentence(err))
		return
	}
	h.putFiles(w, r, p, set, &set.Entries[n], plan, msgAddedOnly)
}

// planOf returns how the files of a new plugin get to their place, nil for later.
// What can be said without the block is checked here, before the plugin is added.
func (h *Handler) planOf(r *http.Request, p store.Project, page pluginFormPage) (filePlan, error) {
	switch page.From {
	case "later":
		return nil, nil
	case "upload":
		head, err := zipOfForm(r)
		if err != nil {
			return nil, err
		}
		f, err := head.Open()
		if err != nil {
			return nil, formError(sentence(project.ExplainPluginFiles(err)))
		}
		defer f.Close()
		ctx, cancel := context.WithTimeout(r.Context(), h.syncWait)
		defer cancel()
		if err := project.CheckPluginZip(ctx, f, head.Size); err != nil {
			return nil, formError(sentence(err))
		}
		return h.fromUpload(r), nil
	case "folder":
		if !h.shelf.On() {
			return nil, formError(lang.T("The server has no plugin folder (HUB_PLUGIN_DIR).", "A szervernek nincs pluginmappája (HUB_PLUGIN_DIR)."))
		}
		on := h.shelf.Look([]string{page.Name}, shelfWait)[page.Name]
		if on.Error != "" {
			return nil, formError(sentence(errors.New(on.Error)))
		}
		if !on.There && !on.Pending {
			return nil, formError(lang.T("The server's plugin folder has no plugin with this name: ", "A szerver pluginmappájában nincs ilyen nevű plugin: ") + page.Name + ".")
		}
		return h.fromFolder(p), nil
	case "git":
		return h.fromGit(p), nil
	}
	return nil, formError(lang.T("Choose where the plugin's files come from.", "Válaszd ki, honnan jönnek a plugin fájljai."))
}

// checkSwitch refuses the switch of a source in the block of a plugin, which would
// have no effect there.
func checkSwitch(raw json.RawMessage) error {
	var keys map[string]json.RawMessage
	if json.Unmarshal(raw, &keys) == nil && keys["disabled"] != nil {
		return formError(lang.T("The plugin's block has no key “disabled”. \"enabled\": false switches it off; if it is missing, a new plugin is added switched off.", "A plugin blokkjában nincs „disabled” kulcs. Az „enabled”: false kapcsolja ki; ha nincs megadva, az új plugin kikapcsolva kerül be."))
	}
	return nil
}

// try runs the installed files on trial. When it could not, it answers through
// refuse, and ok is false. The caller holds the project's place in h.syncs.
func (h *Handler) try(w http.ResponseWriter, r *http.Request, p store.Project, name string, raw json.RawMessage, refuse func(int, string)) (res project.TrialResult, ok bool) {
	ctx, cancel := context.WithTimeout(r.Context(), h.syncWait)
	defer cancel()
	res, err := h.d.Manager.TryInstalled(ctx, p.ID, name, raw)
	if !h.stillMay(w, r, p, SystemAdmin) {
		return res, false
	}
	switch {
	case err == nil:
		return res, true
	case errors.Is(err, project.ErrConflict):
		refuse(http.StatusConflict, msgConflict)
	case ctx.Err() != nil:
		refuse(http.StatusBadRequest, msgTryLate)
	default:
		h.d.Log.Error("a plugin of the project "+p.ID+" could not be tried", project.Detail(err))
		refuse(http.StatusInternalServerError, sentence(err))
	}
	return res, false
}

// mayEnable tries a plugin before it is switched on with the block ref. raw is its
// text, nil for the one in the config file.
func (h *Handler) mayEnable(w http.ResponseWriter, r *http.Request, p store.Project, ref config.PluginRef, raw json.RawMessage, refuse func(int, string)) bool {
	name := ref.Name
	if why := h.lacks(p, name, ref); why != "" {
		refuse(http.StatusBadRequest, msgStaysOff+why)
		return false
	}
	res, ok := h.try(w, r, p, name, raw, refuse)
	if !ok {
		return false
	}
	if res.Error != "" {
		h.auditPlugin(r, p, "plugin enable", name, "", "error")
		refuse(http.StatusBadRequest, msgStaysOff+lang.T("The error of the trial: ", "A kipróbálás hibája: ")+ended(res.Error))
		return false
	}
	return true
}

// ended adds the full stop that another sentence needs before it. The text may
// begin with the name of a file, so that is left alone.
func ended(s string) string {
	return lang.Each(s, func(s string) string {
		if strings.HasSuffix(s, ".") {
			return s
		}
		return s + "."
	})
}

func (h *Handler) tryPlugin(w http.ResponseWriter, r *http.Request, p store.Project) {
	refuse := func(code int, msg string) { h.showPlugins(w, r, p, code, msg) }
	leave, ok := h.syncs.enter(p.ID)
	if !ok {
		refuse(http.StatusConflict, msgSyncRunning)
		return
	}
	defer leave()
	_, e := h.chosenPlugin(w, r, p)
	if e == nil {
		return
	}
	if e.Refused != "" {
		refuse(http.StatusBadRequest, lang.T("This plugin cannot be tried like this. ", "Ez a plugin így nem próbálható ki. ")+e.Refused)
		return
	}
	if !e.Ref.IsEnabled() { // one that runs is not held up by its file
		if why := h.lacks(p, e.Key, e.Ref); why != "" {
			refuse(http.StatusBadRequest, lang.T("This plugin cannot be tried like this. ", "Ez a plugin így nem próbálható ki. ")+why)
			return
		}
	}
	res, ok := h.try(w, r, p, e.Key, nil, refuse)
	if !ok {
		return
	}
	result, what := "ok", "plugin-tried"
	if res.Error != "" {
		result, what = "error", doneTryFailed
	}
	h.auditPlugin(r, p, "plugin try", e.Name, "", result)
	doneAt(w, r, "/projects/"+p.ID+"/plugins", what, "name", e.Name)
}

// step is how far one step of setting up a plugin is.
type step struct{ Class, State string }

// pluginSteps are those of a plugin that is switched off. Next is the one to do:
// "files", "settings", "token" or "on".
type pluginSteps struct {
	Files, Settings, Trial step
	Next                   string
	// What stands beside the switch. With Blocked it cannot be pressed.
	Blocked bool
	Note    switchNote
	// The steps that are not folded.
	OpenFiles, OpenSettings, OpenTrial bool
}

// switchNote is a sentence with a link to the part of the page that it is about.
type switchNote struct{ Class, Text, Link, To string }

// stepsOf tells what is left to do for the plugin e. refused is true when the page
// answers a form with settings that were not saved.
func stepsOf(row *pluginRow, e project.PluginEntry, refused bool) *pluginSteps {
	const files, settings, trial = "#step-files", "#step-settings", "#step-try"
	toSettings, toTrial := lang.T("Go to Settings", "Ugrás a beállításokhoz"), lang.T("Go to the trial", "Ugrás a kipróbáláshoz")
	s := &pluginSteps{Files: step{"ok", lang.T("done", "kész")}, Settings: step{"ok", lang.T("set", "megadva")}, Trial: step{"off", lang.T("not yet", "még nem volt")}, Next: "on"}
	s.Note = switchNote{"muted", lang.T("The hub tries the plugin before it switches it on.", "A hub bekapcsolás előtt kipróbálja a plugint."), "", ""}
	asked := row.Settings
	if t := row.Log; t != nil && t.Trial != nil {
		switch {
		case t.Stale:
			s.Trial = step{"warn", lang.T("something has changed since", "azóta változott valami")}
		case t.Trial.Error != "":
			s.Trial, s.Next = step{"bad", lang.T("failed", "nem sikerült")}, "settings"
			s.Note = switchNote{"bad", lang.T("The last trial failed: ", "Az utolsó kipróbálás nem sikerült: ") + ended(lang.Each(t.Trial.Error, func(s string) string { return beginning(s, 200) })), toTrial, trial}
		default:
			s.Trial = step{"ok", lang.T("succeeded", "sikerült")}
			s.Note = switchNote{"muted", lang.T("The last trial succeeded.", "Az utolsó kipróbálás sikerült."), toTrial, trial}
		}
	}
	block := func(text string) {
		s.Next, s.Blocked, s.Note = "settings", true, switchNote{"warn", ended(text), toSettings, settings}
	}
	switch {
	case e.Refused != "":
		s.Settings = step{"bad", lang.T("the block is invalid", "hibás a blokk")}
		block(lang.T("The block is invalid", "A blokk hibás"))
	case asked != nil && asked.Missing != "":
		s.Settings = step{"warn", asked.Missing}
		block(asked.Missing)
	case asked != nil && asked.Unfit != "":
		s.Settings = step{"warn", asked.Unfit} // the trial tells whether it matters
	case row.Token != nil && row.Token.Error == "" && row.Token.Since.IsZero():
		s.Settings, s.Next = step{"warn", lang.T("the token is missing", "hiányzik a token")}, "settings"
		if s.Trial.Class != "bad" { // it loads without the token
			s.Next = "token"
			s.Note = switchNote{"warn", lang.T("The API token is missing; without it the plugin cannot reach the API.", "Hiányzik az API tokenje, enélkül a plugin nem éri el az API-t."), lang.T("Go to the token", "Ugrás a tokenhez"), "#token-title"}
		}
	case asked != nil && asked.SSH != nil && asked.SSH.OfExample:
		s.Settings = step{"warn", lang.T("the network is the example's: is it really yours?", "a hálózat a példáé: biztosan a tiéd?")} // it can be
	case len(e.Ref.Allow) == 0 && len(e.Ref.Opts) == 0:
		s.Settings = step{"off", lang.T("nothing is set", "nincs megadva semmi")}
	}
	if refused { // switching it on would drop what was entered
		text := lang.T("What you entered is not saved yet.", "Amit beírtál, még nincs elmentve.")
		if s.Blocked {
			text += " " + s.Note.Text
		}
		s.Next, s.Note = "settings", switchNote{"warn", text, toSettings, settings}
	}
	switch {
	case row.Files == nil:
		s.Files = step{"off", lang.T("unknown", "nem ismert")}
	case !row.Files.Any:
		s.Files, s.Next, s.Blocked = step{"warn", lang.T("missing", "hiányoznak")}, "files", true
		s.Note = switchNote{"warn", lang.T("The plugin has no files on the server yet.", "Még nincsenek fájljai a szerveren."), lang.T("Go to Files", "Ugrás a fájlokhoz"), files}
	}
	s.OpenFiles = s.Files.Class != "ok"
	s.OpenSettings = refused || s.Settings.Class == "warn" || s.Settings.Class == "bad" || s.Next == "settings" || s.Settings.Class == "off" && s.Next == "on" && s.Trial.Class != "ok"
	s.OpenTrial = s.Next == "on" || s.Trial.Class != "off"
	return s
}

// nextView is what comes after a trial or after the switch.
type nextView struct {
	Off, SSH, Far bool
	Logs          bool // it has a source; else it has a tool
}

// NextSteps is nil when there is nothing to use.
func (row *pluginRow) NextSteps() *nextView {
	if row.Log == nil || row.Log.Trial == nil || row.Log.Trial.Error != "" || row.Log.Trial.NSources+row.Log.Trial.NTools == 0 {
		return nil
	}
	return &nextView{Off: row.Off, SSH: row.SSH != "", Far: row.Log.Far, Logs: row.Log.Trial.NSources > 0}
}

// pluginLogView is the log of a plugin and its last trial, for system
// administrators only.
type pluginLogView struct {
	project.PluginLog
	Stale  bool // something changed since the trial
	Far    bool // the plugin may reach servers or an API, which a trial does not test
	Said   []project.LogLine
	Errors bool // only these are shown
	All    int  // lines without the filter
	N      int  // place of the plugin, as in its address
	Now    string
}

func (h *Handler) addLog(row *pluginRow, r *http.Request, p store.Project, set pluginSet, at int) {
	e := set.Entries[at]
	if e.Key == "" {
		return
	}
	l := &pluginLogView{PluginLog: h.d.Manager.PluginLog(p.ID, e.Key), Errors: values(r).Get("level") == "error", Far: e.Ref.Allows(config.CapSSH) || e.Ref.Allows(config.CapHTTP), N: at, Now: strconv.FormatInt(h.d.Now().UnixNano(), 36)}
	l.All = len(l.Lines)
	if l.Trial != nil {
		ctx, cancel := context.WithTimeout(r.Context(), shelfWait)
		defer cancel()
		now := project.SeenByTrial(ctx, set.paths, e.Key, e.Raw)
		l.Stale = now != "" && now != l.Trial.Seen
		for _, line := range l.Lines {
			if line.Trial == l.Trial.Run && line.What == "" {
				l.Said = append(l.Said, line)
			}
		}
		if len(l.Said) > maxSaid {
			l.Said = l.Said[:maxSaid]
		}
		slices.Reverse(l.Said) // the oldest first, as the plugin wrote them
	}
	if l.Errors {
		l.Lines = slices.DeleteFunc(l.Lines, func(line project.LogLine) bool { return !line.Failed })
	}
	row.Log = l
}

// maxSaid is how many lines of a trial stand beside its result.
const maxSaid = 50
