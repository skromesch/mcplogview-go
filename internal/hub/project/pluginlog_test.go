package project

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

func logOf(l PluginLog) string {
	var b strings.Builder
	for _, x := range l.Lines {
		fmt.Fprintf(&b, "%t %t [%s] %s\n", x.Trial != 0, x.Failed, lang.Pick(lang.Hungarian, x.What), lang.Pick(lang.Hungarian, x.Text))
	}
	return b.String()
}

func TestCleanLogText(t *testing.T) {
	e := newEnv(t)
	const token = "tok-0123456789+/x"
	e.must(SetToken(e.p, "api", []byte(token)))
	h := newHider(e.p)
	for in, want := range map[string]string{
		"plain árvíz\nsecond":                                    "plain árvíz\nsecond",
		"Bearer " + token + "!":                                  "Bearer ***!",
		"q=tok-0123456789%2B%2Fx":                                "q=***",
		"q=tok-0123456789%2b%2fx":                                "q=***",
		"p/tok-0123456789+%2Fx":                                  "p/***",
		"p/tok-0123456789+%2fx":                                  "p/***",
		`{"t":"tok-0123456789+\/x"}`:                             `{"t":"***"}`,
		"\x1b[31mred\x1b[0m \x1b]0;title\x07x\x00":               "red x\uFFFD",
		"tok-01234\x1b[1m56789+/x":                               "***",
		"a\u202eb\u009bc\r\nd\te\xff":                            "a\uFFFDb\uFFFDc\nd e\uFFFD",
		"open " + e.p.Root + "/plugins/demo/x":                   "open plugins/demo/x",
		"in " + filepath.Dir(filepath.Dir(e.p.Root)) + "/hub.db": "in …/hub.db",
	} {
		if got := h.clean(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	// Whatever else is replaced, no part of a token stays.
	for arg, want := range map[string]string{
		"Bearer tok-0123":             "send Bearer *** now",
		"send Bearer " + token + " n": "…ow",
		"89+/x now":                   "send Bearer *** now",
	} {
		if got := h.clean("send Bearer "+token+" now", givenBy([]string{arg})...); got != want {
			t.Errorf("%q: %q, want %q", arg, got, want)
		}
	}
	// A token is never cut in the middle, wherever the cut is.
	for pad := range 60 {
		for _, in := range []string{strings.Repeat(".", maxLogLine-pad) + strings.Repeat(token, 9000), strings.Repeat("\x1b[1m", 2000) + strings.Repeat(".", pad) + strings.Repeat(token, 9000)} {
			got := h.clean(in)
			if len(got) > maxLogLine+8 || strings.Contains(got, "tok") || strings.Contains(got, "012") {
				t.Fatalf("pad %d: %d bytes, ends with %q", pad, len(got), got[len(got)-40:])
			}
		}
	}
	// A new token counts at once, and the old one stays hidden.
	e.must(SetToken(e.p, "api", []byte("another-token")))
	h.refresh(true)
	eq(t, h.clean(token+" another-token"), "*** ***")
}

func TestLogBounds(t *testing.T) {
	e := newEnv(t)
	l := newPluginLogs()
	l.total = 3 * maxLogBytes
	names := map[string]bool{"quiet": true, "noisy": true, "loud": true}
	pl := l.open("shop", e.p, names)
	other := l.open("blog", e.p, map[string]bool{"far": true})
	other.add("far", LogLine{Text: "far"})
	pl.add("quiet", LogLine{Text: "quiet"})
	for i := range 1000 {
		pl.add("noisy", LogLine{Text: fmt.Sprint(i)})
	}
	if b := pl.plugins["noisy"]; len(b.lines) != maxLogLines || b.lines[0].Text != "500" || !b.cut {
		t.Errorf("%d lines", len(b.lines))
	}
	for range 5000 {
		pl.add("noisy", LogLine{Text: strings.Repeat("x", maxLogLine)})
		pl.add("loud", LogLine{Text: strings.Repeat("x", maxLogLine)})
	}
	l.total = maxLogBytes // more plugins than there is room for
	pl.add("loud", LogLine{Text: "last"})
	sum := 0
	for _, p := range l.projects {
		for _, b := range p.plugins {
			n := 0
			for _, x := range b.lines {
				n += x.size()
			}
			if n != b.used || n > maxLogBytes {
				t.Errorf("%d bytes, counted %d", n, b.used)
			}
			sum += n
		}
	}
	if sum != l.used || sum > l.total || len(pl.plugins["quiet"].lines) != 1 || len(other.plugins["far"].lines) != 1 {
		t.Errorf("%d of %d bytes", sum, l.used)
	}

	// The log ends with the block and with the project.
	l.open("shop", e.p, map[string]bool{"quiet": true})
	pl.add("noisy", LogLine{Text: "late"})
	l.drop("shop")
	pl.add("quiet", LogLine{Text: "late"})
	again := l.open("shop", e.p, names)
	pl.add("quiet", LogLine{Text: "late"})
	if len(again.plugins["quiet"].lines)+len(again.plugins["noisy"].lines) != 0 || l.used != other.plugins["far"].used {
		t.Errorf("%d bytes left", l.used)
	}
}

const talker = `mcp.log.info("opts " .. "%s")
return { api_version = 1, setup = function(o)
  if not o.id then error("opts.id is missing") end
  mcp.source.register{ id = o.id, label = "L", children = function() error("no list") end, read = function(p) error("cannot read " .. p[1]) end }
  mcp.tool.register{ name = "find", description = "x", handler = function() end }
end }`

func TestPluginLogOfAProject(t *testing.T) {
	h := newHub(t)
	h.add(acme)
	h.must(SetToken(Paths{Root: h.root(acme)}, "api", []byte("SECRET-TOKEN")))
	h.write(filepath.Join(h.root(acme), "plugins", "demo", "init.lua"), fmt.Sprintf(talker, "SECRET-TOKEN"))
	h.config(acme, `{"plugins":[{"name":"demo","opts":{"id":"orders"}}]}`)
	h.must(h.m.Refresh(acme))
	eq(t, logOf(h.m.PluginLog(acme, "demo")), "false false [betöltés] Sikerült: 1 forrás, 1 tool.\nfalse false [] opts ***\n")

	h.m.mu.Lock()
	host := h.m.entries[acme].live.rt.Plugins()
	h.m.mu.Unlock()
	_, _ = host.Read(context.Background(), "orders/customer-17", "", 5)
	if got := h.m.PluginLog(acme, "demo").Lines[0]; !got.Failed || got.What != "read orders" || got.Text != "demo/init.lua:4: cannot read …" {
		t.Errorf("%+v", got)
	}
	if strings.Contains(h.log.text(), "SECRET-TOKEN") || strings.Contains(h.log.text(), "customer-17") {
		t.Error("the hub's log has it")
	}
	h.must(h.m.Rebuild(acme))
	if got := h.m.PluginLog(acme, "demo").Lines[0]; lang.Pick(lang.Hungarian, got.What) != "újratöltés" {
		t.Errorf("%+v", got)
	}

	// Without its block, and with it again.
	h.config(acme, `{"plugins":[]}`)
	h.must(h.m.Refresh(acme))
	eq(t, logOf(h.m.PluginLog(acme, "demo")), "")
	h.config(acme, `{"plugins":[{"name":"demo"}]}`)
	h.must(h.m.Refresh(acme))
	if got := logOf(h.m.PluginLog(acme, "demo")); !strings.HasPrefix(got, "false true [újratöltés] demo/init.lua:3: opts.id is missing\n") {
		t.Error(got)
	}
}

func TestTryInstalled(t *testing.T) {
	h := newHub(t)
	h.add(acme)
	p := Paths{Root: h.root(acme)}
	h.config(acme, `{"plugins":[{"name":"demo","enabled":false},{"name":"other","opts":{"id":"orders"}},{"name":"none","enabled":false}]}`)
	for _, n := range []string{"demo", "other"} {
		h.write(filepath.Join(h.root(acme), "plugins", n, "init.lua"), strings.Replace(fmt.Sprintf(talker, n), `"find"`, `"find_`+n+`"`, 1))
	}
	h.must(h.m.Refresh(acme))
	srv, _ := h.m.Server(acme)
	ctx := context.Background()

	r, err := h.m.TryInstalled(ctx, acme, "demo", nil)
	if err != nil || r.Error != "demo/init.lua:3: opts.id is missing" {
		t.Fatalf("%+v %v", r, err)
	}
	log := h.m.PluginLog(acme, "demo")
	eq(t, logOf(log), "true true [kipróbálás] demo/init.lua:3: opts.id is missing\ntrue false [] opts demo\n")
	if log.Trial == nil || log.Trial.Error != r.Error || log.Lines[0].Trial != r.Run {
		t.Errorf("%+v", log.Trial)
	}
	r, err = h.m.TryInstalled(ctx, acme, "demo", []byte(`{"name":"demo","enabled":true,"opts":{"id":"shop"}}`))
	if err != nil || r.Error != "" || fmt.Sprint(r.Sources, r.Tools, r.NSources, r.NTools) != "[shop] [find_demo] 1 1" {
		t.Errorf("%+v %v", r, err)
	}
	seen := func(block string) string { return SeenByTrial(ctx, p, "demo", []byte(block)) }
	if r.Seen == "" || seen(`{"name":"demo","opts":{"id":"shop"},"enabled":false}`) != r.Seen || seen(`{"name":"demo","opts":{"id":"x"}}`) == r.Seen {
		t.Error("the result is not tied to the block")
	}
	h.write(filepath.Join(h.root(acme), "plugins", "demo", "lib.lua"), "")
	if seen(`{"name":"demo","opts":{"id":"shop"}}`) == r.Seen {
		t.Error("the result is not tied to the files")
	}
	if r, _ := h.m.TryInstalled(ctx, acme, "demo", []byte(`{"name":"demo","opts":{"id":"orders"}}`)); !strings.Contains(lang.Pick(lang.Hungarian, r.Error), "már egy másik plugin használja: other") {
		t.Errorf("%+v", r)
	}
	if r, _ := h.m.TryInstalled(ctx, acme, "none", nil); !strings.Contains(r.Error, "nem található") {
		t.Errorf("%+v", r)
	}
	if now, _ := h.m.Server(acme); now != srv {
		t.Error("the server was replaced")
	}
	if reg, _ := h.m.Plugins(acme); len(reg.Roots) != 1 || reg.Roots[0].ID != "orders" {
		t.Errorf("%+v", reg)
	}
	if _, err := h.m.TryInstalled(ctx, "nope", "demo", nil); !errors.Is(err, store.ErrNotFound) {
		t.Error(err)
	}
}

func TestProjectDeletedDuringATrial(t *testing.T) {
	h := newHub(t)
	h.add(acme)
	h.config(acme, `{"plugins":[{"name":"demo","enabled":false}]}`)
	h.write(filepath.Join(h.root(acme), "plugins", "demo", "init.lua"), `mcp.log.info("begun") while true do end`)
	h.must(h.m.Refresh(acme))
	end := make(chan error)
	go func() { _, err := h.m.TryInstalled(context.Background(), acme, "demo", nil); end <- err }()
	for range 500 {
		if len(h.m.PluginLog(acme, "demo").Lines) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.must(h.m.Delete(acme))
	select {
	case err := <-end:
		if !errors.Is(err, store.ErrNotFound) {
			t.Error(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the trial goes on")
	}
	if h.m.logs.find(acme) != nil || h.m.logs.used != 0 {
		t.Error("the log is still there")
	}
}

func TestCheckNewFiles(t *testing.T) {
	h := newHub(t)
	h.add(acme)
	h.config(acme, `{"plugins":[{"name":"demo","enabled":false}]}`)
	h.must(h.m.Refresh(acme))
	dir := t.TempDir()
	h.write(filepath.Join(dir, "init.lua"), `error("not run")`)
	h.must(h.m.CheckNewFiles(acme, "demo", dir))
	h.write(filepath.Join(dir, "init.lua"), "return {\n x = = 1 }")
	err := h.m.CheckNewFiles(acme, "demo", dir)
	if !errors.Is(err, ErrPluginTrial) || !strings.Contains(err.Error(), "demo/init.lua line:2") || strings.Contains(err.Error(), dir) {
		t.Error(err)
	}
}

// A plugin that logs without end does not hold up the others.
func TestFlood(t *testing.T) {
	h := newHub(t)
	h.add(acme)
	h.config(acme, `{"plugins":[{"name":"quiet","opts":{"id":"quiet"}},{"name":"flood"}]}`)
	h.write(filepath.Join(h.root(acme), "plugins", "quiet", "init.lua"), fmt.Sprintf(talker, "quiet"))
	h.write(filepath.Join(h.root(acme), "plugins", "flood", "init.lua"), `return { api_version = 1, setup = function()
  mcp.source.register{ id = "flood", label = "L", read = function() end, children = function() local s = string.rep("x", 100000) while true do mcp.log.info(s) end end } end }`)
	h.must(h.m.Refresh(acme))
	h.m.mu.Lock()
	host := h.m.entries[acme].live.rt.Plugins()
	h.m.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _, _ = host.Children(ctx, "flood") }()
	h.eventually("a full log", func() bool { return h.m.PluginLog(acme, "flood").Cut })
	begin := time.Now()
	for range 20 {
		_, _ = host.Children(context.Background(), "quiet")
	}
	if took := time.Since(begin); took > 2*time.Second {
		t.Errorf("20 calls took %s", took)
	}
	cancel()
	<-done
	if n := len(h.m.PluginLog(acme, "quiet").Lines); n != 22 {
		t.Errorf("%d lines", n)
	}
	if l := h.m.PluginLog(acme, "flood"); !l.Cut || len(l.Lines) > maxLogLines {
		t.Errorf("%d lines", len(l.Lines))
	}
}
