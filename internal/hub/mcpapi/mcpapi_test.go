package mcpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/skromesch/mcplogview-go/internal/hub/access"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

const (
	mcp2    = "2026-07-28"
	mcp1    = "2025-11-25"
	logLine = "payment of order 4711 failed"
)

type obj = map[string]any

type testLog struct {
	mu   sync.Mutex
	text strings.Builder
}

func (l *testLog) Info(m string)             { l.mu.Lock(); defer l.mu.Unlock(); l.text.WriteString(m + "\n") }
func (l *testLog) Error(m string, err error) { l.Info(fmt.Sprint(m, " | ", err)) }
func (l *testLog) Close()                    {}
func (l *testLog) String() string            { l.mu.Lock(); defer l.mu.Unlock(); return l.text.String() }

// hub serves the projects acme and globex. Both have the source app and the
// plugin tools: the source and tool are named after the project.
type hub struct {
	t       *testing.T
	st      *store.Store
	m       *project.Manager
	h       *handler
	log     *testLog
	url     string
	logs    string
	refused atomic.Value // user id that accepts turns down
	checks  atomic.Int64 // calls of accepts
	now     atomic.Int64 // added to the clock, in ns
}

const pluginCode = `return { api_version = 1, setup = function(cfg)
  mcp.tool.register{ name = "%[1]s_echo", handler = function(a) return { q = a.q } end }
  mcp.tool.register{ name = "%[1]s_fail", handler = function(a) error("broken") end }
  mcp.tool.register{ name = "%[1]s_wait", handler = function(a)
    while mcp.fs.read(cfg.gate, 0, 1).size == 0 do end
    return { v = "done" }
  end }
  mcp.source.register{ id = "%[1]s-tree", label = "Tree",
    children = function(path) return { { name = "part", label = "Part", leaf = true } } end,
    read = function(path, cursor, max) return { lines = { "tree line" }, cursor = "1", eof = true } end }
end }`

func newHub(t *testing.T) *hub {
	t.Helper()
	base := t.TempDir()
	h := &hub{t: t, log: &testLog{}, logs: filepath.Join(base, "logs")}
	h.refused.Store("")
	data := filepath.Join(base, "data")
	var err error
	h.st, err = store.Open(filepath.Join(data, "hub.db"), func() time.Time { return time.Now().Add(time.Duration(h.now.Load())) })
	h.must(err)
	t.Cleanup(func() { h.st.Close() })
	h.must(h.st.CreateGroup(store.Group{ID: "all", Name: "All"}))
	h.m = project.NewManager(data, h.st, h.log)
	t.Cleanup(h.m.Close)
	accepts := func(u store.User) bool { h.checks.Add(1); return u.ID != h.refused.Load() }
	for i, id := range []string{"acme", "globex"} {
		dir := filepath.Join(h.logs, id)
		h.write(filepath.Join(dir, "app.log"), logLine+" in "+id+"\n")
		h.write(filepath.Join(dir, "gate"), "")
		h.must(h.st.CreateProject(store.Project{ID: id, GroupID: "all", Name: id}))
		h.must(h.st.SetGrants(id, store.Grants{Roots: []string{dir}}))
		root := filepath.Join(data, "projects", id)
		h.write(filepath.Join(root, "plugins", "kit.lua"), fmt.Sprintf(pluginCode, id))
		cfg, err := json.Marshal(obj{
			"sources": []obj{{"type": "local", "id": "app", "label": "App", "path": filepath.Join(dir, "app.log")}},
			"plugins": []obj{{"name": "kit", "allow": []string{"fs"}, "fs": obj{"roots": []string{dir}},
				"opts": obj{"gate": filepath.Join(dir, "gate")}, "timeoutSeconds": 60}},
		})
		h.must(err)
		h.write(filepath.Join(root, "mcplogview.json"), string(cfg))
		if i == 1 { // one server exists before New, one comes later
			h.h = New(h.st, h.m, accepts, h.log).(*handler)
		}
		h.must(h.m.Refresh(id))
		if st := h.m.Status(id); !st.OK || st.Plugins != 1 || len(st.Issues) > 0 {
			t.Fatalf("%s: %+v", id, st)
		}
	}
	h.h.recheck = 20 * time.Millisecond
	srv := httptest.NewServer(h.h)
	t.Cleanup(srv.Close)
	h.url = srv.URL
	return h
}

func (h *hub) must(err error) {
	h.t.Helper()
	if err != nil {
		h.t.Fatal(err)
	}
}

func (h *hub) write(path, text string) {
	h.t.Helper()
	h.must(os.MkdirAll(filepath.Dir(path), 0o700))
	h.must(os.WriteFile(path, []byte(text), 0o600))
}

func (h *hub) eventually(what string, cond func() bool) {
	h.t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		if cond() {
			return
		}
	}
	h.t.Fatal("timed out waiting for: ", what)
}

type person struct {
	id, email, secret string
	token             int64
}

// person signs somebody in and gives them a token and the role reader.
func (h *hub) person(name string, projects ...string) person {
	h.t.Helper()
	u, err := h.st.UpsertLogin(store.User{Provider: "corp", Issuer: "https://id.example", Subject: name,
		Email: name + "@acme.example", Name: name, EmailUsable: true})
	h.must(err)
	secret, tok, err := h.st.CreateToken(u.ID, name+"'s laptop", 30)
	h.must(err)
	for _, id := range projects {
		h.must(h.st.AddMember(store.Scope{Kind: "project", ID: id}, access.Rule{Kind: access.KindEmail, Provider: "corp", Value: u.Email, Role: access.Reader}))
	}
	return person{u.ID, u.Email, secret, tok.ID}
}

func (h *hub) dismiss(id string) {
	h.t.Helper()
	sc := store.Scope{Kind: "project", ID: id}
	ms, err := h.st.Members(sc)
	h.must(err)
	for _, m := range ms {
		h.must(h.st.DeleteMember(sc, m.ID))
	}
}

func (h *hub) endpoint(id string) string { return h.url + "/p/" + id + "/mcp" }

// request makes a POST with the headers of the version; "" leaves them out.
func (h *hub) request(id, secret, version, method, params string) *http.Request {
	h.t.Helper()
	if version == mcp2 {
		meta := `"_meta":{"io.modelcontextprotocol/protocolVersion":"` + mcp2 + `","io.modelcontextprotocol/clientCapabilities":{}}`
		if params = strings.TrimPrefix(params, "{"); params != "}" && params != "" {
			meta += ","
		} else {
			params = "}"
		}
		params = "{" + meta + params
	}
	body := `{"jsonrpc":"2.0","id":1,"method":"` + method + `"`
	if params != "" {
		body += `,"params":` + params
	}
	r, err := http.NewRequest("POST", h.endpoint(id), strings.NewReader(body+"}"))
	h.must(err)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	if secret != "" {
		r.Header.Set("Authorization", "Bearer "+secret)
	}
	if version != "" {
		r.Header.Set("Mcp-Protocol-Version", version)
	}
	if version == mcp2 {
		r.Header.Set("Mcp-Method", method)
		var p struct{ Name string }
		if json.Unmarshal([]byte(params), &p) == nil && p.Name != "" {
			r.Header.Set("Mcp-Name", p.Name)
		}
	}
	return r
}

type answer struct {
	status int
	header http.Header
	body   string
}

func (h *hub) do(r *http.Request) answer {
	h.t.Helper()
	res, err := http.DefaultClient.Do(r)
	h.must(err)
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	h.must(err)
	if v := res.Header.Get("Mcp-Session-Id"); v != "" {
		h.t.Error("the answer has a session id")
	}
	for k := range res.Header {
		if strings.HasPrefix(k, "Access-Control-") {
			h.t.Error("the answer has the CORS header ", k)
		}
	}
	return answer{res.StatusCode, res.Header, string(b)}
}

func (h *hub) call(id, secret, version, method, params string) answer {
	h.t.Helper()
	return h.do(h.request(id, secret, version, method, params))
}

type bearer string

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

func (h *hub) client(id, secret, version string) *mcp.ClientSession {
	h.t.Helper()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(context.Background(),
		&mcp.StreamableClientTransport{Endpoint: h.endpoint(id), HTTPClient: &http.Client{Transport: bearer(secret)}, MaxRetries: -1},
		&mcp.ClientSessionOptions{ProtocolVersion: version})
	h.must(err)
	h.t.Cleanup(func() { cs.Close() })
	return cs
}

type result struct {
	text  string
	isErr bool
	err   error
}

func (r result) String() string { return fmt.Sprintf("%q isError=%t err=%v", r.text, r.isErr, r.err) }

func tool(ctx context.Context, cs *mcp.ClientSession, name string, args any) result {
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return result{err: err}
	}
	return result{text: res.Content[0].(*mcp.TextContent).Text, isErr: res.IsError}
}

func (h *hub) rows() []store.AuditRow {
	h.t.Helper()
	rows, _, err := h.st.AuditLog("", 500, 0)
	h.must(err)
	slices.Reverse(rows)
	for i := range rows {
		rows[i].Time = time.Time{}
	}
	return rows
}

func (h *hub) wantRows(want ...store.AuditRow) {
	h.t.Helper()
	if got := h.rows(); !reflect.DeepEqual(got, want) {
		h.t.Errorf("audit rows:\n got %+v\nwant %+v", got, want)
	}
}

// follow starts a follow_log that finds nothing and returns once it runs.
func (h *hub) follow(ctx context.Context, cs *mcp.ClientSession) chan result {
	h.t.Helper()
	var c struct{ Cursor string }
	h.must(json.Unmarshal([]byte(tool(ctx, cs, "read_log_chunk", obj{"sourceId": "app"}).text), &c))
	done := make(chan result, 1)
	go func() {
		done <- tool(ctx, cs, "follow_log", obj{"sourceId": "app", "cursor": c.Cursor, "timeoutMs": 30000, "pollIntervalMs": 10})
	}()
	h.eventually("follow_log to run", func() bool { return strings.Contains(h.log.String(), "tool=follow_log") })
	return done
}

func soon[T any](t *testing.T, what string, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for: ", what)
		panic("unreachable")
	}
}

func TestToken(t *testing.T) {
	h := newHub(t)
	ann := h.person("ann", "acme")
	want401 := func(what string, r *http.Request) {
		t.Helper()
		a := h.do(r)
		if a.status != http.StatusUnauthorized || a.header.Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("%s: %d %q %s", what, a.status, a.header.Get("WWW-Authenticate"), a.body)
		}
	}
	list := func(id, secret string) *http.Request { return h.request(id, secret, mcp1, "tools/list", "") }
	if a := h.do(list("acme", ann.secret)); a.status != 200 || a.header.Get("WWW-Authenticate") != "" {
		t.Fatalf("valid token: %+v", a)
	}

	for _, id := range []string{"acme", "globex", "nosuch", "No%2FSuch"} {
		want401("no token for "+id, list(id, ""))
		want401("wrong token for "+id, list(id, "mlv_wrong"))
	}
	r := list("acme", "")
	session, _, err := h.st.CreateSession(ann.id)
	h.must(err)
	r.AddCookie(&http.Cookie{Name: "hub_session", Value: session})
	r.AddCookie(&http.Cookie{Name: "token", Value: ann.secret})
	want401("cookies only", r)
	r = list("acme", "")
	r.URL.RawQuery = "token=" + ann.secret + "&access_token=" + ann.secret
	want401("query only", r)
	r = list("acme", "")
	r.Header.Set("Authorization", "Basic "+ann.secret)
	want401("another scheme", r)
	want401("discover", h.request("acme", "", mcp2, "server/discover", "{}"))
	r = list("acme", "")
	r.Method, r.Body, r.ContentLength = "OPTIONS", nil, 0
	want401("preflight", r)

	h.refused.Store(ann.id)
	want401("provider gone", list("acme", ann.secret))
	h.refused.Store("")
	h.now.Store(int64(31 * 24 * time.Hour))
	want401("expired", list("acme", ann.secret))
	h.now.Store(0)
	h.must(h.st.RevokeToken(ann.token, ann.id, false))
	want401("revoked", list("acme", ann.secret))

	for _, s := range []string{ann.secret, "mlv_"} {
		if strings.Contains(h.log.String(), s) {
			t.Error("the log has a token")
		}
	}
	h.st.Close()
	if a := h.do(list("acme", ann.secret)); a.status != http.StatusServiceUnavailable {
		t.Errorf("database down: %+v", a)
	}
}

func TestNoRoleLooksLikeNoProject(t *testing.T) {
	h := newHub(t)
	ann := h.person("ann", "acme")
	h.must(h.st.CreateProject(store.Project{ID: "shop", GroupID: "all", Name: "Shop"})) // not served yet
	var first *answer
	for _, id := range []string{"globex", "nosuch", "shop", "Bad_ID", "a%2Fb", "..%2Facme", ""} {
		for _, r := range []*http.Request{
			h.request(id, ann.secret, mcp1, "tools/list", ""),
			h.request(id, ann.secret, mcp2, "server/discover", "{}"),
			h.request(id, ann.secret, "", "tools/call", `{"name":"`+strings.Repeat("x", maxBody)+`"}`),
		} {
			a := h.do(r)
			a.header.Del("Date")
			if first == nil {
				first = &a
			}
			if a.status != http.StatusNotFound || !reflect.DeepEqual(a, *first) {
				t.Errorf("%q: %+v, want %+v", id, a, *first)
			}
		}
	}
	h.wantRows()

	bob := h.person("bob", "shop")
	if a := h.call("shop", bob.secret, mcp1, "tools/list", ""); a.status != http.StatusServiceUnavailable {
		t.Errorf("not served, with a role: %+v", a)
	}
}

func TestAccessEndsBetweenCalls(t *testing.T) {
	h := newHub(t)
	ann := h.person("ann", "acme")
	list := func() int { return h.call("acme", ann.secret, mcp1, "tools/list", "").status }
	if got := list(); got != 200 {
		t.Fatal(got)
	}
	h.dismiss("acme")
	if got := list(); got != 404 {
		t.Error("removed member: ", got)
	}
	h.must(h.st.RevokeToken(ann.token, ann.id, false))
	if got := list(); got != 401 {
		t.Error("revoked token: ", got)
	}
}

func TestProtocolVersions(t *testing.T) {
	h := newHub(t)
	ann := h.person("ann", "acme", "globex")
	for asked, want := range map[string]string{"": mcp2, mcp1: mcp1} {
		cs := h.client("acme", ann.secret, asked)
		if got := cs.InitializeResult().ProtocolVersion; got != want {
			t.Errorf("asked for %q, negotiated %s", asked, got)
		}
		for name, args := range map[string]obj{
			"list_logs": nil, "get_log_skill": {"sourceId": "app"}, "read_log_chunk": {"sourceId": "app"},
			"follow_log": {"sourceId": "app", "timeoutMs": 1},
		} {
			if r := tool(context.Background(), cs, name, args); r.err != nil || r.isErr {
				t.Errorf("%s with %s: %v", name, want, r)
			}
		}
	}
	// The same source id in two projects: the URL decides.
	for _, id := range []string{"acme", "globex"} {
		if r := tool(context.Background(), h.client(id, ann.secret, ""), "read_log_chunk", obj{"sourceId": "app"}); !strings.Contains(r.text, "in "+id) {
			t.Errorf("%s reads %v", id, r)
		}
	}

	a := h.call("acme", ann.secret, "", "initialize", `{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"old","version":"1"}}`)
	if a.status != 200 || !strings.Contains(a.body, `"protocolVersion":"2025-06-18"`) {
		t.Errorf("initialize: %+v", a)
	}
	a = h.call("acme", ann.secret, "2025-06-18", "tools/call", `{"name":"read_log_chunk","arguments":{"sourceId":"app"}}`)
	if a.status != 200 || !strings.Contains(a.body, logLine) {
		t.Errorf("legacy call: %+v", a)
	}

	a = h.call("acme", ann.secret, mcp2, "server/discover", "{}")
	if a.status != 200 || !strings.Contains(a.body, mcp2) || !strings.Contains(a.body, mcp1) || !strings.Contains(a.body, `"cacheScope":"private"`) {
		t.Errorf("discover: %+v", a)
	}
	a = h.call("acme", ann.secret, mcp2, "tools/list", "{}")
	if a.status != 200 || !strings.Contains(a.body, "acme_echo") || !strings.Contains(a.body, `"cacheScope":"private"`) || strings.Contains(a.body, `"public"`) {
		t.Errorf("tools/list: %+v", a)
	}
}

// A proxy on the same machine connects over loopback but passes on the public
// host name, and a browser adds its Origin.
func TestBehindProxy(t *testing.T) {
	h := newHub(t)
	ann := h.person("ann", "acme")
	r := h.request("acme", ann.secret, mcp1, "tools/list", "")
	r.Host = "logs.example"
	r.Header.Set("Origin", "https://other.example")
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	if a := h.do(r); a.status != 200 {
		t.Errorf("%+v", a)
	}
}

func TestBodyLimit(t *testing.T) {
	h := newHub(t)
	ann := h.person("ann", "acme")
	big := h.request("acme", ann.secret, mcp1, "tools/call", `{"name":"acme_echo","arguments":{"q":"`+strings.Repeat("x", maxBody)+`"}}`)
	if a := h.do(big); a.status != http.StatusRequestEntityTooLarge {
		t.Errorf("with a length: %d", a.status)
	}
	big = h.request("acme", ann.secret, mcp1, "tools/call", `{"name":"acme_echo","arguments":{"q":"`+strings.Repeat("x", maxBody)+`"}}`)
	big.Body, big.ContentLength, big.GetBody = io.NopCloser(big.Body), -1, nil
	if a := h.do(big); a.status != http.StatusRequestEntityTooLarge {
		t.Errorf("without a length: %d", a.status)
	}
	h.wantRows()
}

func TestAuditRows(t *testing.T) {
	h := newHub(t)
	ann := h.person("ann", "acme")
	cs := h.client("acme", ann.secret, "")
	if _, err := cs.ListTools(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	h.wantRows() // protocol calls leave none

	var want []store.AuditRow
	do := func(fails bool, name string, args any, source, stored string) {
		t.Helper()
		r := tool(context.Background(), cs, name, args)
		if (r.err != nil || r.isErr) != fails {
			t.Errorf("%s %v: %v", name, args, r)
		}
		row := store.AuditRow{User: ann.id, Token: "ann's laptop", Project: "acme", Action: name, Source: source, Args: stored, Result: "ok"}
		if fails {
			row.Result = "error"
		}
		want = append(want, row)
	}
	do(false, "read_log_chunk", obj{"sourceId": "app", "maxLines": 5}, "app", "")
	do(false, "get_log_skill", obj{"sourceId": "app"}, "app", "")
	do(false, "follow_log", obj{"sourceId": "app", "timeoutMs": 50}, "app", "")
	do(false, "list_logs", nil, "", "")
	do(false, "list_logs", obj{"parent": "acme-tree"}, "acme-tree", "")
	do(false, "read_log_chunk", obj{"sourceId": "acme-tree/part"}, "acme-tree/part", "")
	do(false, "acme_echo", json.RawMessage(`{ "q": "order 4711",`+strings.Repeat(" ", 5000)+`"deep": {"a": [1, 2]} }`), "", `{"q":"order 4711","deep":{"a":[1,2]}}`)
	do(false, "acme_echo", nil, "", "{}") // the client sends this for nil
	do(true, "acme_fail", obj{"q": "x"}, "", `{"q":"x"}`)
	do(true, "read_log_chunk", obj{"sourceId": "nosuch"}, "nosuch", "")
	do(true, "read_log_chunk", obj{"sourceId": "app", "maxLines": 9999}, "app", "")
	do(true, "read_log_chunk", obj{"sourceId": "app", "SOURCEID": "other"}, "app", "")
	do(true, "read_log_chunk", obj{"sourceId": 7}, "", "")
	do(true, "read_log_chunk", nil, "", "")
	do(true, "globex_echo", obj{"q": "x"}, "", "globex_echo")
	want[len(want)-1].Action = "unknown tool"
	do(true, "login", obj{"q": "x"}, "", "login")
	want[len(want)-1].Action = "unknown tool"
	h.wantRows(want...)

	// Names and sources come from the client.
	n := len(want)
	h.call("acme", ann.secret, mcp1, "tools/call", `{"name":"read_log_chunk\n\u202e","arguments":{"sourceId":"app"}}`)
	h.call("acme", ann.secret, mcp1, "tools/call", `{"name":"`+strings.Repeat("é", 5000)+`"}`)
	h.call("acme", ann.secret, mcp1, "tools/call", `{"name":"read_log_chunk","arguments":{"sourceId":"a\u0000b`+strings.Repeat("é", 5000)+`"}}`)
	h.call("acme", ann.secret, mcp1, "tools/call", `{"name":"acme_echo","arguments":[1]}`)
	rows := h.rows()[n:]
	if len(rows) != 4 {
		t.Fatalf("%d rows", len(rows))
	}
	for _, r := range rows {
		if r.Result != "error" || len(r.Args) > 300 || len(r.Source) > 2100 || strings.ContainsAny(r.Action+r.Args+r.Source, "\n\x00\u202e") {
			t.Errorf("row %+v", r)
		}
	}
	if rows[0].Action != "unknown tool" || rows[0].Args == "read_log_chunk" || rows[1].Action != "unknown tool" {
		t.Errorf("unknown names: %+v", rows[:2])
	}

	all := fmt.Sprint(h.rows())
	if strings.Contains(all, logLine) || strings.Contains(all, "tree line") {
		t.Error("the audit log has a log line")
	}
	for _, s := range []string{logLine, "tree line", "order 4711", ann.secret, "nosuch"} {
		if strings.Contains(h.log.String(), s) {
			t.Errorf("the hub's log has %q", s)
		}
	}
}

func TestAuditFailureBlocksRead(t *testing.T) {
	for _, version := range []string{mcp2, mcp1} {
		h := newHub(t)
		h.h.recheck = time.Hour // only the audit may notice
		ann := h.person("ann", "acme")
		done := h.follow(context.Background(), h.client("acme", ann.secret, version))
		h.st.Close()
		h.write(filepath.Join(h.logs, "acme", "app.log"), logLine+" in acme\nsecond "+logLine+"\n")
		if r := soon(t, "the call", done); !r.isErr || r.text != "audit log unavailable" {
			t.Errorf("%s: %v", version, r)
		}
		if strings.Contains(h.log.String(), logLine) {
			t.Error("the hub's log has a log line")
		}
	}
}

func TestAuditedWhenClientLeaves(t *testing.T) {
	for _, version := range []string{mcp2, mcp1} {
		h := newHub(t)
		h.h.recheck = time.Hour
		ann := h.person("ann", "acme")
		ctx, cancel := context.WithCancel(context.Background())
		done := h.follow(ctx, h.client("acme", ann.secret, version))
		start := time.Now()
		cancel()
		if r := soon(t, "the call", done); r.err == nil {
			t.Errorf("%s: %v", version, r)
		}
		h.eventually("the row", func() bool { return len(h.rows()) == 2 })
		if took := time.Since(start); took > 20*time.Second {
			t.Errorf("%s: the call went on for %v", version, took)
		}
		if r := h.rows()[1]; r.Action != "follow_log" || r.Source != "app" || r.User != ann.id {
			t.Errorf("%s: %+v", version, r)
		}
	}
}

// listen opens a subscription; the channel is closed when its stream ends.
func (h *hub) listen(id, secret string) chan struct{} {
	h.t.Helper()
	res, err := http.DefaultClient.Do(h.request(id, secret, mcp2, "subscriptions/listen", `{"notifications":{"toolsListChanged":true}}`))
	h.must(err)
	h.t.Cleanup(func() { res.Body.Close() })
	r := bufio.NewReader(res.Body)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			h.t.Fatal("no acknowledgement: ", res.Status, err)
		}
		if strings.Contains(line, "acknowledged") {
			break
		}
	}
	ended := make(chan struct{})
	go func() { defer close(ended); io.Copy(io.Discard, r) }()
	return ended
}

func TestListenEndsAfterRevoke(t *testing.T) {
	for name, end := range map[string]func(*hub, person){
		"token revoked":  func(h *hub, p person) { h.must(h.st.RevokeToken(p.token, p.id, false)) },
		"member removed": func(h *hub, p person) { h.dismiss("acme") },
		"user disabled":  func(h *hub, p person) { h.must(h.st.SetDisabled(p.id, true)) },
		"provider gone":  func(h *hub, p person) { h.refused.Store(p.id) },
		"server rebuilt": func(h *hub, p person) { h.must(h.m.Rebuild("acme")) },
		"database down":  func(h *hub, p person) { h.st.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHub(t)
			ann := h.person("ann", "acme")
			ended := h.listen("acme", ann.secret)
			from := h.checks.Load()
			h.eventually("some checks", func() bool { return h.checks.Load() >= from+5 })
			select {
			case <-ended:
				t.Fatal("ended while the token was valid")
			default:
			}
			end(h, ann)
			soon(t, "the stream to end", ended)
		})
	}
}

// The server comparison on its own: a rebuilt project also ends its streams.
func TestStillAllowedNeedsSameServer(t *testing.T) {
	h := newHub(t)
	ann := h.person("ann", "acme")
	srv, _ := h.m.Server("acme")
	if !h.h.stillAllowed(ann.secret, "acme", srv) {
		t.Error("refused the same server")
	}
	h.must(h.m.Rebuild("acme"))
	if h.h.stillAllowed(ann.secret, "acme", srv) {
		t.Error("accepted a replaced server")
	}
}

func TestRunningCallEndsAfterRevoke(t *testing.T) {
	for _, version := range []string{mcp2, mcp1} {
		h := newHub(t)
		ann := h.person("ann", "acme")
		done := h.follow(context.Background(), h.client("acme", ann.secret, version))
		h.must(h.st.RevokeToken(ann.token, ann.id, false))
		if r := soon(t, "the call", done); r.err == nil {
			t.Errorf("%s: %v", version, r)
		}
		h.eventually("the row", func() bool { return len(h.rows()) == 2 })
	}
}

func TestOneUserCannotBlockAnother(t *testing.T) {
	h := newHub(t)
	ann, bob := h.person("ann", "acme"), h.person("bob", "acme")
	cs := h.client("acme", ann.secret, "")
	const calls = 4 // as many as the plugin has instances
	done := make(chan result, calls)
	for range calls {
		go func() { done <- tool(context.Background(), cs, "acme_wait", nil) }()
	}
	h.eventually("the calls to run", func() bool { return strings.Count(h.log.String(), "tool=acme_wait") == calls })
	if r := tool(context.Background(), h.client("acme", bob.secret, ""), "acme_echo", obj{"q": "hi"}); r.err != nil || r.isErr {
		t.Errorf("bob's call: %v", r)
	}
	if len(done) > 0 {
		t.Errorf("a blocked call ended: %v", <-done)
	}
	h.write(filepath.Join(h.logs, "acme", "gate"), "x")
	for range calls {
		if r := soon(t, "ann's calls", done); r.err != nil || r.isErr {
			t.Errorf("ann's call: %v", r)
		}
	}
}

// A server never answers somebody it cannot name in the audit log.
func TestNoVerifiedUser(t *testing.T) {
	h := newHub(t)
	srv, _ := h.m.Server("acme")
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(context.Background(), st, nil)
	h.must(err)
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(context.Background(), ct, nil)
	if err == nil {
		defer cs.Close()
		t.Error("connected without a user")
	} else if !strings.Contains(err.Error(), errNoUser.Error()) && !errors.Is(err, errNoUser) {
		t.Error(err)
	}
	h.wantRows()
}
