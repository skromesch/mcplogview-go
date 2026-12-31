package plugin

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/logs"
)

const (
	blockHost = "10.0.0.1"
	fastHost  = "10.0.0.2"
	panicHost = "10.0.0.3"
	countHost = "10.0.0.4"
)

// blockSSH blocks calls to blockHost until release is closed or the call ends,
// panics for panicHost, and answers countHost with 1, 2, 3, ...
type blockSSH struct {
	entered chan struct{} // one value per call that reached blockHost
	release chan struct{}
	fast    atomic.Int32 // calls to fastHost
	count   atomic.Int32
}

func newBlockSSH() *blockSSH {
	return &blockSSH{entered: make(chan struct{}, 64), release: make(chan struct{})}
}

func (b *blockSSH) Exec(ctx context.Context, src config.Source, _ string) ([]byte, error) {
	switch src.Host {
	case blockHost:
		b.entered <- struct{}{}
		select {
		case <-b.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	case fastHost:
		b.fast.Add(1)
	case panicHost:
		panic("backend panic")
	case countHost:
		return []byte(fmt.Sprint(b.count.Add(1))), nil
	}
	return []byte("ok"), nil
}

func (b *blockSSH) Tail(context.Context, config.Source, string, int64, int) (logs.RangeResult, error) {
	return logs.RangeResult{}, errors.New("not used")
}

const runTool = `mcp.tool.register{ name = "run", handler = function(a) return { out = mcp.ssh(a.host):exec("true") } end }
`

func poolRef(instances int) config.PluginRef {
	return config.PluginRef{
		Name: "p", Instances: instances, Allow: []string{config.CapSSH},
		SSH: &config.PluginSSH{AllowedCIDRs: []string{"10.0.0.0/8"}, User: "u", IdentityFile: "/k"},
	}
}

// poolHost loads plugin "p" (setup body) with ref and a blockSSH backend.
func poolHost(t *testing.T, o Options, ref config.PluginRef, body string) (*Host, *fakeSink, *blockSSH, config.Config) {
	t.Helper()
	dir := t.TempDir()
	writePlugin(t, dir, "p", toolPlugin(body))
	b := newBlockSSH()
	o.SSH = b
	cfg := plugins(dir, ref)
	h, s := hostWithSink(t, o, cfg)
	return h, s, b, cfg
}

// start calls the run tool in the background.
func start(ctx context.Context, tl fakeTool, host string) chan error {
	done := make(chan error, 1)
	go func() {
		_, err := tl.call(ctx, map[string]any{"host": host})
		done <- err
	}()
	return done
}

func wait[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(20 * time.Second):
		t.Fatalf("%s: nothing happened", what)
		panic("unreachable")
	}
}

func stillRunning(t *testing.T, done chan error) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatalf("blocked call ended early: %v", err)
	default:
	}
}

func TestPoolRunsCallsInParallel(t *testing.T) {
	_, s, b, _ := poolHost(t, Options{}, poolRef(2), runTool)
	tl := s.get(t, "run")
	first := start(context.Background(), tl, blockHost)
	wait(t, "first call", b.entered)
	if err := wait(t, "second call", start(context.Background(), tl, fastHost)); err != nil {
		t.Fatal(err)
	}
	stillRunning(t, first)
	close(b.release)
	if err := wait(t, "first call end", first); err != nil {
		t.Fatal(err)
	}
}

func TestSourceCallsRunInParallel(t *testing.T) {
	h, _, b, _ := poolHost(t, Options{}, poolRef(2), `
  mcp.source.register{ id = "p", label = "L",
    children = function(path) return { { name = mcp.ssh(path[1]):exec("true") } } end,
    read = function(path) return { lines = { mcp.ssh(path[1]):exec("true") }, eof = true } end }`)
	first := make(chan error, 1)
	go func() { _, err := h.Children(context.Background(), "p/"+blockHost); first <- err }()
	wait(t, "first call", b.entered)
	second := make(chan error, 1)
	go func() {
		c, err := h.Read(context.Background(), "p/"+fastHost, "", 10)
		if err == nil && (len(c.Lines) != 1 || c.Lines[0] != "ok") {
			err = fmt.Errorf("lines %q", c.Lines)
		}
		second <- err
	}()
	if err := wait(t, "second call", second); err != nil {
		t.Fatal(err)
	}
	stillRunning(t, first)
	close(b.release)
	if err := wait(t, "first call end", first); err != nil {
		t.Fatal(err)
	}
}

func TestSingleInstanceSerializes(t *testing.T) {
	_, s, b, _ := poolHost(t, Options{}, poolRef(0), runTool)
	tl := s.get(t, "run")
	first := start(context.Background(), tl, blockHost)
	wait(t, "first call", b.entered)

	// A queued call gives up with its own context, without having run.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := wait(t, "queued call", start(ctx, tl, fastHost))
	if err == nil || err.Error() != "plugin p: tool run: context deadline exceeded" {
		t.Fatalf("queued call: %v", err)
	}
	if n := b.fast.Load(); n != 0 {
		t.Fatalf("%d calls ran next to the blocked one", n)
	}

	second := start(context.Background(), tl, fastHost)
	stillRunning(t, first)
	close(b.release)
	if err := wait(t, "first call end", first); err != nil {
		t.Fatal(err)
	}
	if err := wait(t, "second call", second); err != nil {
		t.Fatal(err)
	}
}

func TestPoolBusy(t *testing.T) {
	_, s, b, _ := poolHost(t, Options{BusyWait: 50 * time.Millisecond}, poolRef(1), runTool)
	tl := s.get(t, "run")
	first := start(context.Background(), tl, blockHost)
	wait(t, "first call", b.entered)
	err := wait(t, "second call", start(context.Background(), tl, fastHost))
	if !errors.Is(err, ErrBusy) || err.Error() != "plugin p is busy, try again" {
		t.Fatalf("err: %v", err)
	}
	stillRunning(t, first)
	close(b.release)
	if err := wait(t, "first call end", first); err != nil {
		t.Fatal(err)
	}
	if err := wait(t, "call after busy", start(context.Background(), tl, fastHost)); err != nil {
		t.Fatal(err)
	}
}

// Only the wait limit means busy: a cancelled request and the plugin's own
// timeout keep their errors.
func TestPoolWaitErrorsAreNotBusy(t *testing.T) {
	ref := poolRef(1)
	ref.TimeoutSeconds = 1
	_, s, b, _ := poolHost(t, Options{BusyWait: time.Hour}, ref, runTool)
	tl := s.get(t, "run")
	first := start(context.Background(), tl, blockHost)
	wait(t, "first call", b.entered)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, c := range []context.Context{ctx, WithCaller(ctx, "a")} {
		err := wait(t, "cancelled call", start(c, tl, fastHost))
		if err == nil || !errors.Is(err, context.Canceled) || errors.Is(err, ErrBusy) {
			t.Fatalf("cancelled: %v", err)
		}
	}
	err := wait(t, "timed-out call", first)
	if err == nil || err.Error() != "plugin p: tool run: timed out after 1s" {
		t.Fatalf("timeout: %v", err)
	}
}

// An instance that is free when the wait ends is used: select alone would
// choose between the two at random.
func TestPoolPrefersFreeInstanceToBusy(t *testing.T) {
	h, _, _, _ := poolHost(t, Options{}, poolRef(1), runTool)
	p := h.plugins[0]
	over := make(chan struct{})
	close(over)
	for i := range 200 {
		in, err := p.lease(context.Background(), context.Background(), over, "x")
		if err != nil {
			t.Fatalf("try %d with a free instance: %v", i, err)
		}
		// Without one the call is still refused, and however often it asks.
		for range 2 {
			if _, err := p.lease(context.Background(), context.Background(), over, "x"); !errors.Is(err, ErrBusy) {
				t.Fatalf("no instance is free: %v", err)
			}
		}
		p.put(in)
	}
}

func TestPoolCallerLimit(t *testing.T) {
	o := Options{BusyWait: 50 * time.Millisecond}
	a := WithCaller(context.Background(), "a")
	other := WithCaller(context.Background(), "b")

	t.Run("half of the instances", func(t *testing.T) {
		h, s, b, _ := poolHost(t, o, poolRef(4), runTool)
		tl := s.get(t, "run")
		c1, c2 := start(a, tl, blockHost), start(a, tl, blockHost)
		wait(t, "call 1", b.entered)
		wait(t, "call 2", b.entered)
		if err := wait(t, "call 3", start(a, tl, fastHost)); !errors.Is(err, ErrBusy) {
			t.Fatalf("third call by a: %v", err)
		}
		if err := wait(t, "call by b", start(other, tl, fastHost)); err != nil {
			t.Fatalf("b: %v", err)
		}
		close(b.release)
		for _, c := range []chan error{c1, c2} {
			if err := wait(t, "a's call", c); err != nil {
				t.Fatal(err)
			}
		}
		if err := wait(t, "a again", start(a, tl, fastHost)); err != nil {
			t.Fatal(err)
		}
		p := h.snapshot()[0]
		p.mu.Lock()
		defer p.mu.Unlock()
		if len(p.callers) != 0 {
			t.Fatalf("idle callers kept: %v", p.callers)
		}
	})
	t.Run("finished calls free their slot", func(t *testing.T) {
		_, s, b, _ := poolHost(t, o, poolRef(4), runTool)
		tl := s.get(t, "run")
		first := start(a, tl, blockHost) // keeps the caller known all the time
		wait(t, "first call", b.entered)
		for range 3 {
			if err := wait(t, "next call", start(a, tl, fastHost)); err != nil {
				t.Fatal(err)
			}
		}
		close(b.release)
		if err := wait(t, "first call end", first); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("one instance", func(t *testing.T) {
		_, s, _, _ := poolHost(t, o, poolRef(1), runTool)
		if err := wait(t, "a", start(a, s.get(t, "run"), fastHost)); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("no caller", func(t *testing.T) {
		_, s, b, _ := poolHost(t, o, poolRef(4), runTool)
		var calls []chan error
		for range 4 {
			calls = append(calls, start(context.Background(), s.get(t, "run"), blockHost))
		}
		for range 4 {
			wait(t, "unlimited call", b.entered)
		}
		close(b.release)
		for _, c := range calls {
			if err := wait(t, "unlimited call end", c); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// Every way a call can end gives its instance and caller slot back.
func TestPoolInstanceAlwaysReturned(t *testing.T) {
	h, s, b, _ := poolHost(t, Options{BusyWait: 20 * time.Second}, poolRef(2), runTool)
	tl := s.get(t, "run")
	a := WithCaller(context.Background(), "a")
	p := h.snapshot()[0]
	for range 4 {
		if err := wait(t, "backend panic", start(a, tl, panicHost)); err == nil {
			t.Fatal("panic lost")
		}
		err := p.do(a, "x", func(context.Context, *instance) error { panic("go panic") })
		if err == nil || err.Error() != "plugin p: x: panic: go panic" {
			t.Fatalf("err: %v", err)
		}
		ctx, cancel := context.WithCancel(a)
		c := start(ctx, tl, blockHost)
		wait(t, "call to cancel", b.entered)
		cancel()
		if err := wait(t, "cancelled call", c); err == nil {
			t.Fatal("cancelled call succeeded")
		}
	}
	if len(p.free) != 2 || len(p.callers) != 0 {
		t.Fatalf("free %d, callers %v", len(p.free), p.callers)
	}
}

func TestPoolMismatchFailsLoad(t *testing.T) {
	const src = `mcp.source.register{ id = %s, label = "L", children = function() return {} end,
    read = function() return { lines = {}, eof = true } end }
`
	fixed := fmt.Sprintf(src, `"r"`)
	n := `local n = mcp.ssh("` + countHost + `"):exec("n")
`
	for name, body := range map[string]string{
		"roots":       `me = {}; ` + fmt.Sprintf(src, `"r" .. tostring(me):match("0x(%x+)")`),
		"tools":       n + `mcp.tool.register{ name = "t" .. n, handler = function() end }`,
		"tool schema": n + `mcp.tool.register{ name = "t", schema = { type = "object", title = n }, handler = function() end }`,
		"skills":      n + fixed + `if n == "1" then mcp.skill.register{ source = "r", text = "x" } end`,
		"hooks":       n + `if n == "1" then mcp.on("shutdown", function() end) end`,
	} {
		t.Run(name, func(t *testing.T) {
			log := &memLogger{}
			h, s, _, _ := poolHost(t, Options{Logger: log}, poolRef(2), runTool+body)
			st := statusOf(t, h, "p")
			if st.OK || !strings.Contains(st.Error, "instances registered different") {
				t.Fatalf("status: %+v", st)
			}
			if len(h.Status()) != 1 || strings.Count(log.text(), "load failed") != 1 {
				t.Fatalf("reported more than once: %+v\n%s", h.Status(), log.text())
			}
			if len(h.Roots()) != 0 || s.names() != "" || len(h.snapshot()) != 0 {
				t.Fatalf("left behind: roots %v, tools %q", h.Roots(), s.names())
			}
		})
	}
}

// opts reach Lua in random key order, so the order of registration may differ.
func TestPoolRegistrationOrderMayDiffer(t *testing.T) {
	log := &memLogger{}
	h, s, _, _ := poolHost(t, Options{Logger: log}, poolRef(2), `
  local names = { "a", "b" }
  if mcp.ssh("`+countHost+`"):exec("n") == "2" then names = { "b", "a" } end
  for _, n in ipairs(names) do
    mcp.tool.register{ name = n, handler = function() return { got = n } end }
  end`)
	if st := statusOf(t, h, "p"); !st.OK || len(h.Status()) != 1 {
		t.Fatalf("status: %+v", h.Status())
	}
	if n := strings.Count(log.text(), "loaded (0 sources, 2 tools)"); n != 1 {
		t.Fatalf("load logged %d times: %s", n, log.text())
	}
	for range 4 { // more calls than instances: both serve the right handler
		res, err := s.get(t, "a").call(context.Background(), nil)
		if m, _ := res.(map[string]any); err != nil || m["got"] != "a" {
			t.Fatalf("%v %v", res, err)
		}
	}
}

func TestPoolSize(t *testing.T) {
	for _, tc := range []struct{ def, ref, want int }{{0, 0, 1}, {4, 0, 4}, {4, 2, 2}, {0, 3, 3}} {
		h, _, _, _ := poolHost(t, Options{DefaultInstances: tc.def}, poolRef(tc.ref), runTool)
		if got := len(h.snapshot()[0].all); got != tc.want {
			t.Errorf("default %d, config %d: %d instances, want %d", tc.def, tc.ref, got, tc.want)
		}
	}
}

func TestPoolHooks(t *testing.T) {
	log := &memLogger{}
	h, _, _, cfg := poolHost(t, Options{Logger: log}, poolRef(3), `
  local me = {}
  for _, ev in ipairs{ "config_reload", "shutdown", "before_tool", "after_tool" } do
    for i = 1, 2 do mcp.on(ev, function() mcp.log.info(ev .. i .. " " .. tostring(me)) end) end
  end`)
	// ids lists the instance each run of a hook used.
	ids := func(hook string) []string {
		var out []string
		for _, m := range regexp.MustCompile(hook+` (table: \S+)`).FindAllStringSubmatch(log.text(), -1) {
			out = append(out, m[1])
		}
		return out
	}
	distinct := func(a []string) int {
		m := map[string]bool{}
		for _, s := range a {
			m[s] = true
		}
		return len(m)
	}
	for _, ev := range []string{"before_tool", "after_tool"} {
		if ev == "before_tool" {
			h.BeforeTool(context.Background(), "t", "")
		} else {
			h.AfterTool(context.Background(), "t", "", nil)
		}
		one, two := ids(ev+"1"), ids(ev+"2")
		if len(one) != 1 || len(two) != 1 || one[0] != two[0] {
			t.Fatalf("%s must run once, on one instance: %v %v", ev, one, two)
		}
	}
	if got := ids("config_reload1"); len(got) != 0 {
		t.Fatalf("config_reload fired on the first load: %v", got)
	}
	h.Reload(cfg)
	h.Close()
	for _, ev := range []string{"config_reload1", "config_reload2", "shutdown1", "shutdown2"} {
		if got := ids(ev); len(got) != 3 || distinct(got) != 3 {
			t.Fatalf("%s must run once per instance: %v", ev, got)
		}
	}
}

// While one instance is busy, the others must not run a per-instance hook again.
func TestPoolEachHookWaitsForBusyInstance(t *testing.T) {
	log := &memLogger{}
	h, _, b, _ := poolHost(t, Options{Logger: log}, poolRef(3), `
  local me = {}
  mcp.on("config_reload", function()
    mcp.log.info("on " .. tostring(me))
    mcp.ssh("`+blockHost+`"):exec("true")
  end)`)
	close(b.release) // the backend only signals entered
	p := h.snapshot()[0]
	ctx := context.Background()
	in, err := p.lease(ctx, ctx, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); p.fireEach(eventConfigReload, nil) }()
	wait(t, "hook on a free instance", b.entered)
	wait(t, "hook on the other free instance", b.entered)
	p.put(in)
	wait(t, "hooks end", done)
	seen := map[string]bool{}
	for _, id := range regexp.MustCompile(`on table: \S+`).FindAllString(log.text(), -1) {
		if seen[id] {
			t.Fatalf("hook ran twice on one instance:\n%s", log.text())
		}
		seen[id] = true
	}
	if len(seen) != 3 || len(p.free) != 3 {
		t.Fatalf("ran on %d instances, %d free", len(seen), len(p.free))
	}
}

// A user at the limit still gets the before_tool hook's answer.
func TestPoolHooksIgnoreCaller(t *testing.T) {
	h, s, b, _ := poolHost(t, Options{BusyWait: time.Hour}, poolRef(2), runTool+`
  mcp.on("before_tool", function() return false, "no" end)`)
	a := WithCaller(context.Background(), "a")
	first := start(a, s.get(t, "run"), blockHost)
	wait(t, "first call", b.entered)
	if allow, reason := h.BeforeTool(a, "t", ""); allow || reason != "no" {
		t.Fatalf("hook skipped: %v %q", allow, reason)
	}
	close(b.release)
	if err := wait(t, "first call end", first); err != nil {
		t.Fatal(err)
	}
}

func TestPoolReloadWhileBusy(t *testing.T) {
	for _, n := range []int{1, 2} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			h, s, b, cfg := poolHost(t, Options{BusyWait: time.Hour}, poolRef(n), runTool)
			tl := s.get(t, "run")
			var calls []chan error
			for range n {
				calls = append(calls, start(context.Background(), tl, blockHost))
				wait(t, "blocked call", b.entered)
			}
			for _, id := range []string{"", "a", "a", "b"} { // waiting for an instance or a slot
				calls = append(calls, start(WithCaller(context.Background(), id), tl, fastHost))
			}
			h.Reload(cfg)
			for _, c := range calls {
				err := wait(t, "call of the old plugin", c)
				if err == nil || err.Error() != "plugin p: tool run: unloaded" {
					t.Fatalf("err: %v", err)
				}
			}
			if err := wait(t, "call after reload", start(context.Background(), s.get(t, "run"), fastHost)); err != nil {
				t.Fatal(err)
			}
		})
	}
}
