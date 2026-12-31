package plugin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/config"
)

type events struct {
	mu  sync.Mutex
	all []Event
}

func (e *events) add(ev Event) { e.mu.Lock(); defer e.mu.Unlock(); e.all = append(e.all, ev) }

// take returns the events since the last call, one text each.
func (e *events) take() (out []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, ev := range e.all {
		s := fmt.Sprintf("%d %s failed=%t %q %q %d/%d again=%t", ev.Kind, ev.Plugin, ev.Failed, ev.What, ev.Text, ev.Sources, ev.Tools, ev.Again)
		if ev.Err != nil {
			s += " err=" + ev.Err.Error()
		}
		slices.Sort(ev.Args)
		out = append(out, s+" args="+strings.Join(ev.Args, ","))
	}
	e.all = nil
	return out
}

func TestObserve(t *testing.T) {
	dir := t.TempDir()
	writePlugin(t, dir, "demo", `
mcp.log.info("hello")
mcp.source.register{ id = "shop", label = "Shop", children = function() error("no list") end, read = function() return { lines = 7 } end }
mcp.tool.register{ name = "find", description = "x", schema = { properties = { q = { type = "string" }, n = { type = "number" } } },
  handler = function(a) mcp.log.error("asked") error("bad " .. a.q) end }
mcp.on("before_tool", function(a) error("hook") end)
return { api_version = 1 }`)
	writePlugin(t, dir, "broken", `error("boom")`)
	var ev events
	h := NewHost(Options{DefaultInstances: 3, Observe: ev.add})
	defer h.Close()
	sink := newFakeSink()
	h.SetSink(sink)
	cfg := plugins(dir, config.PluginRef{Name: "demo"}, config.PluginRef{Name: "broken"})
	h.Reload(cfg)
	want := func(want ...string) {
		t.Helper()
		if got := ev.take(); !slices.Equal(got, want) {
			t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
	want(`0 demo failed=false "" "hello" 0/0 again=false args=`,
		`1 demo failed=false "" "" 1/1 again=false args=`,
		`1 broken failed=true "" "" 0/0 again=false err=plugin broken: load: broken.lua:1: boom args=`)

	ctx := context.Background()
	_, _ = h.Children(ctx, "shop/web")
	want(`2 demo failed=true "list shop" "" 0/0 again=false err=demo.lua:3: no list args=web`)
	_, _ = h.Read(ctx, "shop/web", "", 5)
	want(`2 demo failed=true "read shop" "" 0/0 again=false err=lines must be a table args=web`)
	_, _ = sink.get(t, "find").call(ctx, map[string]any{"q": "x-1", "n": 4.0})
	want(`0 demo failed=true "" "asked" 0/0 again=false args=`,
		`2 demo failed=true "tool find" "" 0/0 again=false err=demo.lua:5: bad x-1 args=4,x-1`)
	_, _ = sink.get(t, "find").call(ctx, map[string]any{"q": 7.0})
	want(`2 demo failed=true "tool find" "" 0/0 again=false err=` + errArguments.Error() + ` args=`)
	h.BeforeTool(ctx, "read_log_chunk", "sourceId=a")
	want(`2 demo failed=true "hook before_tool" "" 0/0 again=false err=demo.lua:6: hook args=sourceId=a`)

	// The caller that went away is no fault of the plugin.
	gone, cancel := context.WithCancel(ctx)
	cancel()
	_, _ = h.Children(gone, "shop")
	want()
	h.Reload(plugins(dir, config.PluginRef{Name: "demo"}))
	want(`0 demo failed=false "" "hello" 0/0 again=false args=`, `1 demo failed=false "" "" 1/1 again=true args=`)
}

func TestTrialReturnsWhatWasRegistered(t *testing.T) {
	dir := t.TempDir()
	writePlugin(t, dir, "demo", rootPlugin("orders"))
	reg, err := Trial(context.Background(), Options{}, config.PluginRef{Name: "demo"}, "", []string{dir}, nil, Registered{})
	if err != nil || len(reg.Roots) != 1 || reg.Roots[0].ID != "orders" {
		t.Errorf("%+v %v", reg, err)
	}
	if _, err := Trial(context.Background(), Options{}, config.PluginRef{Name: "none"}, "", []string{dir}, nil, Registered{}); !errors.Is(err, ErrPluginMissing) {
		t.Error(err)
	}
}

func TestCheckSyntax(t *testing.T) {
	file := filepath.Join(t.TempDir(), "init.lua")
	for code, want := range map[string]string{`error("not run")`: "", "#!/usr/bin/lua\nreturn {}": "", "return {\n": "demo/init.lua", "x = = 1": "line:1"} {
		if err := os.WriteFile(file, []byte(code), 0o600); err != nil {
			t.Fatal(err)
		}
		err := CheckSyntax(file, "demo/init.lua")
		if (err == nil) != (want == "") || err != nil && (!strings.Contains(err.Error(), want) || strings.Contains(err.Error(), file)) {
			t.Errorf("%q: %v", code, err)
		}
	}
}
