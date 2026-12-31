package plugin

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
)

const testToken = "tok-0123456789-abcdef"

// api is a server that keeps the requests it got.
type api struct {
	*httptest.Server
	mu   sync.Mutex
	seen []*http.Request
}

func newAPI(t *testing.T, answer http.HandlerFunc) *api {
	t.Helper()
	a := &api{}
	a.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		a.seen = append(a.seen, r.Clone(context.Background()))
		a.mu.Unlock()
		if answer != nil {
			answer(w, r)
		}
	}))
	t.Cleanup(a.Close)
	return a
}

func (a *api) requests() []*http.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.seen)
}

func tokenFile(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	putFile(t, path, text)
	return path
}

func putFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func httpRef(cfg config.PluginHTTP) config.PluginRef {
	return config.PluginRef{Name: "p", Allow: []string{config.CapHTTP}, HTTP: &cfg}
}

// httpTool loads a plugin whose tool x runs the body with the arguments a.
func httpTool(t *testing.T, ref config.PluginRef, body string) (*Host, fakeTool) {
	t.Helper()
	dir := t.TempDir()
	writePlugin(t, dir, "p", sshPlugin(body))
	h, s := hostWithSink(t, Options{}, plugins(dir, ref))
	if st := statusOf(t, h, "p"); !st.OK {
		t.Fatalf("load: %+v", st)
	}
	return h, s.get(t, "x")
}

func TestHTTPNotAvailableWithoutAllow(t *testing.T) {
	ref := httpRef(config.PluginHTTP{BaseURL: "https://api.example"})
	ref.Allow = nil
	_, tl := httpTool(t, ref, `return { missing = mcp.http == nil }`)
	if m, err := callX(t, tl, nil); err != nil || m["missing"] != true {
		t.Fatalf("%v %v", m, err)
	}
}

func TestHTTPGet(t *testing.T) {
	a := newAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Set-Cookie", "a=b")
		w.WriteHeader(404)
		fmt.Fprint(w, "nothing here")
	})
	_, tl := httpTool(t, httpRef(config.PluginHTTP{BaseURL: a.URL + "/v%201/", TokenFile: tokenFile(t, "\n "+testToken+" \r\n")}),
		`local r = mcp.http.get(a.path, a.query); local keys = 0; for _ in pairs(r) do keys = keys + 1 end
		return { status = r.status, body = r.body, type = r.type, keys = keys }`)
	for _, c := range []struct {
		path  any
		query map[string]any
		want  string
	}{
		{"/projects/a b/envs", map[string]any{"tail": 200.0, "grep": "x&y=z #ő", "on": true, "f": 1.5, "big": 1e15}, "/v%201/projects/a%20b/envs?big=1000000000000000&f=1.5&grep=x%26y%3Dz+%23%C5%91&on=true&tail=200"},
		{"/", nil, "/v%201/"},
		{"/a/", nil, "/v%201/a/"},
		{"/100%/a%41;b:c@d/..x/...", nil, "/v%201/100%25/a%2541%3Bb:c@d/..x/..."},
		{[]any{"projects", "group/app", 5.0, "a?b#c%2F"}, map[string]any{}, "/v%201/projects/group%2Fapp/5/a%3Fb%23c%252F"},
	} {
		m, err := callX(t, tl, map[string]any{"path": c.path, "query": c.query})
		if err != nil {
			t.Fatalf("%v: %v", c.path, err)
		}
		if m["status"] != 404.0 || m["body"] != "nothing here" || m["type"] != "text/plain" || m["keys"] != 3.0 {
			t.Errorf("%v: %v", c.path, m)
		}
		all := a.requests()
		r := all[len(all)-1]
		if r.RequestURI != c.want {
			t.Errorf("%v: got %s, want %s", c.path, r.RequestURI, c.want)
		}
		if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer "+testToken || r.Header.Get("Cookie") != "" || r.Host != strings.TrimPrefix(a.URL, "http://") {
			t.Errorf("%v: %s %s %v", c.path, r.Method, r.Host, r.Header)
		}
	}
}

func TestHTTPRefusesPathsAndQueries(t *testing.T) {
	a := newAPI(t, nil)
	_, tl := httpTool(t, httpRef(config.PluginHTTP{BaseURL: a.URL + "/v1"}), `return { mcp.http.get(a.path, a.query).status }`)
	refused := func(what string, args map[string]any) {
		t.Helper()
		if _, err := callX(t, tl, args); err == nil || !strings.Contains(err.Error(), "mcp.http.get: ") {
			t.Errorf("%s: %v", what, err)
		}
	}
	bad := []string{
		"", "x", "http://10.0.0.5/x", "//10.0.0.5/x", "/a//b", "/a?b=c", "/a#b", `/a\b`, `/..\x`, "/a\nb", "/a\x00", "/a\x7f", "/a\u0085",
		"/.", "/..", "/../x", "/a/../b", "/a/..", "/a/./b", "/%2e", "/%2E%2e/x", "/.%2e/x", "/a/%2e%2e%2fx", "/a%2f..%2fb", "/%252e%252e/x", "/%25252e./x", "/..%5cx", "/a%5cb", "/a%00", "/a%250ab", "/..;x/y", "/..%3bx/y",
		"/a\xff", "/a%ff", "/a%25ff", "/%c5",
	}
	for _, path := range bad {
		refused(path, map[string]any{"path": path})
	}
	for _, seg := range []any{"", ".", "..", "a/../b", "../x", "%2e%2e", "a%2f..", `a\b`, "a\nb", "a\xff", "a%ff", true, []any{"a"}} {
		refused(fmt.Sprint("segment ", seg), map[string]any{"path": []any{"a", seg}})
	}
	for _, path := range []any{nil, true, 5.0, []any{}, map[string]any{"a": "b"}, "/" + strings.Repeat("a", 9000), "/" + strings.Repeat(" ", 3000)} {
		refused("path", map[string]any{"path": path})
	}
	for _, q := range []any{"a=b", 5.0, []any{"a"}, map[string]any{"a": []any{"b"}}, map[string]any{"": "x"}, map[string]any{"a": strings.Repeat("x", 9000)}} {
		refused("query", map[string]any{"path": "/a", "query": q})
	}
	if n := len(a.requests()); n != 0 {
		t.Errorf("%d requests were sent", n)
	}
	for _, code := range []string{`mcp.http.get("/a", nil, { Authorization = "x" })`, `mcp.http.get("/a", { a = 0/0 })`, `mcp.http.get("/a", { a = 1/0 })`, `mcp.http.get("/a", { a = tostring })`, `mcp.http.get({ "a", nil, "b" })`, `mcp.http.get({ "a", x = "b" })`} {
		_, tl := httpTool(t, httpRef(config.PluginHTTP{BaseURL: a.URL}), code)
		if _, err := callX(t, tl, nil); err == nil {
			t.Errorf("%s was accepted", code)
		}
	}
	_, tl = httpTool(t, httpRef(config.PluginHTTP{BaseURL: a.URL}), `return { post = mcp.http.post == nil, request = mcp.http.request == nil }`)
	if m, err := callX(t, tl, nil); err != nil || m["post"] != true || m["request"] != true {
		t.Errorf("%v %v", m, err)
	}
}

// The checks run in Go, where no timeout of the plugin ends them, so a long
// argument must be refused before anything looks at it closely.
func TestHTTPRefusesLongArgumentsAtOnce(t *testing.T) {
	a := newAPI(t, nil)
	_, tl := httpTool(t, httpRef(config.PluginHTTP{BaseURL: a.URL}), `return { mcp.http.get(a.path, a.query).status }`)
	nested := "%" + strings.Repeat("25", 1<<19)
	many := make([]any, 1<<15)
	for i := range many {
		many[i] = "a"
	}
	long := map[string]any{}
	for i := range 1 << 15 {
		long[fmt.Sprint("name", i)] = "x"
	}
	for what, args := range map[string]map[string]any{
		"text": {"path": "/" + nested}, "segment": {"path": []any{"a", nested}}, "segments": {"path": many},
		"value": {"path": "/a", "query": map[string]any{"a": strings.Repeat("x", 1<<20)}}, "name": {"path": "/a", "query": map[string]any{strings.Repeat("x", 1<<20): "a"}}, "names": {"path": "/a", "query": long},
	} {
		start := time.Now()
		_, err := callX(t, tl, args)
		if err == nil || !strings.Contains(err.Error(), "too long") || len(err.Error()) > 300 {
			t.Errorf("%s: %.300v", what, err)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("%s: refused after %s", what, d)
		}
	}
	// Within the limit, too deep a nesting is refused as well.
	if _, err := callX(t, tl, map[string]any{"path": "/%" + strings.Repeat("25", 10) + "41"}); err == nil || !strings.Contains(err.Error(), "percent") {
		t.Errorf("%v", err)
	}
	if n := len(a.requests()); n != 0 {
		t.Errorf("%d requests were sent", n)
	}
}

func TestHTTPFollowsNoRedirect(t *testing.T) {
	other := newAPI(t, nil)
	var to atomic.Value
	a := newAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header()["Location"] = []string{to.Load().(string)}
		w.WriteHeader(302)
	})
	_, tl := httpTool(t, httpRef(config.PluginHTTP{BaseURL: a.URL, TokenFile: tokenFile(t, testToken)}),
		`local r = mcp.http.get("/x"); return { status = r.status, all = mcp.json.encode(r) }`)
	for i, target := range []string{other.URL + "/x", "/y", "http://%zz"} {
		to.Store(target)
		m, err := callX(t, tl, nil)
		if err != nil || m["status"] != 302.0 || strings.Contains(m["all"].(string), target) {
			t.Errorf("%s: %v %v", target, m, err)
		}
		if n := len(a.requests()); n != i+1 {
			t.Errorf("%d requests", n)
		}
	}
	if len(other.requests()) != 0 {
		t.Error("the redirect was followed")
	}
}

func TestHTTPUsesNoProxyOfTheEnvironment(t *testing.T) {
	c, err := newHTTPClient(config.PluginHTTP{BaseURL: "http://api.example"})
	if err != nil || c.transport.Proxy != nil {
		t.Fatalf("%v", err)
	}
}

func TestHTTPBodyLimit(t *testing.T) {
	zipped := func(n int) []byte {
		var b bytes.Buffer
		z := gzip.NewWriter(&b)
		_, _ = z.Write(make([]byte, n))
		_ = z.Close()
		return b.Bytes()
	}
	fits, bomb := zipped(maxHTTPBody), zipped(16<<20)
	a := newAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/fits":
			_, _ = w.Write(make([]byte, maxHTTPBody))
		case "/large":
			_, _ = w.Write(make([]byte, maxHTTPBody+1))
		case "/zipped":
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(fits)
		case "/bomb":
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(bomb)
		case "/cut":
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte("part"))
		}
	})
	_, tl := httpTool(t, httpRef(config.PluginHTTP{BaseURL: a.URL}), `return { n = #mcp.http.get(a.path).body }`)
	for _, path := range []string{"/fits", "/zipped"} {
		if m, err := callX(t, tl, map[string]any{"path": path}); err != nil || m["n"] != float64(maxHTTPBody) {
			t.Errorf("%s: %v %v", path, m, err)
		}
	}
	for path, want := range map[string]string{"/large": "too large (limit 4 MiB)", "/bomb": "too large (limit 4 MiB)", "/cut": "the connection failed"} {
		if m, err := callX(t, tl, map[string]any{"path": path}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v %v", path, m, err)
		}
	}
}

// hangs answers /head never and /body only in part.
func hangs(t *testing.T) *api {
	stop := make(chan struct{})
	a := newAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/body" {
			fmt.Fprint(w, "part")
			w.(http.Flusher).Flush()
		}
		select {
		case <-stop:
		case <-r.Context().Done():
		}
	})
	t.Cleanup(func() { close(stop) }) // before the server closes
	return a
}

func TestHTTPSlowServerEndsWithTheContext(t *testing.T) {
	a := hangs(t)
	h, tl := httpTool(t, httpRef(config.PluginHTTP{BaseURL: a.URL}), `return { mcp.http.get(a.path).body }`)
	for _, path := range []string{"/head", "/body"} {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		start := time.Now()
		_, err := tl.call(ctx, map[string]any{"path": path})
		cancel()
		if err == nil || time.Since(start) > 5*time.Second {
			t.Errorf("%s: %v after %s", path, err, time.Since(start))
		}
	}
	// Unloading the plugin ends a request as well.
	ended := make(chan error, 1)
	before := len(a.requests())
	go func() {
		_, err := tl.call(context.Background(), map[string]any{"path": "/head"})
		ended <- err
	}()
	for len(a.requests()) == before {
		time.Sleep(time.Millisecond)
	}
	h.Close()
	select {
	case err := <-ended:
		if err == nil {
			t.Error("no error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the request goes on")
	}
}

func TestHTTPRequestTimeout(t *testing.T) {
	a := hangs(t)
	c, err := newHTTPClient(config.PluginHTTP{BaseURL: a.URL})
	if err != nil {
		t.Fatal(err)
	}
	if c.timeout != 60*time.Second {
		t.Errorf("timeout %s", c.timeout)
	}
	c.timeout = 50 * time.Millisecond
	for _, path := range []string{"head", "body"} {
		if _, err := c.Get(context.Background(), HTTPRequest{Segments: []string{path}}); err == nil || !strings.Contains(err.Error(), "within 50ms") {
			t.Errorf("%s: %v", path, err)
		}
	}
}

// The body of a 101 is the connection itself, which no context ends.
func TestHTTPRefusesAnUpgrade(t *testing.T) {
	a := newAPI(t, func(w http.ResponseWriter, r *http.Request) {
		c, b, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		t.Cleanup(func() { c.Close() })
		fmt.Fprint(b, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: x\r\n\r\n")
		b.Flush()
	})
	_, tl := httpTool(t, httpRef(config.PluginHTTP{BaseURL: a.URL}), `return { mcp.http.get("/").status }`)
	if _, err := callX(t, tl, nil); err == nil || !strings.Contains(err.Error(), "101") {
		t.Errorf("%v", err)
	}
}

func TestHTTPTokenIsReadAtEachCall(t *testing.T) {
	a := newAPI(t, nil)
	path := tokenFile(t, "first-token")
	_, tl := httpTool(t, httpRef(config.PluginHTTP{BaseURL: a.URL, TokenFile: path}), `return { mcp.http.get("/").status }`)
	for _, token := range []string{"first-token", "second-token"} {
		putFile(t, path, token+"\n")
		if _, err := callX(t, tl, nil); err != nil {
			t.Fatal(err)
		}
		all := a.requests()
		if got := all[len(all)-1].Header.Get("Authorization"); got != "Bearer "+token {
			t.Errorf("got %q", got)
		}
	}
	sent := len(a.requests())
	for what, text := range map[string]string{"empty": " \n", "long": "SECRET" + strings.Repeat("a", maxHTTPToken), "huge": "SECRET" + strings.Repeat("a", 1<<20), "line break": "SECRET\r\nX-Other: 1", "NUL": "SECRET\x00x", "accent": "SECRETé", "space": "SECRET x"} {
		putFile(t, path, text)
		if _, err := callX(t, tl, nil); err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: %v", what, err)
		}
	}
	putFile(t, path, strings.Repeat("a", maxHTTPToken)+"\n")
	if _, err := callX(t, tl, nil); err != nil {
		t.Errorf("the longest token: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := callX(t, tl, nil); err == nil {
		t.Error("sent without the token")
	}
	if n := len(a.requests()); n != sent+1 {
		t.Errorf("%d requests, want %d", n, sent+1)
	}
}

func TestHTTPWithoutTokenFile(t *testing.T) {
	a := newAPI(t, nil)
	_, tl := httpTool(t, httpRef(config.PluginHTTP{BaseURL: a.URL}), `return { mcp.http.get("/").status }`)
	if _, err := callX(t, tl, nil); err != nil {
		t.Fatal(err)
	}
	if _, there := a.requests()[0].Header["Authorization"]; there {
		t.Error("it has an Authorization header")
	}
}

// A plugin never sees the token, whatever the server does with it.
func TestHTTPAnswerWithTheToken(t *testing.T) {
	a := newAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/body":
			fmt.Fprint(w, "you sent "+r.Header.Get("Authorization"))
		case "/type":
			w.Header().Set("Content-Type", r.Header.Get("Authorization"))
		case "/broken", "/proto":
			c, b, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer c.Close()
			if r.URL.Path == "/broken" {
				fmt.Fprint(b, "HTTP/1.1 200 OK\r\n"+testToken+"\r\n\r\n")
			} else {
				fmt.Fprint(b, testToken+"\r\n\r\n")
			}
			b.Flush()
		}
	})
	for _, hide := range []bool{false, true} {
		_, tl := httpTool(t, httpRef(config.PluginHTTP{BaseURL: a.URL, TokenFile: tokenFile(t, testToken), HideAddress: hide}), `return mcp.http.get(a.path)`)
		for _, path := range []string{"/body", "/type", "/broken", "/proto"} {
			m, err := callX(t, tl, map[string]any{"path": path})
			if err == nil || strings.Contains(err.Error(), testToken[:8]) {
				t.Errorf("%s: %v %v", path, m, err)
			}
		}
	}
}

func TestHTTPErrorsNameTheAddressOnlyLocally(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := l.Addr().String()
	l.Close()
	plain := newAPI(t, nil)
	secure := httptest.NewUnstartedServer(http.NotFoundHandler())
	secure.Config.ErrorLog = log.New(io.Discard, "", 0)
	secure.StartTLS()
	defer secure.Close()
	for what, c := range map[string]struct{ base, want string }{
		"refused":     {"http://" + closed + "/hidden", "it does not accept the connection"},
		"certificate": {secure.URL + "/hidden", "its TLS certificate is not accepted"},
		"no TLS":      {strings.Replace(plain.URL, "http:", "https:", 1) + "/hidden", "it does not answer with TLS"},
	} {
		for _, hide := range []bool{false, true} {
			_, tl := httpTool(t, httpRef(config.PluginHTTP{BaseURL: c.base, TokenFile: tokenFile(t, testToken), HideAddress: hide}), `return mcp.http.get("/x")`)
			_, err := callX(t, tl, nil)
			if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), testToken) {
				t.Errorf("%s: %v", what, err)
				continue
			}
			host := strings.TrimSuffix(strings.SplitN(c.base, "://", 2)[1], "/hidden")
			if strings.Contains(err.Error(), host) == hide {
				t.Errorf("%s, hide=%t: %v", what, hide, err)
			}
			if hide {
				for _, no := range []string{"127.0.0.1", "hidden", "http:", "https:", "invalid", "example.com", "dial", "lookup"} {
					if strings.Contains(err.Error(), no) {
						t.Errorf("%s: the error has %q: %v", what, no, err)
					}
				}
			}
		}
	}
}

// Without asking a real name server.
func TestHTTPErrorOfAName(t *testing.T) {
	for _, hide := range []bool{false, true} {
		c, err := newHTTPClient(config.PluginHTTP{BaseURL: "https://api.example/hidden", HideAddress: hide})
		if err != nil {
			t.Fatal(err)
		}
		cause := &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "api.example", Server: "10.0.0.53:53"}}
		text := c.explain(context.Background(), context.Background(), cause).Error()
		if !strings.Contains(text, "its name cannot be resolved") || strings.Contains(text, "api.example") == hide || strings.Contains(text, "10.0.0.53") == hide {
			t.Errorf("hide=%t: %s", hide, text)
		}
	}
}

func TestHTTPOwnCA(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	defer s.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	putFile(t, ca, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})))
	_, tl := httpTool(t, httpRef(config.PluginHTTP{BaseURL: s.URL, CAFile: ca}), `return { status = mcp.http.get("/").status }`)
	if m, err := callX(t, tl, nil); err != nil || m["status"] != 204.0 {
		t.Errorf("%v %v", m, err)
	}
	for _, text := range []string{"", "SECRET"} {
		putFile(t, ca, text)
		dir := t.TempDir()
		writePlugin(t, dir, "p", sshPlugin("return {}"))
		st := statusOf(t, newTestHost(t, plugins(dir, httpRef(config.PluginHTTP{BaseURL: s.URL, CAFile: ca}))), "p")
		if st.OK || !strings.Contains(st.Error, "http.caFile") || strings.Contains(st.Error, "SECRET") {
			t.Errorf("%+v", st)
		}
	}
}

// All instances share the connections, which end with the plugin.
func TestHTTPConnections(t *testing.T) {
	var opened, closed atomic.Int32
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "x") }))
	s.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		switch st {
		case http.StateNew:
			opened.Add(1)
		case http.StateClosed:
			closed.Add(1)
		}
	}
	s.Start()
	defer s.Close()
	ref := httpRef(config.PluginHTTP{BaseURL: s.URL})
	ref.Instances = 3
	h, tl := httpTool(t, ref, `return mcp.http.get("/")`)
	for range 6 {
		if _, err := callX(t, tl, nil); err != nil {
			t.Fatal(err)
		}
	}
	if n := opened.Load(); n != 1 || closed.Load() != 0 {
		t.Errorf("%d connections, %d closed", n, closed.Load())
	}
	h.Close()
	for end := time.Now().Add(5 * time.Second); closed.Load() != 1; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the connection stays open")
		}
	}
}

func TestHTTPFilesInAFolder(t *testing.T) {
	a := newAPI(t, nil)
	base := t.TempDir()
	folder := filepath.Join(base, "secrets")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	putFile(t, filepath.Join(base, "outside"), testToken)
	cfg := config.PluginHTTP{BaseURL: a.URL, TokenFile: "token", Folder: folder, HideAddress: true}
	_, tl := httpTool(t, httpRef(cfg), `return { mcp.http.get("/").status }`)
	fails := func(what, want string) {
		t.Helper()
		if _, err := callX(t, tl, nil); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), base) || strings.Contains(err.Error(), "secrets") {
			t.Errorf("%s: %v", what, err)
		}
	}
	token := filepath.Join(folder, "token")
	fails("missing", "the token is not set")
	putFile(t, token, testToken)
	if _, err := callX(t, tl, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(token); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		putFile(t, filepath.Join(folder, "other"), testToken)
		for _, target := range []string{filepath.Join(base, "outside"), "other"} {
			if err := os.Symlink(target, token); err != nil {
				t.Fatal(err)
			}
			fails("link to "+target, "cannot be read")
			if err := os.Remove(token); err != nil {
				t.Fatal(err)
			}
		}
		real := filepath.Join(base, "real")
		if err := os.Rename(folder, real); err != nil {
			t.Fatal(err)
		}
		putFile(t, filepath.Join(real, "token"), testToken)
		if err := os.Symlink(real, folder); err != nil {
			t.Fatal(err)
		}
		fails("folder is a link", "cannot be read")
	}
	if n := len(a.requests()); n != 1 {
		t.Errorf("%d requests", n)
	}
}

func TestRunTestsWithAFakeAPI(t *testing.T) {
	a := newAPI(t, nil)
	dir := filepath.Join(t.TempDir(), "demo")
	if err := os.MkdirAll(filepath.Join(dir, "tests"), 0o700); err != nil {
		t.Fatal(err)
	}
	putFile(t, filepath.Join(dir, "init.lua"), `return { api_version = 1, setup = function()
  mcp.tool.register{ name = "x", handler = function(a) return mcp.http.get(a.path, a.query) end }
  mcp.on("shutdown", function() pcall(mcp.http.get, "/bye") end)
end }`)
	putFile(t, filepath.Join(dir, "tests", "x_test.lua"), `
local function load()
  return test.load{ allow = {"http"}, http = { baseURL = "`+a.URL+`", tokenFile = "/no/such/file" }, instances = 3 }
end
test.case("answers", function()
  local seen = {}
  test.http(function(path, query)
    seen[#seen+1] = path
    if path == "/fail" then error("no route") end
    if path == "/plain" then return {} end
    return { status = 404, body = path .. " " .. (query.tail or "none") .. " " .. (query.on or ""), type = "text/plain" }
  end)
  local h = load()
  test.eq(h:tool("x", { path = "/a b/c", query = { tail = 200, on = true } }), { status = 404, body = "/a b/c 200 true", type = "text/plain" })
  test.eq(h:tool("x", { path = { "a", "b/c" } }).body, "/a/b%2Fc none ")
  test.eq(h:tool("x", { path = "/plain" }), { status = 200, body = "", type = "application/json" })
  test.errors(function() h:tool("x", { path = "/fail" }) end, "no route")
  test.errors(function() h:tool("x", { path = "/../a" }) end, "segment")
  test.eq(seen, { "/a b/c", "/a/b%2Fc", "/plain", "/fail" })
end)
test.case("without a fake", function()
  local h = load()
  test.errors(function() h:tool("x", { path = "/a" }) end, "test.http")
end)
test.case("bad answers", function()
  local h = load()
  test.http(function() return "text" end)
  test.errors(function() h:tool("x", { path = "/a" }) end, "must return a table")
  test.http(function() return { status = "200" } end)
  test.errors(function() h:tool("x", { path = "/a" }) end, "status")
  test.http(function() return { body = string.rep("x", 4 * 1024 * 1024 + 1) } end)
  test.errors(function() h:tool("x", { path = "/a" }) end, "too large")
end)
`)
	var out bytes.Buffer
	res, err := RunTests(context.Background(), dir, TestOptions{Out: &out})
	if err != nil || res.Failed != 0 || res.Passed != 3 {
		t.Fatalf("res=%+v err=%v\n%s", res, err, out.String())
	}
	if len(a.requests()) != 0 {
		t.Error("the tests contacted the API")
	}
}
