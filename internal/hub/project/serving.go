package project

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/plugin"
	"github.com/skromesch/mcplogview-go/internal/server"
	"github.com/skromesch/mcplogview-go/internal/serverlog"
)

// callWait bounds how long a stopped server waits for its cancelled calls
// before the plugins are unloaded under them.
const callWait = 5 * time.Second

// remotePoll is how often one follow_log call may ask another host or a plugin.
// Readers share the hosts with everybody else who uses them.
const remotePoll = time.Second

// errStopped is what a caller sees who still holds the server of a project
// that was deleted, rebuilt or shut down.
var errStopped = errors.New("this project's server was stopped, try again")

// cutText is the result of a tool call that a pause or stop cut off.
const cutText = "The project was changed during the call, try again."

// serving is one runtime of a project with its MCP server.
type serving struct {
	rt     *server.Runtime
	srv    *mcp.Server
	gate   *gate
	cancel context.CancelFunc // ends the calls and the loading of plugins

	held bool // paused by entry.hold; guarded by Manager.mu

	closing sync.Once
	closed  chan struct{} // closed when close has returned
}

func runtimeOptions(ctx context.Context) plugin.Options {
	return plugin.Options{DefaultInstances: 4, BusyWait: 30 * time.Second, LoadContext: ctx, SSH: hubSSH{}}
}

// newServing loads the plugins, which may take long; ctx ends it.
func newServing(ctx context.Context, cfg config.Config, log serverlog.Logger, observe func(plugin.Event)) *serving {
	ctx, cancel := context.WithCancel(ctx)
	o := runtimeOptions(ctx)
	o.Observe = observe
	rt := server.NewRuntimeWith(cfg, log, o)
	rt.MinRemotePoll = remotePoll
	s := &serving{rt: rt, srv: server.New(rt), gate: newGate(ctx), cancel: cancel, closed: make(chan struct{})}
	s.srv.AddReceivingMiddleware(s.gate.middleware)
	return s
}

// apply puts cfg into effect. When it takes something away, the running calls
// are cancelled first and new ones wait until the plugins are reloaded. A read
// that cannot be cancelled may still go on, but its caller does not get the
// result.
func (s *serving) apply(cfg config.Config) {
	old := s.rt.Config()
	if reflect.DeepEqual(old, cfg) {
		return
	}
	if narrowed(old, cfg) {
		s.gate.pause()
		defer s.gate.resume()
	}
	s.rt.Apply(cfg)
}

// close ends the calls and unloads the plugins. The runtime must not be
// applied to at the same time or later.
func (s *serving) close() {
	s.cancel()
	s.gate.wait(callWait)
	s.rt.Close()
}

// narrowed reports whether an enabled source or plugin of old is missing from
// cfg or set up differently there.
func narrowed(old, cfg config.Config) bool {
	plain := func(s config.Source) config.Source {
		s.Label, s.Description, s.Hint = "", "", ""
		return s
	}
	sources := map[string]config.Source{}
	for _, s := range cfg.EnabledSources() {
		sources[s.ID] = plain(s)
	}
	for _, s := range old.EnabledSources() {
		if now, ok := sources[s.ID]; !ok || !reflect.DeepEqual(now, plain(s)) {
			return true
		}
	}
	plugins := map[string]config.PluginRef{}
	for _, r := range cfg.Plugins {
		if r.IsEnabled() {
			plugins[r.Name] = r
		}
	}
	for _, r := range old.Plugins {
		if now, ok := plugins[r.Name]; r.IsEnabled() && (!ok || !reflect.DeepEqual(now, r)) {
			return true
		}
	}
	return false
}

// gate ties the calls of a server to its project: they end with the project's
// context and with every pause.
type gate struct {
	ctx context.Context // the serving's

	mu      sync.Mutex
	calls   context.Context // child of ctx; replaced by each pause
	cut     context.CancelFunc
	pauses  int
	paused  chan struct{} // closed by the last resume; nil when not paused
	running int
	idle    chan struct{} // closed when running drops to 0; nil unless awaited
}

func newGate(ctx context.Context) *gate {
	g := &gate{ctx: ctx}
	g.calls, g.cut = context.WithCancel(ctx)
	return g
}

func (g *gate) middleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		// Only tool calls read logs. Holding up others could block a session.
		tool := method == "tools/call"
		ctx, cut, leave, err := g.enter(ctx, tool)
		if err != nil {
			return nil, err
		}
		defer leave()
		res, err := next(ctx, method, req)
		if tool && cut() {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: cutText}}}, nil
		}
		return res, err
	}
}

// enter returns the context of a call, whether a pause or stop has cut it off
// since, and what to run at its end. With wait it returns only when the gate
// is not paused.
func (g *gate) enter(ctx context.Context, wait bool) (_ context.Context, cut func() bool, leave func(), err error) {
	g.mu.Lock()
	for wait && g.paused != nil && g.ctx.Err() == nil {
		paused := g.paused
		g.mu.Unlock()
		select {
		case <-paused:
		case <-g.ctx.Done():
		case <-ctx.Done():
			return nil, nil, nil, ctx.Err()
		}
		g.mu.Lock()
	}
	defer g.mu.Unlock()
	if g.ctx.Err() != nil {
		return nil, nil, nil, errStopped
	}
	g.running++
	ctx, cancel := context.WithCancel(ctx)
	calls := g.calls
	stop := context.AfterFunc(calls, cancel)
	cut = func() bool {
		g.mu.Lock() // a pause has cut either all of its calls or none
		defer g.mu.Unlock()
		return calls.Err() != nil
	}
	return ctx, cut, func() {
		stop()
		cancel()
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.running--; g.running == 0 && g.idle != nil {
			close(g.idle)
			g.idle = nil
		}
	}, nil
}

// pause ends the running calls and holds up new tool calls until every pause
// has its resume.
func (g *gate) pause() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pauses++; g.paused == nil {
		g.paused = make(chan struct{})
	}
	g.cut()
	g.calls, g.cut = context.WithCancel(g.ctx)
}

func (g *gate) isPaused() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.paused != nil
}

func (g *gate) resume() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pauses--; g.pauses == 0 {
		close(g.paused)
		g.paused = nil
	}
}

// wait waits until no call runs, up to limit. ctx must be done already.
func (g *gate) wait(limit time.Duration) {
	g.mu.Lock()
	if g.running == 0 {
		g.mu.Unlock()
		return
	}
	idle := make(chan struct{})
	g.idle = idle
	g.mu.Unlock()
	t := time.NewTimer(limit)
	defer t.Stop()
	select {
	case <-idle:
	case <-t.C:
	}
}
