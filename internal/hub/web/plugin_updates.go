package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
	"github.com/skromesch/mcplogview-go/internal/pluginmgr"
)

// Whether the repository of a plugin has another commit than the installed one
// is looked up when a system administrator opens the page of the plugin, in the
// background and at most once in updateAge, or when they press Check now. The
// hub asks nobody by itself, and nothing is updated. What it found is in memory
// only and for system administrators only.

const (
	updateAge       = 15 * time.Minute // of a result that needs no new check, also of a failure
	updateWait      = 20 * time.Second // for the host
	maxUpdateChecks = 4                // of the whole hub at the same time
	maxUpdates      = 1000             // results that are remembered
)

var (
	msgUncheckable = lang.T("The hub could not check the repository. The details are in the hub's log.", "A repót nem sikerült ellenőrizni. A részletek a hub naplójában vannak.")
	msgUpdateBusy  = lang.T("The hub is running other checks of repositories. Try again a little later.", "A hubon épp más ellenőrzések futnak. Próbáld újra kicsit később.")
	msgUpdateStart = lang.T("The check could not begin. Try again a little later.", "Az ellenőrzés nem indult el. Próbáld újra kicsit később.")
	msgUpdateLate  = lang.T("The host of the repository did not answer in time.", "A repó hosztja nem válaszolt időben.")
	msgUpdateFiles = lang.T("The hub could not read the files of the plugin in time. Try again a little later.", "A hub nem tudta időben elolvasni a plugin fájljait. Próbáld újra kicsit később.")
	msgUpdateNone  = lang.T("There is nothing to compare: the present files of the plugin are not those that a sync fetched from the repository in its block.", "Nincs mit összehasonlítani: a plugin mostani fájljait nem egy szinkronizálás töltötte le abból a repóból, amelyet a blokkja megad.")
	msgUpdateFixed = lang.T("The plugin is fixed to a commit, so there is no newer version of it.", "A plugin egy commithoz van rögzítve, ezért nincs belőle újabb változat.")
)

type updateKey struct{ project, plugin string }

// updateBasis is what a result is about. When any of it is another one now, the
// result says nothing any more.
type updateBasis struct {
	git, ref, subdir, commit string
	token                    project.GitTokenInfo
}

type updateResult struct {
	Time   time.Time
	Commit string // what the ref stands for now
	Error  string // why that is not known
}

type updateFound struct {
	basis updateBasis
	updateResult
}

// updateRun is one check.
type updateRun struct {
	basis updateBasis
	ctx   context.Context // done when a change made it useless
	stop  context.CancelFunc
	done  chan struct{}
	// Set before done is closed; nil when it was stopped.
	result *updateResult
}

// updates knows the results and the checks that run.
type updates struct {
	mu    sync.Mutex
	known map[updateKey]updateFound
	runs  map[updateKey]*updateRun // one that was stopped stays until it has ended
	busy  int
}

func newUpdates() *updates {
	return &updates{known: map[updateKey]updateFound{}, runs: map[updateKey]*updateRun{}}
}

// find returns the result for the basis, and whether a check for it runs.
func (u *updates) find(k updateKey, b updateBasis) (res updateResult, known, running bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if f, ok := u.known[k]; ok && f.basis == b {
		res, known = f.updateResult, true
	}
	run := u.runs[k]
	return res, known, run != nil && run.basis == b && run.ctx.Err() == nil
}

func (u *updates) has(k updateKey) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	_, ok := u.known[k]
	return ok
}

// begin returns the check of the plugin that runs, or a new one, which the
// caller then has to run once prev, if there is one, has ended. It is nil when
// the hub has too many.
func (u *updates) begin(k updateKey, b updateBasis) (run, prev *updateRun, fresh bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	prev = u.runs[k]
	if prev != nil && prev.basis == b && prev.ctx.Err() == nil {
		return prev, nil, false
	}
	if u.busy >= maxUpdateChecks {
		return nil, nil, false
	}
	if prev != nil {
		prev.stop()
	}
	run = &updateRun{basis: b, done: make(chan struct{})}
	run.ctx, run.stop = context.WithCancel(context.Background())
	u.runs[k] = run
	u.busy++
	return run, prev, true
}

// end keeps the result, unless it is nil or the check was stopped.
func (u *updates) end(k updateKey, run *updateRun, res *updateResult) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if res != nil && run.ctx.Err() == nil {
		if len(u.known) >= maxUpdates {
			clear(u.known)
		}
		run.result = res
		u.known[k] = updateFound{run.basis, *res}
	}
	if u.runs[k] == run {
		delete(u.runs, k)
	}
	u.busy--
	run.stop()
	close(run.done)
}

// forget drops what is known of the plugins of a project, or of one of them,
// and stops their checks. It is called after a change.
func (u *updates) forget(project, plugin string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	mine := func(k updateKey) bool { return k.project == project && (plugin == "" || k.plugin == plugin) }
	for k := range u.known {
		if mine(k) {
			delete(u.known, k)
		}
	}
	for k, run := range u.runs {
		if mine(k) {
			run.stop()
		}
	}
}

// fromElsewhere reports whether the files that a sync installed are from another
// address, ref or folder than the block names now.
func fromElsewhere(e project.PluginEntry, was pluginmgr.LockEntry) bool {
	return was.Commit != "" && e.Ref.Git != "" && (was.Git != e.Ref.Git || was.Ref != e.Ref.Ref || was.Subdir != e.Ref.Subdir)
}

// updateBasisOf is false when the plugin was not installed from the repository in
// its block. Whether its files are still those that were installed is not known
// from that.
func (h *Handler) updateBasisOf(set pluginSet, e project.PluginEntry, was pluginmgr.LockEntry) (b updateBasis, ok bool) {
	if e.Key == "" || e.Ref.Git == "" || was.Commit == "" || fromElsewhere(e, was) {
		return b, false
	}
	if _, err := h.syncable(e); err != nil {
		return b, false
	}
	b = updateBasis{git: e.Ref.Git, ref: e.Ref.Ref, subdir: e.Ref.Subdir, commit: was.Commit}
	b.token, _ = project.GitTokenOf(set.paths, e.Key, e.Ref.Git) // the check tells the error
	return b, true
}

// checkForUpdate asks the repository in the background. It returns the check,
// also when that ran already, or nil when it cannot begin; busy tells that this is
// because of the others.
func (h *Handler) checkForUpdate(p store.Project, set pluginSet, e project.PluginEntry, b updateBasis) (run *updateRun, busy bool) {
	k := updateKey{p.ID, e.Key}
	run, prev, fresh := h.updates.begin(k, b)
	if !fresh {
		return run, run == nil
	}
	latest, wait := h.latest, h.updateWait
	err := h.d.Manager.Go(p.ID, func(life context.Context) {
		var res *updateResult
		defer func() { h.updates.end(k, run, res) }()
		defer func() {
			if v := recover(); v != nil { // remembered, so that the next page does not repeat it
				h.d.Log.Error("panic in a check of the repository of a plugin of the project "+p.ID, fmt.Errorf("%T\n%s", v, project.Stack()))
				res = &updateResult{Time: h.d.Now(), Error: msgUncheckable}
			}
		}()
		if prev != nil {
			<-prev.done
		}
		ctx, cancel := context.WithTimeout(life, wait)
		defer cancel()
		defer context.AfterFunc(run.ctx, cancel)()
		commit, err := h.askRepo(ctx, latest, p, set.paths, e)
		if life.Err() == nil && run.ctx.Err() == nil {
			res = &updateResult{Time: h.d.Now(), Commit: commit}
			if err != nil {
				res.Commit, res.Error = "", err.Error()
			}
		}
	})
	if err != nil {
		h.updates.end(k, run, nil)
		return nil, false
	}
	return run, false
}

// askRepo returns the commit in the repository of the plugin. The error is for
// the page.
func (h *Handler) askRepo(ctx context.Context, latest func(context.Context, pluginmgr.Repo) (string, error), p store.Project, paths project.Paths, e project.PluginEntry) (string, error) {
	repo, token, err := repoOf(paths, e)
	if err != nil {
		h.d.Log.Error("the access token of a plugin of the project "+p.ID+" could not be looked at", project.Detail(err))
		return "", formError(sentence(err))
	}
	commit, err := latest(ctx, repo)
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		h.d.Log.Error("the repository of a plugin of the project "+p.ID+" could not be checked", ctx.Err())
		return "", formError(msgUpdateLate)
	case ctx.Err() != nil:
		return "", ctx.Err()
	case err != nil:
		return "", formError(h.explainFetch(p, &e, token, err, true))
	}
	return commit, nil
}

// repoOf returns the repository of the plugin and how to sign in there.
func repoOf(paths project.Paths, e project.PluginEntry) (repo pluginmgr.Repo, token project.GitTokenInfo, err error) {
	repo = pluginmgr.Repo{URL: e.Ref.Git, Ref: e.Ref.Ref, Subdir: e.Ref.Subdir}
	if token, err = project.GitTokenOf(paths, e.Key, e.Ref.Git); err == nil {
		repo.User, repo.Token, err = project.GitLogin(paths, e.Key, e.Ref.Git)
	}
	return repo, token, err
}

// updateView is what the page of a plugin tells about its repository.
type updateView struct {
	updateResult
	Installed version
	Known     bool
	Running   bool
	Busy      bool // no check could begin, as the hub has too many
	Changed   bool // the files are no longer those of the commit, so nothing is compared
	Unread    bool // whether they are is not known yet
	NoDigest  bool // whether they are cannot be known
	Fixed     bool // the ref is a commit
	Folder    bool // the plugin is only a part of the repository
	Ago       string
}

func (v updateView) Current() bool  { return v.Known && v.Error == "" && v.Commit == v.Installed.Full }
func (v updateView) Another() bool  { return v.Known && v.Error == "" && v.Commit != v.Installed.Full }
func (v updateView) Newer() bool    { return v.Another() && !v.Folder }
func (v updateView) Latest() string { return shortID(v.Commit) }

// updateOf tells about the plugin e. With start it begins a check when the last
// one is too old.
func (h *Handler) updateOf(p store.Project, set pluginSet, e project.PluginEntry, was pluginmgr.LockEntry, live liveCheck, start bool) *updateView {
	b, ok := h.updateBasisOf(set, e, was)
	if !ok {
		return nil
	}
	now := live(e.Key)
	v := &updateView{Installed: versionOf(was), Fixed: pluginmgr.IsCommit(b.ref), Folder: b.subdir != "", Changed: now == liveChanged, Unread: now == liveUnknown, NoDigest: was.SHA256 == ""}
	if v.Changed || v.Unread || v.Fixed {
		return v
	}
	k := updateKey{p.ID, e.Key}
	v.updateResult, v.Known, v.Running = h.updates.find(k, b)
	age := h.d.Now().Sub(v.Time)
	if start && !v.Running && (!v.Known || age < 0 || age >= updateAge) {
		run, busy := h.checkForUpdate(p, set, e, b)
		v.Running, v.Busy = run != nil, busy
	}
	if v.Known {
		v.Ago = ago(age)
	}
	return v
}

// markUpdates notes in the rows which plugins have another commit in their
// repository, as far as that is known already.
func (h *Handler) markUpdates(p store.Project, rows []pluginRow, set pluginSet, installed map[string]pluginmgr.LockEntry, live liveCheck) {
	for i, e := range set.Entries {
		k := updateKey{p.ID, e.Key}
		if e.Key == "" || !h.updates.has(k) {
			continue
		}
		b, ok := h.updateBasisOf(set, e, installed[e.Key])
		if !ok {
			continue
		}
		if res, known, _ := h.updates.find(k, b); !known || res.Error != "" || res.Commit == b.commit {
			continue
		}
		switch now := live(e.Key); {
		case now == liveUnknown:
			rows[i].Unknown = true
		case now == liveChanged:
		case b.subdir != "":
			rows[i].News = lang.T(", the repository has a newer commit", ", a repóban újabb commit van")
		default:
			rows[i].News = lang.T(", newer version", ", újabb változat")
		}
	}
}

func ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return lang.T("just now", "épp most")
	case d < time.Hour:
		return lang.Count(int(d/time.Minute), "minute ago", "minutes ago", "perce")
	case d < 48*time.Hour:
		return lang.Count(int(d/time.Hour), "hour ago", "hours ago", "órája")
	}
	return lang.Count(int(d/(24*time.Hour)), "day ago", "days ago", "napja")
}

// updateCheck is the button Check now. It waits for the answer of the host.
func (h *Handler) updateCheck(w http.ResponseWriter, r *http.Request, p store.Project) {
	set, e := h.chosenPlugin(w, r, p)
	if e == nil {
		return
	}
	refuse := func(code int, msg string) { h.showPlugins(w, r, p, code, msg) }
	host, err := h.syncable(*e)
	if err != nil {
		refuse(http.StatusBadRequest, err.Error())
		return
	}
	installed, err := project.InstalledPlugins(set.paths)
	if err != nil { // the page logs it
		refuse(http.StatusInternalServerError, "")
		return
	}
	b, ok := h.updateBasisOf(set, *e, installed[e.Key])
	now := liveSame
	if ok {
		now = h.liveFiles(set.paths, installed)(e.Key)
	}
	if !ok || now == liveChanged {
		refuse(http.StatusBadRequest, msgUpdateNone)
		return
	}
	if now == liveUnknown {
		refuse(http.StatusConflict, msgUpdateFiles)
		return
	}
	if pluginmgr.IsCommit(b.ref) {
		refuse(http.StatusBadRequest, msgUpdateFixed)
		return
	}
	run, busy := h.checkForUpdate(p, set, *e, b)
	if run == nil {
		msg := msgUpdateBusy
		if !busy { // the project goes, or the hub stops
			msg = msgUpdateStart
		}
		refuse(http.StatusConflict, msg)
		return
	}
	result, what := "error", "plugin-update-checked"
	select {
	case <-run.done:
		switch {
		case run.result == nil:
			result, what = "stopped", doneUpdateStopped
		case run.result.Error == "":
			result = "ok"
		}
	case <-r.Context().Done(): // nobody waits any more; the check goes on
		result = "unknown"
	}
	h.auditPlugin(r, p, "plugin update check", e.Name, " host="+host, result)
	doneAt(w, r, "/projects/"+p.ID+"/plugins", what, "name", e.Name)
}
