package project

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
	"github.com/skromesch/mcplogview-go/internal/plugin"
	"github.com/skromesch/mcplogview-go/internal/serverlog"
)

const (
	pollInterval = 2 * time.Second
	// stopWait bounds how long an operation waits for a stopped server, and
	// closeWait how long Close waits for everything.
	stopWait  = 10 * time.Second
	closeWait = 15 * time.Second
)

var (
	errClosed    = errors.New(lang.T("the server is stopping", "a szerver leáll"))
	errProjectID = errors.New(lang.T("the project ID can have 1-63 characters: lower-case letters without accents, digits and hyphens, and cannot start with a hyphen", "a projekt azonosítója 1-63 karakter lehet: ékezet nélküli kisbetű, számjegy és kötőjel, és nem kezdődhet kötőjellel"))
	errLinked    = errors.New(lang.T("there is something other than a folder in place of the project folder, so it cannot be used", "a projekt mappája helyén nem mappa van, ezért nem használható"))
)

func storeError(err error) error {
	return &loadError{lang.T("the database is not available", "az adatbázis nem érhető el"), err}
}

// Status tells how a project is doing.
type Status struct {
	OK      bool    // the current config file is in effect
	Error   string  // why not; without server paths
	Issues  []Issue // parts of the config that are not in effect
	Sources int     // configured sources being served
	Plugins int     // loaded plugins
	Givers  int     // loaded plugins that give log sources
}

// register is the part of the store the manager needs.
type register interface {
	Projects() ([]store.Project, error)
	Project(id string) (store.Project, error)
	Grants(projectID string) (store.Grants, error)
	CreateProject(p store.Project) error
	DeleteProject(id string) error
}

// Manager runs one MCP server per project of the store.
//
// Locks, in the order they are taken: entry.work, held through everything that
// changes one project, however long it takes; hookMu; mu, held for moments
// only, so that Server and Status never wait for a project. A project's stop
// does not need entry.work: cancelling entry.ctx also ends the work of
// whoever holds it.
type Manager struct {
	dataDir string
	st      register
	log     serverlog.Logger
	logs    *pluginLogs
	poll    time.Duration

	ctx    context.Context // done after Close
	cancel context.CancelFunc
	wg     sync.WaitGroup // operations and stopping servers; added to under mu or by a counted one

	hookMu sync.Mutex // held from calling the hooks until the server is visible
	hooks  []func(projectID string, s *mcp.Server)

	mu      sync.Mutex
	closed  bool
	entries map[string]*entry
}

// entry is a project the manager works on or serves.
type entry struct {
	id string

	work    sync.Mutex
	good    []byte // last config file that could be parsed; nil: none yet
	missed  bool   // the previous poll did not find the config file
	pollErr bool   // the previous poll failed

	// Guarded by Manager.mu.
	refs     int
	ctx      context.Context // done when the project must stop
	cancel   context.CancelFunc
	halts    int        // see halt
	live     *serving   // nil: not served
	stopping []*serving // detached and not closed yet
	holds    int        // changes waiting to replace the grants in use; see hold
	watched  bool       // a watch is under way
	// grants are the ones the latest sync read, also when it is not done yet.
	grants *store.Grants
	status *Status // nil: nothing known
}

// NewManager returns a manager that serves nothing until Run or Refresh.
func NewManager(dataDir string, st *store.Store, log serverlog.Logger) *Manager {
	if abs, err := filepath.Abs(dataDir); err == nil {
		dataDir = abs
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{
		dataDir: dataDir, st: st, log: log, logs: newPluginLogs(), poll: pollInterval,
		ctx: ctx, cancel: cancel, entries: map[string]*entry{},
	}
}

// paths needs a checked id.
func (m *Manager) paths(id string) Paths {
	return Paths{Root: filepath.Join(m.dataDir, "projects", id)}
}

// Run keeps the servers in step with the store and the config files until ctx
// is done or the manager is closed. The servers stay up until Close.
func (m *Manager) Run(ctx context.Context) {
	t := time.NewTicker(m.poll)
	defer t.Stop()
	failed := false
	for ctx.Err() == nil && m.ctx.Err() == nil {
		projects, err := m.st.Projects()
		if err == nil {
			m.syncAll(projects)
		} else if !failed {
			m.log.Error("reading the projects failed, keeping what is served", err)
		}
		failed = err != nil
		select {
		case <-ctx.Done():
		case <-m.ctx.Done():
		case <-t.C:
		}
	}
}

// syncAll starts a sync of every listed and every known project that is not
// being worked on. The list only names candidates: each sync asks the store
// again, so a list that is out of date by now does no harm.
func (m *Manager) syncAll(projects []store.Project) {
	ids := map[string]bool{}
	for _, p := range projects {
		if store.ValidID(p.ID) {
			ids[p.ID] = true
		}
	}
	m.mu.Lock()
	for id := range m.entries {
		ids[id] = true
	}
	m.mu.Unlock()
	for id := range ids {
		e, end, err := m.begin(id)
		if err != nil {
			return
		}
		if !e.work.TryLock() {
			go func() {
				defer end()
				m.watch(e)
			}()
			continue
		}
		go func() {
			defer end()
			defer e.work.Unlock()
			err := m.sync(e, byPoll) // never replaces a server
			failed := err != nil && !errors.Is(err, store.ErrNotFound) && m.ctx.Err() == nil
			if failed && !e.pollErr {
				m.logger(id).Error("reading the grants failed, keeping what is served", errors.Unwrap(err))
			}
			e.pollErr = failed
		}()
	}
}

// watch is the poll of a project that someone works on, which may take long.
// If its grants were narrowed or it was deleted since they were read, it is
// closed now and brought up to date as soon as possible.
func (m *Manager) watch(e *entry) {
	m.mu.Lock()
	used := e.grants
	if used == nil || e.watched {
		m.mu.Unlock()
		return
	}
	e.watched = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		e.watched = false
	}()

	g, err := m.st.Grants(e.id)
	gone := errors.Is(err, store.ErrNotFound)
	if !gone && (err != nil || !fewer(*used, g)) {
		return
	}
	m.mu.Lock()
	if e.grants != used { // read again meanwhile
		m.mu.Unlock()
		return
	}
	if gone {
		m.halt(e)
	} else {
		e.hold()
	}
	m.mu.Unlock()
	e.work.Lock()
	if gone {
		m.drain(e)
		m.unhalt(e)
	}
	// Not byPoll: when the store fails now, the old grants must not return.
	_ = m.finish(e, byRefresh, !gone)
}

// fewer reports whether something granted in old is missing from now.
func fewer(old, now store.Grants) bool {
	missing := func(a, b []string) bool {
		return slices.ContainsFunc(a, func(v string) bool { return !slices.Contains(b, v) })
	}
	return missing(old.Roots, now.Roots) || missing(old.Containers, now.Containers)
}

// begin returns the project's entry and keeps it, and Close, waiting until
// end is called.
func (m *Manager) begin(id string) (e *entry, end func(), err error) {
	if !store.ValidID(id) {
		return nil, nil, store.ErrNotFound
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, nil, errClosed
	}
	e = m.entries[id]
	if e == nil {
		e = &entry{id: id}
		e.ctx, e.cancel = context.WithCancel(m.ctx)
		m.entries[id] = e
	}
	e.refs++
	m.wg.Add(1)
	return e, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if e.refs--; e.refs == 0 && e.live == nil && e.status == nil && len(e.stopping) == 0 {
			e.cancel()
			delete(m.entries, id)
		}
		m.wg.Done()
	}, nil
}

// Go runs f in the background for a project of the store. ctx ends when the
// project is deleted or the manager closes; Close waits for f. A panic of f is
// logged and ends only f.
func (m *Manager) Go(id string, f func(ctx context.Context)) error {
	e, end, err := m.begin(id)
	if err != nil {
		return err
	}
	m.mu.Lock()
	ctx := e.ctx
	m.mu.Unlock()
	// After that, so that a removal is either seen here or ends ctx.
	if _, err := m.st.Project(id); err != nil {
		end()
		if errors.Is(err, store.ErrNotFound) {
			return store.ErrNotFound
		}
		return storeError(err)
	}
	go func() {
		defer end()
		defer func() {
			if v := recover(); v != nil {
				// The value may quote anything, so only its type is logged.
				m.log.Error("panic in the background for the project "+id, fmt.Errorf("%T\n%s", v, Stack()))
			}
		}()
		f(ctx)
	}()
	return nil
}

// Stack is the stack trace of a panic without the lines that print its value.
func Stack() string {
	var out []string
	for l := range strings.SplitSeq(string(debug.Stack()), "\n") {
		if !strings.HasPrefix(l, "panic(") {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

func (m *Manager) logger(id string) projectLogger { return projectLogger{id, m.log} }

// Refresh applies the project's config file and grants now. The error is
// store.ErrNotFound for a project that is not in the store. When the grants
// cannot be read, sources that need one are withdrawn and the error is
// returned. A problem with the config file is no error; see Status.
func (m *Manager) Refresh(id string) error { return m.change(id, byRefresh) }

// Rebuild is Refresh with a new server, so that changed plugin files run. The
// calls of the old server end.
func (m *Manager) Rebuild(id string) error { return m.change(id, byRebuild) }

func (m *Manager) change(id string, why reason) error {
	e, end, err := m.begin(id)
	if err != nil {
		return err
	}
	defer end()
	held := !e.work.TryLock()
	if held {
		// Whoever works on the project may take long and has read the grants
		// before this call. Read nothing with them any more.
		m.mu.Lock()
		e.hold()
		m.mu.Unlock()
		e.work.Lock()
	}
	return m.finish(e, why, held)
}

// finish syncs, ends the caller's hold and unlocks e.work. A replaced server
// is closed after that, so that the next change need not wait for it.
func (m *Manager) finish(e *entry, why reason, held bool) error {
	m.mu.Lock()
	old := e.live
	m.mu.Unlock()
	err := m.sync(e, why)
	m.mu.Lock()
	now := e.live
	if held {
		e.release()
	}
	m.mu.Unlock()
	e.work.Unlock()
	if old != nil && old != now {
		m.stop(e, old)
	}
	return err
}

// hold keeps the project's servers, also ones published later, from answering
// tool calls until release. The caller holds Manager.mu, and releases after a
// sync that read the grants after this.
func (e *entry) hold() {
	e.holds++
	e.pauseHeld()
}

func (e *entry) release() {
	if e.holds--; e.holds == 0 && e.live != nil && e.live.held {
		e.live.held = false
		e.live.gate.resume()
	}
}

func (e *entry) pauseHeld() {
	if e.holds > 0 && e.live != nil && !e.live.held {
		e.live.held = true
		e.live.gate.pause()
	}
}

type reason int

const (
	byPoll reason = iota
	byRefresh
	byRebuild
)

// sync brings one project up to date. The caller holds e.work and, unless it
// is a poll or there was no server, closes the one that was replaced.
func (m *Manager) sync(e *entry, why reason) error {
	m.mu.Lock()
	ctx, live := e.ctx, e.live
	m.mu.Unlock()
	if ctx.Err() != nil {
		return m.gone()
	}

	g, storeErr := m.st.Grants(e.id)
	if errors.Is(storeErr, store.ErrNotFound) {
		m.mu.Lock()
		e.detach()
		m.mu.Unlock()
		e.good = nil
		m.drain(e)
		m.logs.drop(e.id)
		return store.ErrNotFound
	}
	if storeErr != nil {
		storeErr = storeError(storeErr)
		if why == byPoll || live == nil {
			return storeErr
		}
		// A revoked grant may be the reason for the call.
		g = store.Grants{}
	}

	m.mu.Lock()
	if ctx.Err() != nil {
		m.mu.Unlock()
		return m.gone()
	}
	e.grants = &g
	m.mu.Unlock()

	cfg, issues, usable, cfgErr := m.load(e, g, why)
	st := Status{Issues: append([]Issue{}, issues...)}
	// Before the plugins load, as they may log. A block that is refused stays the
	// plugin's block.
	names := map[string]bool{}
	for _, r := range cfg.Plugins {
		names[r.Name] = true
	}
	for _, i := range issues {
		if i.Kind == "plugin" && i.ID != "" {
			names[i.ID] = true
		}
	}
	// The rest need not know of those that are off, so that setting one up does
	// not restart the others.
	cfg.Plugins = slices.DeleteFunc(cfg.Plugins, func(r config.PluginRef) bool { return !r.IsEnabled() })
	plog := m.logs.open(e.id, m.paths(e.id), names)
	switch {
	case storeErr != nil:
		st.Error = lang.T("The permissions cannot be read from the database, so the sources that need one are not available.", "Az engedélyek nem olvashatók az adatbázisból, ezért az engedélyhez kötött források nem érhetők el.")
	case cfgErr != nil:
		st.Error = cfgErr.Error()
	default:
		st.OK = true
	}

	switch {
	case live == nil && !usable:
	case live == nil || why == byRebuild && storeErr == nil:
		if live != nil && narrowed(live.rt.Config(), cfg) {
			live.gate.pause() // for good: it is replaced
		}
		restorePlugins(m.paths(e.id), m.logger(e.id).Error)
		s := newServing(ctx, cfg, m.logger(e.id), plog.observer(0, live != nil))
		if !m.publish(ctx, e, s) {
			m.stop(e, s)
			return m.gone()
		}
		live = s
	default:
		live.apply(cfg)
	}

	if live != nil {
		st.Sources = len(cfg.EnabledSources())
		givers := map[string]bool{}
		for _, r := range live.rt.Plugins().Roots() {
			givers[r.Plugin] = true
		}
		st.Givers = len(givers)
		for _, p := range live.rt.Plugins().Status() {
			if p.OK {
				st.Plugins++
			} else {
				_, msg := loadFailure(p.Err)
				st.Issues = append(st.Issues, Issue{"plugin", showID(p.Name), msg})
			}
		}
	}
	m.mu.Lock()
	if ctx.Err() != nil {
		m.mu.Unlock()
		return m.gone()
	}
	old := e.status
	e.status = &st
	m.mu.Unlock()
	if old == nil || why == byRebuild || old.Error != st.Error || len(old.Issues) != len(st.Issues) || old.Sources != st.Sources || old.Plugins != st.Plugins {
		m.logger(e.id).Info(fmt.Sprintf("serving=%t sources=%d plugins=%d issues=%d", live != nil, st.Sources, st.Plugins, len(st.Issues)))
		if cfgErr != nil {
			m.logger(e.id).Error("the config file is not in effect", cfgErr)
		}
	}
	return storeErr
}

// load returns the config to serve, checked with g: the file's or, when that
// is unusable, the last good one's. Without either usable is false. The error
// is about the file.
func (m *Manager) load(e *entry, g store.Grants, why reason) (cfg config.Config, issues []Issue, usable bool, err error) {
	p := m.paths(e.id)
	if err := checkFolder(p.Root); err != nil {
		// The last good config would lead through the link, too.
		cfg, _, _ := check(p, store.Grants{}, []byte("{}"))
		return cfg, nil, false, err
	}
	raw, exists, err := readConfig(p)
	// The file can be missing for a moment while an editor saves it.
	missed := !exists && err == nil && e.good != nil
	if why == byPoll && missed && !e.missed {
		raw = e.good
	}
	e.missed = missed
	if err == nil {
		if cfg, issues, err = check(p, g, raw); err == nil {
			e.good = raw
			return cfg, issues, true, nil
		}
	}
	if e.good != nil {
		if cfg, issues, again := check(p, g, e.good); again == nil {
			return cfg, issues, true, err
		}
	}
	cfg, _, _ = check(p, store.Grants{}, []byte("{}"))
	return cfg, nil, false, err
}

// checkFolder refuses anything but a folder. A missing one is an empty project.
func checkFolder(root string) error {
	st, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return &loadError{errProject.Error(), err}
	}
	if !st.IsDir() {
		return errLinked
	}
	return nil
}

// publish shows s to the hooks and then to everyone, unless the project was
// stopped meanwhile. The caller holds e.work and closes the replaced server.
func (m *Manager) publish(ctx context.Context, e *entry, s *serving) bool {
	m.hookMu.Lock()
	defer m.hookMu.Unlock()
	if ctx.Err() != nil {
		return false
	}
	for _, f := range m.hooks {
		f(e.id, s.srv)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if ctx.Err() != nil {
		return false
	}
	status, grants := e.status, e.grants
	e.detach()
	e.live, e.status, e.grants = s, status, grants
	e.pauseHeld()
	return true
}

// gone is the error of an operation that a stop overtook.
func (m *Manager) gone() error {
	if m.ctx.Err() != nil {
		return errClosed
	}
	return store.ErrNotFound
}

// detach stops serving at once and cancels the calls. The caller holds
// Manager.mu; drain or stop does the rest.
func (e *entry) detach() {
	if e.live != nil {
		e.live.cancel()
		e.stopping = append(e.stopping, e.live)
		e.live = nil
	}
	e.status, e.grants = nil, nil
}

// halt detaches the project and also ends the work on it. Whoever halts it
// then locks e.work and calls unhalt, after which it can be served again. The
// caller holds Manager.mu.
func (m *Manager) halt(e *entry) {
	e.halts++
	e.cancel()
	e.detach()
}

func (m *Manager) unhalt(e *entry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e.halts--; e.halts == 0 {
		e.ctx, e.cancel = context.WithCancel(m.ctx)
	}
}

// drain closes the detached servers. The caller holds e.work, so nobody is
// applying a config to them.
func (m *Manager) drain(e *entry) {
	m.mu.Lock()
	stopping := slices.Clone(e.stopping)
	m.mu.Unlock()
	for _, s := range stopping {
		m.stop(e, s)
	}
}

// stop closes s and waits for that, but not forever. s must be detached or
// never have been published, and nobody may be applying a config to it.
func (m *Manager) stop(e *entry, s *serving) {
	s.closing.Do(func() {
		m.wg.Go(func() {
			defer close(s.closed)
			s.close()
		})
	})
	if !within(stopWait, s.closed) {
		m.logger(e.id).Error("stopping the server takes long, going on without it", context.DeadlineExceeded)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e.stopping = slices.DeleteFunc(e.stopping, func(o *serving) bool { return o == s })
}

func within(d time.Duration, done <-chan struct{}) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-done:
		return true
	case <-t.C:
		return false
	}
}

// Server returns the project's current server. It is false for a project that
// is not loaded yet or never had a usable config.
func (m *Manager) Server(id string) (*mcp.Server, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.entries[id]; e != nil && e.live != nil {
		return e.live.srv, true
	}
	return nil, false
}

// Status returns what the last change led to.
func (m *Manager) Status(id string) Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.entries[id]; e != nil && e.status != nil {
		st := *e.status
		st.Issues = slices.Clone(st.Issues)
		return st
	}
	return Status{Error: lang.T("The project is not loaded.", "A projekt nincs betöltve.")}
}

// Plugins returns what the project's running plugins registered, which is what
// its server offers now. No plugin code runs for it. ok is false while a tool
// call would have to wait, as the project is not loaded or something is being
// taken away from it.
func (m *Manager) Plugins(id string) (r plugin.Registered, ok bool) {
	m.mu.Lock()
	var live *serving
	if e := m.entries[id]; e != nil {
		live = e.live
	}
	m.mu.Unlock()
	if live == nil || live.gate.isPaused() {
		return plugin.Registered{}, false
	}
	return live.rt.Plugins().Registered(), true
}

// Paths returns the folder of a project that is in the store.
func (m *Manager) Paths(id string) (Paths, error) {
	if !store.ValidID(id) {
		return Paths{}, store.ErrNotFound
	}
	if _, err := m.st.Project(id); errors.Is(err, store.ErrNotFound) {
		return Paths{}, store.ErrNotFound
	} else if err != nil {
		return Paths{}, storeError(err)
	}
	p := m.paths(id)
	if err := checkFolder(p.Root); err != nil {
		return Paths{}, err
	}
	return p, nil
}

// OnServer registers f to be called once for each server: now for those that
// exist, later before a new one becomes visible. f must not change projects
// through the manager or register another callback.
func (m *Manager) OnServer(f func(projectID string, s *mcp.Server)) {
	m.hookMu.Lock()
	defer m.hookMu.Unlock()
	m.hooks = append(m.hooks, f)
	now := map[string]*mcp.Server{}
	m.mu.Lock()
	for id, e := range m.entries {
		if e.live != nil {
			now[id] = e.live.srv
		}
	}
	m.mu.Unlock()
	for id, s := range now {
		f(id, s)
	}
}

// Close stops all projects and waits until their calls and plugins have
// ended. The store must stay open until then. Further calls only wait.
func (m *Manager) Close() {
	m.mu.Lock()
	if !m.closed {
		m.closed = true
		m.cancel()
		for _, e := range m.entries {
			e.detach()
			m.wg.Go(func() {
				e.work.Lock()
				defer e.work.Unlock()
				m.drain(e)
			})
		}
	}
	m.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.wg.Wait()
	}()
	if !within(closeWait, done) {
		m.log.Error("some projects did not stop in time", context.DeadlineExceeded)
	}
}
