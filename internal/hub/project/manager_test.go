package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
	"github.com/skromesch/mcplogview-go/internal/serverlog"
)

// The mux folder depends on the id only: keep clear of a running hub.
var acme, globex = fmt.Sprintf("acme-%d", os.Getpid()), fmt.Sprintf("globex-%d", os.Getpid())

// flakyStore is a store that can be made to fail.
type flakyStore struct {
	*store.Store
	down, noDelete atomic.Bool
	polls          atomic.Int64
}

var errDown = errors.New("disk I/O error in /srv/hub.db")

func (f *flakyStore) Projects() ([]store.Project, error) {
	f.polls.Add(1)
	if f.down.Load() {
		return nil, errDown
	}
	return f.Store.Projects()
}

func (f *flakyStore) Project(id string) (store.Project, error) {
	if f.down.Load() {
		return store.Project{}, errDown
	}
	return f.Store.Project(id)
}

func (f *flakyStore) Grants(id string) (store.Grants, error) {
	if f.down.Load() {
		return store.Grants{}, errDown
	}
	return f.Store.Grants(id)
}

func (f *flakyStore) DeleteProject(id string) error {
	if f.down.Load() || f.noDelete.Load() {
		return errDown
	}
	return f.Store.DeleteProject(id)
}

// hub is a manager on a data folder with a granted log folder per project.
type hub struct {
	*env
	data string
	st   *flakyStore
	m    *Manager
	log  *memLog
}

func newHub(t *testing.T) *hub {
	t.Helper()
	base := t.TempDir()
	h := &hub{env: &env{t: t, secret: filepath.Join(base, "secret")}, data: filepath.Join(base, "data"), log: &memLog{}}
	st, err := store.Open(filepath.Join(h.data, "hub.db"), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateGroup(store.Group{ID: "all", Name: "All"}); err != nil {
		t.Fatal(err)
	}
	h.st = &flakyStore{Store: st}
	h.m = NewManager(h.data, st, h.log)
	h.m.st, h.m.poll = h.st, 20*time.Millisecond
	t.Cleanup(func() { h.m.Close(); st.Close() })
	return h
}

func (h *hub) run() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); h.m.Run(ctx) }()
	h.t.Cleanup(func() { cancel(); <-done })
}

func (h *hub) root(id string) string { return filepath.Join(h.data, "projects", id) }
func (h *hub) config(id, cfg string) { h.write(filepath.Join(h.root(id), "mcplogview.json"), cfg) }
func (h *hub) plugin(id, name, s string) {
	h.write(filepath.Join(h.root(id), "plugins", name+".lua"), s)
}
func (h *hub) logs(id string) string { return filepath.Join(filepath.Dir(h.data), "logs", id) }

// add puts a project with a granted log folder into the database.
func (h *hub) add(id string, sources ...string) {
	h.t.Helper()
	for _, s := range sources {
		h.write(filepath.Join(h.logs(id), s+".log"), "line of "+id+"\n")
	}
	h.must(h.st.CreateProject(store.Project{ID: id, GroupID: "all", Name: id}))
	h.grant(id, h.logs(id))
	h.config(id, h.sources(id, sources...))
}

func (h *hub) grant(id string, roots ...string) {
	h.t.Helper()
	h.must(h.st.SetGrants(id, store.Grants{Roots: roots}))
}

func (h *hub) sources(id string, names ...string) string {
	list := []obj{}
	for _, n := range names {
		list = append(list, obj{"type": "local", "id": n, "label": n, "path": filepath.Join(h.logs(id), n+".log")})
	}
	return mustJSON(h.t, obj{"sources": list})
}

func (h *hub) must(err error) {
	h.t.Helper()
	if err != nil {
		h.t.Fatal(err)
	}
}

func (h *hub) eventually(what string, cond func() bool) {
	h.t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	h.t.Fatal("timed out waiting for: ", what)
}

// ticks waits until n more polls have started.
func (h *hub) ticks(n int64) {
	h.t.Helper()
	from := h.st.polls.Load()
	h.eventually("polls", func() bool { return h.st.polls.Load() >= from+n })
}

func (h *hub) client(id string) *mcp.ClientSession {
	h.t.Helper()
	srv, ok := h.m.Server(id)
	if !ok {
		h.t.Fatalf("%s is not served: %+v", id, h.m.Status(id))
	}
	return h.connect(srv)
}

func (h *hub) connect(srv *mcp.Server) *mcp.ClientSession {
	h.t.Helper()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(context.Background(), st, nil)
	h.must(err)
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(context.Background(), ct, nil)
	h.must(err)
	h.t.Cleanup(func() { _ = cs.Close(); _ = ss.Wait() })
	return cs
}

func call(cs *mcp.ClientSession, tool string, args obj) string {
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return "rpc error: " + err.Error()
	}
	return res.Content[0].(*mcp.TextContent).Text
}

func (h *hub) read(id, source string) string {
	h.t.Helper()
	return call(h.client(id), "read_log_chunk", obj{"sourceId": source})
}

func (h *hub) list(id string) []string {
	h.t.Helper()
	var v struct{ Logs []struct{ ID string } }
	h.must(json.Unmarshal([]byte(call(h.client(id), "list_logs", nil)), &v))
	out := []string{}
	for _, l := range v.Logs {
		out = append(out, l.ID)
	}
	return out
}

// follow starts a follow_log that finds nothing and returns once it runs.
func (h *hub) follow(id, source string) (result chan string) {
	h.t.Helper()
	cs := h.client(id)
	var c struct{ Cursor string }
	h.must(json.Unmarshal([]byte(call(cs, "read_log_chunk", obj{"sourceId": source})), &c))
	h.m.mu.Lock()
	g := h.m.entries[id].live.gate
	h.m.mu.Unlock()
	result = make(chan string, 1)
	go func() {
		result <- call(cs, "follow_log", obj{"sourceId": source, "cursor": c.Cursor, "timeoutMs": 30000})
	}()
	h.eventually("the call to run", func() bool { g.mu.Lock(); defer g.mu.Unlock(); return g.running > 0 })
	return result
}

func (h *hub) ends(result chan string) string {
	h.t.Helper()
	select {
	case r := <-result:
		return r
	case <-time.After(time.Second):
		h.t.Fatal("the running call did not end within 1 s")
		return ""
	}
}

const echoPlugin = `return { api_version = 1, setup = function()
  mcp.tool.register{ name = "%s", handler = function() return { v = "%s" } end }
end }`

const loopPlugin = `return { api_version = 1, setup = function() while true do end end }`

func pluginCfg(name string) string {
	return `{"sources": [], "plugins": [{"name": "` + name + `", "instances": 1}]}`
}

func TestProjectsAreSeparate(t *testing.T) {
	h := newHub(t)
	h.add(acme, "app")
	h.add(globex, "app")
	h.config(globex, strings.TrimSuffix(h.sources(globex, "app"), "}")+`, "plugins": [{"name": "echo"}]}`)
	h.plugin(globex, "echo", fmt.Sprintf(echoPlugin, "globex_echo", "1"))
	h.run()
	h.eventually("both projects", func() bool { return h.m.Status(acme).OK && h.m.Status(globex).OK })

	for _, id := range []string{acme, globex} {
		if got := h.read(id, "app"); !strings.Contains(got, "line of "+id) {
			t.Errorf("%s reads %s", id, got)
		}
	}
	tools := func(id string) (names []string) {
		res, err := h.client(id).ListTools(context.Background(), nil)
		h.must(err)
		for _, tl := range res.Tools {
			names = append(names, tl.Name)
		}
		return names
	}
	if slices.Contains(tools(acme), "globex_echo") || !slices.Contains(tools(globex), "globex_echo") {
		t.Errorf("tools: %v, %v", tools(acme), tools(globex))
	}
	eq(t, h.m.Status(globex), Status{OK: true, Issues: []Issue{}, Sources: 1, Plugins: 1})
}

func TestSourceWithIssue(t *testing.T) {
	h := newHub(t)
	h.add(acme, "app")
	h.write(filepath.Join(h.secret, "bad.log"), "x\n")
	h.config(acme, mustJSON(t, obj{"sources": []obj{
		{"type": "local", "id": "bad", "label": "Bad", "path": filepath.Join(h.secret, "bad.log")},
		{"type": "local", "id": "app", "label": "App", "path": filepath.Join(h.logs(acme), "app.log")},
	}, "plugins": []obj{{"name": "gone"}}}))
	h.must(h.m.Refresh(acme))
	eq(t, h.list(acme), []string{"app"})
	st := h.m.Status(acme)
	if !st.OK || st.Sources != 1 || st.Plugins != 0 || len(st.Issues) != 2 || st.Issues[0].ID != "bad" || st.Issues[1].ID != "gone" {
		t.Errorf("%+v", st)
	}
	for _, i := range st.Issues {
		h.noPath(i.Msg)
	}
}

func TestBrokenConfig(t *testing.T) {
	h := newHub(t)
	h.add(acme, "app")
	h.add(globex, "app")
	h.config(globex, "{")
	h.run()
	h.eventually("start", func() bool { return h.m.Status(acme).OK && h.m.Status(globex).Error != "" })
	if _, ok := h.m.Server(globex); ok || h.m.Status(globex).OK {
		t.Error("broken at start, but served")
	}
	h.noPath(h.m.Status(globex).Error)

	h.config(acme, `{"sources": [`)
	h.eventually("the error", func() bool { return h.m.Status(acme).Error != "" })
	if st := h.m.Status(acme); st.OK || st.Sources != 1 {
		t.Errorf("%+v", st)
	}
	if got := h.read(acme, "app"); !strings.Contains(got, "line of") {
		t.Error(got)
	}

	h.write(filepath.Join(h.logs(acme), "new.log"), "x\n")
	h.config(acme, h.sources(acme, "new"))
	h.config(globex, h.sources(globex, "app"))
	h.eventually("recovery", func() bool { return h.m.Status(acme).OK && h.m.Status(globex).OK })
	eq(t, h.list(acme), []string{"new"})
}

func TestEmptyProject(t *testing.T) {
	h := newHub(t)
	h.must(h.st.CreateProject(store.Project{ID: acme, GroupID: "all", Name: "A"}))
	h.must(h.m.Refresh(acme))
	eq(t, h.m.Status(acme), Status{OK: true, Issues: []Issue{}})
	eq(t, h.list(acme), []string{})
}

func TestGrantRevokedStopsSource(t *testing.T) {
	for _, broken := range []bool{false, true} {
		t.Run(fmt.Sprint("broken=", broken), func(t *testing.T) {
			h := newHub(t)
			h.add(acme, "app")
			h.must(h.m.Refresh(acme))
			running := h.follow(acme, "app")
			if broken {
				h.config(acme, "{")
			}
			h.grant(acme)
			h.must(h.m.Refresh(acme))
			h.ends(running)
			if got := h.read(acme, "app"); !strings.Contains(got, "unknown source") {
				t.Error(got)
			}
			if st := h.m.Status(acme); st.OK == broken || len(st.Issues) != 1 {
				t.Errorf("%+v", st)
			}
			// The raw input is kept, so the source returns with the grant.
			h.grant(acme, h.logs(acme))
			h.must(h.m.Refresh(acme))
			eq(t, h.list(acme), []string{"app"})
		})
	}
}

// While plugins reload, the old sources must not be readable any more.
func TestRevokeDoesNotWaitForPlugins(t *testing.T) {
	h := newHub(t)
	h.add(acme, "app")
	h.must(h.m.Refresh(acme))
	cs, running := h.client(acme), h.follow(acme, "app")
	h.plugin(acme, "loop", loopPlugin)
	h.config(acme, strings.TrimSuffix(h.sources(acme, "app"), "}")+`, "plugins": [{"name": "loop"}]}`)
	h.grant(acme)
	go h.m.Refresh(acme)
	h.ends(running)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "read_log_chunk", Arguments: obj{"sourceId": "app"}})
	if err == nil {
		t.Errorf("answered during the change: %v", res.Content)
	}
}

// The same when the project is busy with an earlier change.
func TestRevokeDuringSlowChange(t *testing.T) {
	h := newHub(t)
	h.add(acme, "app")
	h.must(h.m.Refresh(acme))
	cs, running := h.client(acme), h.follow(acme, "app")
	h.plugin(acme, "loop", loopPlugin)
	h.config(acme, strings.TrimSuffix(h.sources(acme, "app"), "}")+`, "plugins": [{"name": "loop"}]}`)
	go h.m.Refresh(acme)
	h.eventually("the plugin to load", func() bool { return inStack("plugin.(*Host).load(") })
	if got := call(cs, "read_log_chunk", obj{"sourceId": "app"}); !strings.Contains(got, "line of") {
		t.Fatal("adding a plugin must not stop the sources:", got)
	}
	h.grant(acme)
	go h.m.Refresh(acme)
	h.ends(running)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "read_log_chunk", Arguments: obj{"sourceId": "app"}})
	if err == nil {
		t.Errorf("answered during the change: %v", res.Content)
	}
}

func TestStoreFailure(t *testing.T) {
	h := newHub(t)
	h.add(acme, "app")
	h.run()
	h.eventually("start", func() bool { return h.m.Status(acme).OK })

	h.st.down.Store(true)
	h.ticks(3)
	if got := h.read(acme, "app"); !strings.Contains(got, "line of") {
		t.Error("a failing poll dropped the source:", got)
	}
	err := h.m.Refresh(acme)
	if !errors.Is(err, errDown) {
		t.Errorf("Refresh: %v", err)
	}
	h.noPath(err.Error())
	h.ticks(3)
	eq(t, h.list(acme), []string{})
	if st := h.m.Status(acme); st.OK || st.Error == "" {
		t.Errorf("%+v", st)
	}
	if err := h.m.Rebuild(acme); !errors.Is(err, errDown) {
		t.Errorf("Rebuild: %v", err)
	}
	h.st.down.Store(false)
	h.eventually("recovery", func() bool { return h.m.Status(acme).OK })
	eq(t, h.list(acme), []string{"app"})
}

func TestUnknownProject(t *testing.T) {
	h := newHub(t)
	h.must(os.MkdirAll(h.root("loose"), 0o700))
	for _, id := range []string{"loose", "nope", "../x", "", "A"} {
		_, perr := h.m.Paths(id)
		for _, err := range []error{h.m.Refresh(id), h.m.Rebuild(id), h.m.Delete(id), perr} {
			if !errors.Is(err, store.ErrNotFound) {
				t.Errorf("%q: %v", id, err)
			}
		}
		if _, ok := h.m.Server(id); ok || h.m.Status(id).OK {
			t.Errorf("%q served", id)
		}
	}
	if _, err := os.Stat(h.root("loose")); err != nil {
		t.Error("an unlisted folder was deleted")
	}
	if len(h.m.entries) != 0 {
		t.Errorf("%d entries left", len(h.m.entries))
	}
}

func TestRebuild(t *testing.T) {
	h := newHub(t)
	h.add(acme, "app")
	h.config(acme, strings.TrimSuffix(h.sources(acme, "app"), "}")+`, "plugins": [{"name": "echo"}]}`)
	h.plugin(acme, "echo", fmt.Sprintf(echoPlugin, "echo", "one"))
	h.must(h.m.Refresh(acme))
	old, _ := h.m.Server(acme)
	running := h.follow(acme, "app")
	h.plugin(acme, "echo", fmt.Sprintf(echoPlugin, "echo", "two"))
	h.must(h.m.Refresh(acme))
	if s, _ := h.m.Server(acme); s != old {
		t.Error("Refresh replaced the server")
	}
	h.must(h.m.Rebuild(acme))
	h.ends(running)
	if s, _ := h.m.Server(acme); s == old {
		t.Error("the server is the old one")
	}
	if got := call(h.client(acme), "echo", nil); !strings.Contains(got, "two") {
		t.Error(got)
	}
}

func TestSlowProjectBlocksNobody(t *testing.T) {
	h := newHub(t)
	h.add(acme, "app")
	h.config(acme, pluginCfg("loop"))
	h.plugin(acme, "loop", loopPlugin)
	h.add(globex, "app")
	h.run()
	h.eventually("the other project", func() bool { return h.m.Status(globex).OK })
	h.must(h.m.Refresh(globex))
	if _, ok := h.m.Server(acme); ok || h.m.Status(acme).OK {
		t.Error("served while its plugin still loads")
	}
	start := time.Now()
	h.must(h.m.Delete(acme))
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("Delete took %s", d)
	}
}

func TestOnServer(t *testing.T) {
	h := newHub(t)
	h.add(acme, "app")
	h.add(globex, "app")
	h.must(h.m.Refresh(acme))
	seen := map[string][]*mcp.Server{}
	h.m.OnServer(func(id string, s *mcp.Server) {
		if cur, ok := h.m.Server(id); id != acme && ok || len(seen[acme]) > 0 && cur == s {
			t.Errorf("%s: visible before the callback", id)
		}
		seen[id] = append(seen[id], s)
	})
	h.must(h.m.Refresh(globex))
	h.must(h.m.Refresh(globex))
	h.must(h.m.Rebuild(acme))
	a, _ := h.m.Server(acme)
	g, _ := h.m.Server(globex)
	if len(seen[acme]) != 2 || seen[acme][1] != a || !slices.Equal(seen[globex], []*mcp.Server{g}) {
		t.Errorf("%v", seen)
	}
}

// inStack reports whether a goroutine runs fn.
func inStack(fn string) bool {
	buf := make([]byte, 1<<20)
	return strings.Contains(string(buf[:runtime.Stack(buf, true)]), fn)
}

// goroutines counts the ones running this program's code besides the tests.
func goroutines() (n int) {
	buf := make([]byte, 1<<20)
	for g := range strings.SplitSeq(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
		if strings.Contains(g, "mcplogview-go/internal/") && !strings.Contains(g, "testing.tRunner(") {
			n++
		}
	}
	return n
}

func TestClose(t *testing.T) {
	h := newHub(t)
	h.add(acme, "app")
	h.add(globex, "app")
	h.config(globex, pluginCfg("loop"))
	h.plugin(globex, "loop", loopPlugin)
	done := make(chan struct{})
	go func() { defer close(done); h.m.Run(context.Background()) }()
	h.eventually("start", func() bool { return h.m.Status(acme).OK })
	cs, running := h.client(acme), h.follow(acme, "app")
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(h.m.Close)
	}
	h.ends(running)
	wg.Wait()
	h.m.Close()
	<-done
	_ = cs.Close()
	h.eventually("the goroutines to end", func() bool { return goroutines() == 0 })
	if _, ok := h.m.Server(acme); ok {
		t.Error("served after Close")
	}
	for _, err := range []error{h.m.Refresh(acme), h.m.Rebuild(acme), h.m.Delete(acme), h.m.Create(store.Project{ID: "new", GroupID: "all", Name: "N"})} {
		if err == nil {
			t.Error("no error after Close")
		}
	}
	if _, err := os.Stat(h.root(acme)); err != nil {
		t.Error(err)
	}
}

func TestRunEndsWithContext(t *testing.T) {
	h := newHub(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); h.m.Run(ctx) }()
	h.ticks(2)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
}

// Everything at once: the end state must match the register.
func TestConcurrentChanges(t *testing.T) {
	h := newHub(t)
	h.run()
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			for range 8 {
				switch i {
				case 0:
					if err := h.m.Create(store.Project{ID: acme, GroupID: "all", Name: "A"}); err != nil && !errors.Is(err, store.ErrExists) {
						t.Error("create:", err)
					}
				case 1:
					if err := h.m.Delete(acme); err != nil && !errors.Is(err, store.ErrNotFound) {
						t.Error("delete:", err)
					}
				case 2:
					if err := h.m.Refresh(acme); err != nil && !errors.Is(err, store.ErrNotFound) {
						t.Error("refresh:", err)
					}
				case 3:
					if err := h.m.Rebuild(acme); err != nil && !errors.Is(err, store.ErrNotFound) {
						t.Error("rebuild:", err)
					}
				}
			}
		})
	}
	wg.Wait()
	if err := h.m.Create(store.Project{ID: acme, GroupID: "all", Name: "A"}); err != nil && !errors.Is(err, store.ErrExists) {
		t.Fatal(err)
	}
	h.eventually("the project", func() bool { return h.m.Status(acme).OK })
	h.must(h.m.Delete(acme))
	h.ticks(2)
	if _, err := os.Lstat(h.root(acme)); !errors.Is(err, os.ErrNotExist) {
		t.Error(err)
	}
}

func TestRuntimeOptions(t *testing.T) {
	o := runtimeOptions(context.Background())
	if o.DefaultInstances != 4 || o.BusyWait != 30*time.Second || o.LoadContext == nil {
		t.Errorf("%+v", o)
	}
	s := newServing(t.Context(), config.Defaults(), serverlog.Noop(), nil)
	defer s.close()
	if s.rt.MinRemotePoll != time.Second {
		t.Errorf("remote hosts are polled every %v", s.rt.MinRemotePoll)
	}
	if m := NewManager(t.TempDir(), nil, serverlog.Noop()); m.poll != 2*time.Second {
		t.Error(m.poll)
	}
}

func TestHubLogIsClean(t *testing.T) {
	h := newHub(t)
	h.add(acme, "app")
	h.config(acme, strings.TrimSuffix(h.sources(acme, "app"), "}")+`, "plugins": [{"name": "chatty", "instances": 1}]}`)
	h.plugin(acme, "chatty", `return { api_version = 1, setup = function()
  mcp.tool.register{ name = "chat", params = { q = { type = "string" } }, handler = function(a)
    mcp.log.info("asked " .. a.q) mcp.log.error("asked " .. a.q) error("failed on " .. a.q) end }
  mcp.on("before_tool", function(e) error("hook " .. e.args) end)
end }`)
	h.must(h.m.Refresh(acme))
	if got := call(h.client(acme), "chat", obj{"q": "topsecret"}); !strings.Contains(got, "topsecret") {
		t.Fatal("the caller sees the error:", got)
	}
	call(h.client(acme), "read_log_chunk", obj{"sourceId": "topsecret"})
	h.read(acme, "app")
	h.m.Close()
	text := h.log.text()
	for _, bad := range []string{"topsecret", "line of", filepath.Dir(h.data)} {
		if strings.Contains(text, bad) {
			t.Errorf("%q in the log:\n%s", bad, text)
		}
	}
	if !strings.Contains(text, "project="+acme+" tool=chat failed plugin=chatty | failed") {
		t.Errorf("log:\n%s", text)
	}
}

func TestNarrowed(t *testing.T) {
	h := newHub(t)
	h.add(acme, "app", "web")
	p := Paths{Root: h.root(acme)}
	g := store.Grants{Roots: []string{h.logs(acme)}}
	cfg := func(raw string) config.Config {
		out, _, err := check(p, g, []byte(raw))
		h.must(err)
		return out
	}
	both, one := cfg(h.sources(acme, "app", "web")), cfg(h.sources(acme, "app"))
	relabeled := cfg(strings.Replace(h.sources(acme, "app"), `"label":"app"`, `"label":"App"`, 1))
	if reflect.DeepEqual(one, relabeled) {
		t.Fatal("the label did not change")
	}
	eq(t, []bool{narrowed(both, one), narrowed(one, both), narrowed(one, relabeled), narrowed(one, one)}, []bool{true, false, false, false})
}

// Plugins tells nothing while something is taken away, as list_logs then waits.
func TestPluginsOfAProject(t *testing.T) {
	h := newHub(t)
	if _, ok := h.m.Plugins(acme); ok {
		t.Error("an unknown project has plugins")
	}
	h.add(acme, "app")
	h.plugin(acme, "tree", `return { api_version = 1, setup = function()
  mcp.source.register{ id = "tree", children = function() return {} end, read = function() return { lines = {} } end }
end }`)
	h.plugin(acme, "quiet", `return { api_version = 1 }`)
	h.config(acme, `{"plugins":[{"name":"tree"},{"name":"quiet"},{"name":"lost"}]}`)
	h.must(h.m.Refresh(acme))
	r, ok := h.m.Plugins(acme)
	if !ok || !slices.Equal(r.Plugins, []string{"tree", "quiet"}) || len(r.Roots) != 1 {
		t.Errorf("%t %+v", ok, r)
	}
	if st := h.m.Status(acme); st.Sources != 0 || st.Plugins != 2 || st.Givers != 1 {
		t.Errorf("%+v", st)
	}

	e := h.m.entries[acme]
	h.m.mu.Lock()
	e.hold()
	h.m.mu.Unlock()
	if r, ok := h.m.Plugins(acme); ok || len(r.Roots) != 0 {
		t.Errorf("while the project is held: %+v", r)
	}
	h.m.mu.Lock()
	e.release()
	h.m.mu.Unlock()
	if _, ok := h.m.Plugins(acme); !ok {
		t.Error("nothing after the release")
	}

	h.config(acme, `{"plugins":[{"name":"tree","enabled":false},{"name":"quiet"}]}`)
	h.must(h.m.Refresh(acme))
	if r, ok := h.m.Plugins(acme); !ok || len(r.Roots) != 0 || h.m.Status(acme).Givers != 0 {
		t.Errorf("after switching it off: %t %+v", ok, r)
	}
}
