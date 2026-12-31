package project

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

// withPlugins is the config of a project with the source app and plugins.
func (h *hub) withPlugins(id string, plugins ...obj) string {
	return strings.TrimSuffix(h.sources(id, "app"), "}") + `, "plugins": ` + mustJSON(h.t, plugins) + "}"
}

// slowPlugin loads until it is given up after a second, for each instance.
func slowPlugin(instances int) obj {
	return obj{"name": "loop", "instances": instances, "timeoutSeconds": 1}
}

func (h *hub) refreshing() chan error {
	done := make(chan error, 1)
	go func() { done <- h.m.Refresh(acme) }()
	return done
}

func (h *hub) loading() {
	h.t.Helper()
	h.eventually("the plugin to load", func() bool { return inStack("plugin.(*Host).load(") })
}

// readSoon reads app from the current server, giving up quickly.
func (h *hub) readSoon() string {
	srv, ok := h.m.Server(acme)
	if !ok {
		return "not served"
	}
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(context.Background(), st, nil)
	h.must(err)
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(context.Background(), ct, nil)
	if err != nil { // the server was stopped in between
		_ = ss.Close()
		return err.Error()
	}
	defer func() { _ = cs.Close(); _ = ss.Wait() }()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "read_log_chunk", Arguments: obj{"sourceId": "app"}})
	if err != nil {
		return err.Error()
	}
	return res.Content[0].(*mcp.TextContent).Text
}

// closedUntil reads the source again and again until done.
func (h *hub) closedUntil(done chan error) {
	h.t.Helper()
	for {
		if got := h.readSoon(); strings.Contains(got, "line of") {
			h.t.Fatal("read with the revoked grant: ", got)
		}
		select {
		case err := <-done:
			h.must(err)
			if got := h.read(acme, "app"); !strings.Contains(got, "unknown source") {
				h.t.Error(got)
			}
			return
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func TestRevokeDuringRebuild(t *testing.T) {
	h := newHub(t)
	h.add(acme, "app")
	h.config(acme, h.withPlugins(acme, obj{"name": "stop", "instances": 1}, slowPlugin(1)))
	h.plugin(acme, "stop", `return { api_version = 1, setup = function()
  mcp.on("shutdown", function() while true do end end)
end }`)
	h.plugin(acme, "loop", `return { api_version = 1 }`)
	h.must(h.m.Refresh(acme))
	h.plugin(acme, "loop", loopPlugin)
	rebuilt := make(chan error, 1)
	go func() { rebuilt <- h.m.Rebuild(acme) }()
	h.loading()
	h.grant(acme)
	done := h.refreshing()
	h.eventually("Refresh to wait", func() bool { return waitsForLock("(*Manager).change") })
	h.closedUntil(done)
	select {
	case <-rebuilt:
		t.Error("Refresh waited for the old server to stop")
	default:
		h.must(<-rebuilt)
	}
}

// stallLog holds up the first message that contains text.
type stallLog struct {
	*memLog
	text string
	once sync.Once
	stop chan struct{}
}

func (l *stallLog) Info(m string) {
	if strings.Contains(m, l.text) {
		l.once.Do(func() { <-l.stop })
	}
	l.memLog.Info(m)
}

func TestRevokeDuringFirstLoad(t *testing.T) {
	h := newHub(t)
	h.add(acme, "app")
	h.config(acme, h.withPlugins(acme, slowPlugin(1)))
	h.plugin(acme, "loop", loopPlugin)
	// Written right after the server became visible, with the project locked.
	log := &stallLog{memLog: h.log, text: "serving=true", stop: make(chan struct{})}
	goOn := sync.OnceFunc(func() { close(log.stop) })
	defer goOn()
	h.m.log = log
	first := h.refreshing()
	h.loading()
	h.grant(acme)
	done := h.refreshing()
	h.eventually("Refresh to wait", func() bool { return waitsForLock("(*Manager).change") })
	h.eventually("the first server", func() bool { _, ok := h.m.Server(acme); return ok })
	for range 3 {
		if got := h.readSoon(); strings.Contains(got, "line of") {
			t.Fatal("read with the revoked grant: ", got)
		}
	}
	goOn()
	h.closedUntil(done)
	h.must(<-first)
}

// Another process changes the store while a plugin loads for a long time.
func TestPollWatchesBusyProject(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		t.Run(map[bool]string{false: "revoked", true: "deleted"}[deleted], func(t *testing.T) {
			h := newHub(t)
			h.add(acme, "app")
			h.must(h.m.Refresh(acme))
			running := h.follow(acme, "app")
			h.plugin(acme, "loop", loopPlugin)
			h.config(acme, h.withPlugins(acme, obj{"name": "loop"}))
			busy := h.refreshing()
			h.loading()
			h.run()
			h.ticks(3)
			if got := h.read(acme, "app"); !strings.Contains(got, "line of") {
				t.Fatal("unchanged grants stopped the source:", got)
			}
			if deleted {
				h.must(h.st.DeleteProject(acme))
			} else {
				h.grant(acme)
			}
			h.ends(running)
			if got := h.readSoon(); strings.Contains(got, "line of") {
				t.Error(got)
			}
			if !deleted {
				return
			}
			h.eventually("the stop", func() bool { _, ok := h.m.Server(acme); return !ok })
			select {
			case err := <-busy:
				if err != store.ErrNotFound {
					t.Error(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the plugin of a deleted project still loads")
			}
			// The project can come back.
			h.config(acme, h.sources(acme, "app"))
			h.must(h.st.CreateProject(store.Project{ID: acme, GroupID: "all", Name: "A"}))
			h.grant(acme, h.logs(acme))
			h.eventually("the new project", func() bool { return h.m.Status(acme).OK })
			eq(t, h.list(acme), []string{"app"})
		})
	}
}

// A read that cannot be cancelled must not deliver what it finds after a pause.
func TestGateDropsLateResult(t *testing.T) {
	for _, late := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		g := newGate(ctx)
		started, finish := make(chan struct{}), make(chan struct{})
		h := g.middleware(func(context.Context, string, mcp.Request) (mcp.Result, error) {
			close(started)
			<-finish
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "secret"}}}, nil
		})
		got := make(chan *mcp.CallToolResult, 1)
		go func() {
			res, _ := h(context.Background(), "tools/call", nil)
			got <- res.(*mcp.CallToolResult)
		}()
		<-started
		if late {
			g.pause()
			g.resume()
		}
		close(finish)
		res := <-got
		if text := res.Content[0].(*mcp.TextContent).Text; res.IsError != late || strings.Contains(text, "secret") == late {
			t.Errorf("late=%v: %v %q", late, res.IsError, text)
		}
	}
}

func TestPluginLoadErrors(t *testing.T) {
	h := newHub(t)
	h.add(acme, "app")
	h.config(acme, h.withPlugins(acme,
		obj{"name": "quotes", "opts": obj{"key": "topsecret"}}, obj{"name": "version"}, obj{"name": "syntax"},
		obj{"name": "missing"}, slowPlugin(1),
		obj{"name": "tree"}, obj{"name": "sametree"}, obj{"name": "sametool"}, obj{"name": "sameown"}, obj{"name": "builtin"}))
	const register = `mcp.source.register{ id = "%s", children = function() end, read = function() end } mcp.tool.register{ name = "%s", handler = function() end }`
	for name, ids := range map[string][2]string{"tree": {"tree", "ask"}, "sametree": {"tree", "other"}, "sametool": {"another", "ask"}, "sameown": {"app", "other"}, "builtin": {"another", "list_logs"}} {
		h.plugin(acme, name, `return { api_version = 1, setup = function(o) `+fmt.Sprintf(register, ids[0], ids[1])+` end }`)
	}
	h.plugin(acme, "quotes", `return { api_version = 1, setup = function(o) error("bad key " .. o.key) end }`)
	h.plugin(acme, "version", `return { api_version = "topsecret" }`)
	h.plugin(acme, "syntax", `return topsecret topsecret`)
	h.plugin(acme, "loop", loopPlugin)
	h.must(h.m.Refresh(acme))
	text := h.log.text()
	for _, bad := range []string{"topsecret", filepath.Dir(h.data)} {
		if strings.Contains(text, bad) {
			t.Errorf("%q in the log:\n%s", bad, text)
		}
	}
	general := "A plugin betöltése hibával leállt."
	issues := h.m.Status(acme).Issues
	for i := range issues {
		issues[i].Msg = lang.Pick(lang.Hungarian, issues[i].Msg)
	}
	eq(t, issues, []Issue{
		{"plugin", "quotes", general},
		{"plugin", "version", "A plugin api_version értéke nem támogatott."},
		{"plugin", "syntax", general},
		{"plugin", "missing", "A plugin fájlja nem található a plugins mappában."},
		{"plugin", "loop", "A plugin betöltése túllépte az időkorlátot."},
		{"plugin", "sametree", "Foglalt forrásazonosító: tree. Ezt már egy másik plugin használja: tree."},
		{"plugin", "sametool", "Foglalt toolnév: ask. Ezt már egy másik plugin használja: tree."},
		{"plugin", "sameown", "Foglalt forrásazonosító: app. A projektnek már van ilyen azonosítójú saját forrása, és az kikapcsolva is foglalja."},
		{"plugin", "builtin", "Foglalt toolnév: list_logs. Ez a hub egyik beépített toolja."},
	})
	for _, want := range []string{
		"plugin quotes: load failed | failed in the plugin's code or while reading it",
		"plugin version: load failed | unsupported api_version",
		"plugin missing: load failed | plugin file not found",
		"plugin loop: load failed | timed out",
		`plugin sametree: load failed | the source id "tree" is taken by the plugin tree`,
		`plugin sametool: load failed | the tool name "ask" is taken by the plugin tree`,
		`plugin sameown: load failed | the source id "app" is taken by a source of the project`,
		`plugin builtin: load failed | the tool name "list_logs" is taken by a built-in tool`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in\n%s", want, text)
		}
	}
}
