package plugin

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	lua "github.com/yuin/gopher-lua"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/serverlog"
)

// apiVersion is the plugin API version this host implements.
const apiVersion = 1

// defaultTimeout bounds a plugin call when PluginRef.TimeoutSeconds is 0.
const defaultTimeout = 120 * time.Second

// Options configures a Host.
type Options struct {
	// Logger receives host messages and mcp.log output (nil: discard).
	Logger serverlog.Logger
	// ReservedToolNames are tool names plugins must not register (the
	// server's built-in tools).
	ReservedToolNames []string
	// SSH runs the ssh capability's remote calls (nil: the system ssh client).
	SSH SSHBackend
	// HTTP answers the http capability's requests (nil: the API of the config).
	HTTP HTTPBackend
	// DefaultInstances is how many instances of a plugin run in parallel when
	// its config does not say (0 means 1).
	DefaultInstances int
	// BusyWait bounds how long a call waits for a free instance before it
	// fails with ErrBusy (0: up to the plugin's timeout).
	BusyWait time.Duration
	// LoadContext ends the loading of plugins when it is done; loaded plugins
	// are not affected (nil: loading is bounded by the plugin's timeout only).
	LoadContext context.Context
	// Observe hears what happens in the plugins (nil: nobody does). It is called
	// from several goroutines, also while a call waits for it, so it must be quick.
	Observe func(Event)
}

// PluginStatus reports whether an enabled plugin loaded.
type PluginStatus struct {
	Name  string
	OK    bool
	Error string
	Err   error // the error behind Error; matches one of the Err... kinds if the host found the problem
}

// Kinds of load errors the host itself finds (errors.Is). Any other load error
// may have a text made by the plugin's code.
var (
	ErrPluginMissing = errors.New("plugin file not found")
	ErrAPIVersion    = errors.New("unsupported api_version")
	ErrTimeout       = errors.New("timed out")
	ErrInstances     = errors.New("instances registered different things")
)

// kindError has its own text and matches kind.
type kindError struct {
	kind error
	msg  string
}

func (e kindError) Error() string { return e.msg }
func (e kindError) Unwrap() error { return e.kind }

// OwnerKind says who has an id or name.
type OwnerKind string

const (
	OwnerSource  OwnerKind = "configured source" // also a disabled one
	OwnerPlugin  OwnerKind = "plugin"
	OwnerBuiltin OwnerKind = "built-in tool"
)

// Owner is who has a source id or tool name.
type Owner struct {
	Kind OwnerKind
	Name string
}

func (o Owner) String() string { return string(o.Kind) + " " + o.Name }

// TakenError is the load error of a plugin that stopped because the id of a
// source or the name of a tool is taken. The fields are the host's own; Error
// is the text of the Lua error.
type TakenError struct {
	What string // "source" or "tool"
	ID   string
	By   Owner
	msg  string // as raised
	err  error
}

func (e *TakenError) Error() string { return e.err.Error() }
func (e *TakenError) Unwrap() error { return e.err }

// Host loads Lua plugins and exposes what they register.
type Host struct {
	log       serverlog.Logger
	reserved  []string
	ssh       SSHBackend
	http      HTTPBackend
	instances int // default pool size
	busyWait  time.Duration
	loadCtx   context.Context
	observe   func(Event) // may be nil

	reloadMu   sync.Mutex // serializes Reload and Close
	loadedOnce bool       // a Reload has run; guarded by reloadMu
	shutDown   bool       // shutdown hooks fired; guarded by reloadMu

	mu      sync.RWMutex
	plugins []*pool
	status  []PluginStatus
	order   []*source
	roots   map[string]*source
	skills  map[string]string
	tools   []*tool

	// sinkMu serializes sink updates with the swap of h.tools, so the sink
	// always mirrors the published tools. Lock order: sinkMu, then mu.
	sinkMu sync.Mutex
	sink   ToolSink
	added  []string // names added to sink

	// In-flight AfterToolAsync dispatches; Close waits for them.
	afterMu     sync.Mutex
	afterIdle   *sync.Cond // signalled when afterN drops to 0
	afterN      int
	afterClosed bool // Close ran: no new dispatches
}

// NewHost returns a Host with no plugins loaded.
func NewHost(o Options) *Host {
	log := o.Logger
	if log == nil {
		log = serverlog.Noop()
	}
	h := &Host{log: log, reserved: o.ReservedToolNames, ssh: o.SSH, http: o.HTTP, instances: o.DefaultInstances, busyWait: o.BusyWait, loadCtx: o.LoadContext, observe: o.Observe}
	if h.loadCtx == nil {
		h.loadCtx = context.Background()
	}
	h.afterIdle = sync.NewCond(&h.afterMu)
	return h
}

// instance is one Lua state of a plugin and everything it registered. It
// serves one call at a time, see pool. Registrations are collected on the
// instance while it loads and only published to the Host when all instances
// loaded, so a failed plugin is rolled back by discarding them.
type instance struct {
	name string
	pool *pool
	vm   *vm
	log  serverlog.Logger
	ssh  *sshCap // nil unless the config allows ssh
	fs   *fsCap  // nil unless the config allows fs

	// Load-time state, touched only by the loading goroutine.
	loading bool
	extra   bool // not the first instance of its pool
	loadCtx context.Context
	taken   map[string]Owner // root id -> owner, from earlier sources/plugins
	sources []*source
	skills  map[string]string
	tools   []*tool
	hooks   map[string][]*lua.LFunction // event -> hooks, in registration order
	// toolTaken maps tool names used by built-ins and earlier plugins to the owner.
	toolTaken map[string]Owner
	refused   []*TakenError // registrations; the plugin may have caught the error
}

// Reload unloads every plugin and loads the enabled ones of cfg. Failures are
// reported through Status and the log; they never affect other plugins.
func (h *Host) Reload(cfg config.Config) {
	h.reloadMu.Lock()
	defer h.reloadMu.Unlock()

	taken := make(map[string]Owner, len(cfg.Sources))
	for _, s := range cfg.Sources {
		taken[s.ID] = Owner{OwnerSource, s.ID}
	}
	var (
		loaded []*pool
		status []PluginStatus
	)
	toolTaken := make(map[string]Owner, len(h.reserved))
	for _, n := range h.reserved {
		toolTaken[n] = Owner{OwnerBuiltin, n}
	}
	var tools []*tool
	roots := map[string]*source{}
	skills := map[string]string{}
	var order []*source
	for _, ref := range cfg.Plugins {
		if !ref.IsEnabled() {
			continue
		}
		p, err := h.load(ref, cfg.PluginDirs, taken, toolTaken)
		if err != nil {
			h.log.Error("plugin "+ref.Name+": load failed", err)
			status = append(status, PluginStatus{Name: ref.Name, Error: err.Error(), Err: err})
			h.loadEvent(Event{Plugin: ref.Name, Failed: true, Err: err})
			continue
		}
		reg := p.all[0] // all instances registered the same
		for _, s := range reg.sources {
			taken[s.root.ID] = Owner{OwnerPlugin, p.name}
			roots[s.root.ID] = s
			order = append(order, s)
		}
		for id, text := range reg.skills {
			skills[id] = text
		}
		for _, t := range reg.tools {
			toolTaken[t.def.Name] = Owner{OwnerPlugin, p.name}
			tools = append(tools, t)
		}
		loaded = append(loaded, p)
		status = append(status, PluginStatus{Name: ref.Name, OK: true})
		h.log.Info(fmt.Sprintf("plugin %s: loaded (%d sources, %d tools)", p.name, len(reg.sources), len(reg.tools)))
		h.loadEvent(Event{Plugin: p.name, Sources: len(reg.sources), Tools: len(reg.tools)})
	}
	h.swap(loaded, status, order, roots, skills, tools)
	first := !h.loadedOnce
	h.loadedOnce = true
	if !first {
		fireAll(loaded, eventConfigReload, configReloadArg(len(cfg.EnabledSources())+len(order)))
	}
}

// loadEvent passes on how the loading of a plugin in Reload ended.
func (h *Host) loadEvent(ev Event) {
	if h.observe != nil {
		ev.Kind, ev.Again = EventLoad, h.loadedOnce
		h.observe(ev)
	}
}

// Close fires the shutdown hooks (once) and unloads every plugin. Pending
// after_tool dispatches are aborted with their plugins and waited for, so no
// hook goroutine outlives Close.
func (h *Host) Close() {
	h.afterMu.Lock()
	h.afterClosed = true
	h.afterMu.Unlock()
	h.reloadMu.Lock()
	defer h.reloadMu.Unlock()
	if !h.shutDown {
		h.shutDown = true
		fireAll(h.snapshot(), eventShutdown, nil)
	}
	h.swap(nil, nil, nil, nil, nil, nil)
	h.WaitAfterTool()
}

func (h *Host) swap(loaded []*pool, status []PluginStatus, order []*source, roots map[string]*source, skills map[string]string, tools []*tool) {
	h.sinkMu.Lock()
	if h.sink != nil {
		for _, n := range h.added {
			h.sink.Remove(n)
		}
	}
	h.mu.Lock()
	old := h.plugins
	h.plugins, h.status, h.order, h.roots, h.skills, h.tools = loaded, status, order, roots, skills, tools
	h.mu.Unlock()
	h.addToSink(tools)
	h.sinkMu.Unlock()
	for _, p := range old {
		p.close()
	}
}

// Status lists the enabled plugins of the last Reload in config order.
func (h *Host) Status() []PluginStatus {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return append([]PluginStatus(nil), h.status...)
}

// Registered is what loaded plugins have registered.
type Registered struct {
	Plugins []string // names, also of those that registered nothing
	Roots   []Root
	Skills  map[string]string // the texts by the id of the root, nil for none
	Tools   []ToolDef         // their schemas must not be changed
}

// Registered lists what the plugins of the last Reload registered, in load
// order and all of one moment. It runs no plugin code.
func (h *Host) Registered() Registered {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var r Registered
	for _, s := range h.status {
		if s.OK {
			r.Plugins = append(r.Plugins, s.Name)
		}
	}
	for _, s := range h.order {
		r.Roots = append(r.Roots, s.root)
	}
	for _, t := range h.tools {
		r.Tools = append(r.Tools, t.def)
	}
	if len(h.skills) > 0 {
		r.Skills = maps.Clone(h.skills)
	}
	return r
}

// Skill returns the skill text a plugin registered for a root id.
func (h *Host) Skill(rootID string) (string, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	text, ok := h.skills[rootID]
	return text, ok
}

// load finds one plugin and runs and sets up all its instances. On any error
// they are closed and nothing they registered survives.
func (h *Host) load(ref config.PluginRef, dirs []string, taken, toolTaken map[string]Owner) (*pool, error) {
	path, chunk, err := findPlugin(dirs, ref.Name)
	if err != nil {
		return nil, fmt.Errorf("plugin %s: %w", ref.Name, err)
	}
	return h.loadFrom(ref, path, chunk, taken, toolTaken)
}

func (h *Host) loadFrom(ref config.PluginRef, path, chunk string, taken, toolTaken map[string]Owner) (p *pool, err error) {
	p = h.newPool(ref)
	if ref.Allows(config.CapHTTP) && ref.HTTP != nil {
		if p.http, err = newHTTPCap(*ref.HTTP, h.http); err != nil {
			p.discard()
			return nil, fmt.Errorf("plugin %s: %w", ref.Name, err)
		}
	}
	for range h.poolSize(ref) {
		in := h.newInstance(p, ref, taken, toolTaken)
		p.all = append(p.all, in)
		err := in.loadFile(path, chunk, ref.Opts)
		if err == nil {
			err = p.sameRegistrations(in)
		}
		if err != nil {
			p.discard()
			return nil, in.explain(err)
		}
		in.loading = false
		in.taken, in.toolTaken, in.refused = nil, nil, nil
	}
	p.start()
	return p, nil
}

// explain makes a TakenError of the load error err if that is what it is about.
func (p *instance) explain(err error) error {
	for _, r := range p.refused {
		if strings.Contains(err.Error(), r.msg) {
			r.err = err
			return r
		}
	}
	return err
}

// raiseTaken raises the error of a registration whose id is taken.
func (p *instance) raiseTaken(L *lua.LState, what, id string, by Owner, msg string) {
	p.refused = append(p.refused, &TakenError{What: what, ID: id, By: by, msg: msg})
	L.RaiseError("%s", msg)
}

func (h *Host) newInstance(pl *pool, ref config.PluginRef, taken, toolTaken map[string]Owner) *instance {
	p := &instance{
		name:      ref.Name,
		pool:      pl,
		vm:        newVM(),
		log:       h.log,
		loading:   true,
		extra:     len(pl.all) > 0,
		loadCtx:   h.loadCtx,
		taken:     taken,
		toolTaken: toolTaken,
		skills:    map[string]string{},
	}
	if ref.Allows(config.CapSSH) && ref.SSH != nil {
		p.ssh = newSSHCap(ref.Name, *ref.SSH, h.ssh)
	}
	if ref.Allows(config.CapFS) && ref.FS != nil {
		p.fs = newFSCap(*ref.FS)
	}
	p.installAPI()
	return p
}

// loadFile runs the plugin file and its setup. chunk names the file in
// error positions (relative to its plugin dir, so absolute paths of the
// host never reach agents).
func (p *instance) loadFile(path, chunk string, opts map[string]any) error {
	var mod *lua.LTable
	err := p.pool.doOn(p.loadCtx, "load", func(ctx context.Context) error {
		v, err := p.vm.runFileAs(ctx, path, chunk)
		if err != nil {
			return err
		}
		t, ok := v.(*lua.LTable)
		if !ok {
			return fmt.Errorf("plugin file must return a table with api_version = %d", apiVersion)
		}
		if got := t.RawGetString("api_version"); got != lua.LNumber(apiVersion) {
			return kindError{ErrAPIVersion, fmt.Sprintf("unsupported api_version %s (want %d)", got.String(), apiVersion)}
		}
		mod = t
		return nil
	})
	if err != nil {
		return err
	}
	setup := mod.RawGetString("setup")
	if setup == lua.LNil {
		return nil
	}
	if setup.Type() != lua.LTFunction {
		return fmt.Errorf("plugin %s: setup must be a function", p.name)
	}
	return p.pool.doOn(p.loadCtx, "setup", func(ctx context.Context) error {
		_, err := p.vm.call(ctx, setup, toLua(p.vm.L, opts))
		return err
	})
}

// findPlugin returns the first <dir>/<name>.lua or <dir>/<name>/init.lua and
// its chunk name ("<name>.lua" or "<name>/init.lua").
func findPlugin(dirs []string, name string) (path, chunk string, err error) {
	for _, d := range dirs {
		for _, c := range []string{name + ".lua", name + "/init.lua"} {
			p := filepath.Join(d, filepath.FromSlash(c))
			if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
				return p, c, nil
			}
		}
	}
	return "", "", kindError{ErrPluginMissing, fmt.Sprintf("not found in pluginDirs (%s)", strings.Join(dirs, ", "))}
}
