package plugin

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/serverlog"
)

// ErrBusy matches (errors.Is) the error of a call that found no free instance
// of its plugin within Options.BusyWait.
var ErrBusy = errors.New("plugin is busy, try again")

type busyError struct{ plugin string }

func (e busyError) Error() string { return "plugin " + e.plugin + " is busy, try again" }
func (e busyError) Unwrap() error { return ErrBusy }

type callerKey struct{}

// WithCaller marks ctx as a call made for the user id. One caller occupies at
// most half of a plugin's instances (at least one), so it cannot block the
// others. Calls without a caller, or with an empty id, are not limited.
func WithCaller(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, callerKey{}, id)
}

// pool is one loaded plugin: interchangeable instances that each serve one
// call at a time.
//
// Whoever receives an instance from free is its only user until put sends it
// back. A caller's slot is always taken before an instance.
type pool struct {
	name     string
	timeout  time.Duration
	busyWait time.Duration // 0: only the plugin timeout bounds the wait
	log      serverlog.Logger
	observe  func(Event) // may be nil

	ctx    context.Context // cancelled when the plugin is unloaded
	cancel context.CancelFunc

	http *httpCap // nil unless the config allows http

	all  []*instance    // fixed once loaded; all[0] provides the published registrations
	free chan *instance // the instances nobody uses

	mu      sync.Mutex
	callers map[string]*callerSlots // callers with a call waiting or running
}

// callerSlots holds one token per instance a caller may still occupy.
type callerSlots struct {
	free chan struct{}
	refs int // calls using or waiting for a slot; guarded by pool.mu
}

// newPool returns a pool without instances.
func (h *Host) newPool(ref config.PluginRef) *pool {
	timeout := time.Duration(ref.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &pool{
		name: ref.Name, timeout: timeout, busyWait: h.busyWait, log: h.log, observe: h.observe,
		ctx: ctx, cancel: cancel,
		callers: map[string]*callerSlots{},
	}
}

// poolSize is the number of instances of a plugin: the config's value, else
// the host default, else 1.
func (h *Host) poolSize(ref config.PluginRef) int {
	if ref.Instances > 0 {
		return ref.Instances
	}
	return max(1, h.instances)
}

// start makes the loaded instances available for calls.
func (p *pool) start() {
	p.free = make(chan *instance, len(p.all))
	for _, in := range p.all {
		p.free <- in
	}
}

// do runs f on a free instance. The plugin's timeout bounds the wait and the
// run together. Errors (including Go panics) come back prefixed
// "plugin <name>: <op>: ", except ErrBusy.
func (p *pool) do(ctx context.Context, op string, f func(ctx context.Context, in *instance) error) error {
	cctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	var busy <-chan struct{} // stays closed, as both waits below may look at it
	if p.busyWait > 0 {
		wait, stop := context.WithTimeout(context.Background(), p.busyWait)
		defer stop()
		busy = wait.Done()
	}
	if id, _ := ctx.Value(callerKey{}).(string); id != "" {
		s := p.slotsOf(id)
		defer p.dropSlots(id, s)
		if _, err := waitFor(p, ctx, cctx, busy, op, s.free); err != nil {
			return err
		}
		defer func() { s.free <- struct{}{} }()
	}
	in, err := p.lease(ctx, cctx, busy, op)
	if err != nil {
		return err
	}
	defer p.put(in)
	return p.run(ctx, cctx, cancel, op, func(ctx context.Context) error { return f(ctx, in) })
}

// doOn runs f with the plugin's timeout; the caller has the instance f uses.
func (p *pool) doOn(ctx context.Context, op string, f func(ctx context.Context) error) error {
	cctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	return p.run(ctx, cctx, cancel, op, f)
}

// lease takes a free instance; the caller must put it back.
func (p *pool) lease(ctx, cctx context.Context, busy <-chan struct{}, op string) (*instance, error) {
	in, err := waitFor(p, ctx, cctx, busy, op, p.free)
	if err != nil {
		return nil, err
	}
	if p.ctx.Err() != nil { // close is collecting the instances
		p.put(in)
		return nil, p.callErr(ctx, cctx, op, p.ctx.Err())
	}
	return in, nil
}

// put never blocks: free has room for every instance.
func (p *pool) put(in *instance) { p.free <- in }

// waitFor receives from ch, giving up when the call ends (cctx), the plugin
// is unloaded or busy fires.
func waitFor[T any](p *pool, ctx, cctx context.Context, busy <-chan struct{}, op string, ch <-chan T) (T, error) {
	var zero T
	select {
	case v := <-ch:
		return v, nil
	case <-cctx.Done():
	case <-p.ctx.Done():
	case <-busy:
		if cctx.Err() == nil && p.ctx.Err() == nil {
			select {
			case v := <-ch: // select chooses at random when both are ready
				return v, nil
			default:
				return zero, busyError{p.name}
			}
		}
	}
	return zero, p.callErr(ctx, cctx, op, cctx.Err())
}

// slotsOf returns the caller's slots, creating them for its first call.
func (p *pool) slotsOf(id string) *callerSlots {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.callers[id]
	if s == nil {
		n := max(1, len(p.all)/2)
		s = &callerSlots{free: make(chan struct{}, n)}
		for range n {
			s.free <- struct{}{}
		}
		p.callers[id] = s
	}
	s.refs++
	return s
}

// dropSlots forgets the caller when its last call ended.
func (p *pool) dropSlots(id string, s *callerSlots) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s.refs--; s.refs == 0 {
		delete(p.callers, id)
	}
}

// run calls f with cctx, which it cancels when the plugin is unloaded.
func (p *pool) run(ctx, cctx context.Context, cancel context.CancelFunc, op string, f func(ctx context.Context) error) (err error) {
	stop := context.AfterFunc(p.ctx, cancel)
	defer stop()
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
		if err != nil {
			err = p.callErr(ctx, cctx, op, err)
		}
	}()
	return f(cctx)
}

// callErr prefixes err with the plugin and operation, naming the unloaded and
// timed-out cases.
func (p *pool) callErr(ctx, cctx context.Context, op string, err error) error {
	switch {
	case p.ctx.Err() != nil:
		err = errors.New("unloaded")
	case ctx.Err() == nil && errors.Is(cctx.Err(), context.DeadlineExceeded):
		err = kindError{ErrTimeout, fmt.Sprintf("timed out after %s", p.timeout)}
	}
	return fmt.Errorf("plugin %s: %s: %w", p.name, op, err)
}

// close aborts the running calls, waits for them and frees the VMs. It must
// run only once.
func (p *pool) close() {
	p.cancel()
	for range p.all {
		in := <-p.free // the running call, if any, was just cancelled
		in.vm.L.Close()
	}
	if p.http != nil {
		p.http.close()
	}
}

// discard frees a pool that failed to load, so nobody uses its instances.
func (p *pool) discard() {
	p.cancel()
	for _, in := range p.all {
		in.vm.L.Close()
	}
	if p.http != nil {
		p.http.close()
	}
}

// sameRegistrations reports what in registered differently from the first
// instance. The order does not matter: opts reach Lua in random key order.
func (p *pool) sameRegistrations(in *instance) error {
	a, b := p.all[0].registered(), in.registered()
	for _, c := range []struct {
		what string
		a, b any
	}{
		{"sources", a.roots, b.roots},
		{"tools", a.tools, b.tools},
		{"skills", a.skills, b.skills},
		{"hooks", a.hooks, b.hooks},
	} {
		if !reflect.DeepEqual(c.a, c.b) {
			return kindError{ErrInstances, fmt.Sprintf("plugin %s: instances registered different %s (every Lua state must register the same)", p.name, c.what)}
		}
	}
	return nil
}

// registrations is the comparable part of what an instance registered.
type registrations struct {
	roots  map[string]Root
	tools  map[string]map[string]any // name -> schema
	skills map[string]bool
	hooks  map[string]int // event -> number of hooks
}

func (in *instance) registered() registrations {
	r := registrations{map[string]Root{}, map[string]map[string]any{}, map[string]bool{}, map[string]int{}}
	for _, s := range in.sources {
		r.roots[s.root.ID] = s.root
	}
	for _, t := range in.tools {
		r.tools[t.def.Name] = t.def.Schema
	}
	for id := range in.skills {
		r.skills[id] = true
	}
	for ev, fns := range in.hooks {
		r.hooks[ev] = len(fns)
	}
	return r
}
