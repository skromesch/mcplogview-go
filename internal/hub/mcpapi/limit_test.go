package mcpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

const readApp = `{"name":"read_log_chunk","arguments":{"sourceId":"app"}}`

// batch makes one request of n tool calls, for the oldest protocol.
func (h *hub) batch(id, secret string, n int, params string) *http.Request {
	h.t.Helper()
	calls := make([]string, n)
	for i := range calls {
		calls[i] = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":%s}`, i+1, params)
	}
	r := h.request(id, secret, "", "tools/call", "{}")
	body := " \r\n\t[" + strings.Join(calls, ",") + "]"
	r.Body, r.ContentLength, r.GetBody = io.NopCloser(strings.NewReader(body)), int64(len(body)), nil
	return r
}

func TestBatchLimit(t *testing.T) {
	h := newHub(t)
	ann := h.person("ann", "acme")
	for _, n := range []int{maxBatch + 1, 5000} {
		a := h.do(h.batch("acme", ann.secret, n, readApp))
		var e struct {
			JSONRPC string
			Error   struct{ Code int }
		}
		if err := json.Unmarshal([]byte(a.body), &e); a.status != 400 || err != nil || e.JSONRPC != "2.0" || e.Error.Code != -32600 {
			t.Errorf("%d calls: %d %.200s", n, a.status, a.body)
		}
	}
	r := h.batch("acme", ann.secret, 2, `{"name":}`)
	if a := h.do(r); a.status != 400 {
		t.Errorf("malformed batch: %d", a.status)
	}
	h.wantRows()
	if strings.Contains(h.log.String(), "tool=") {
		t.Error("a refused batch ran")
	}

	a := h.do(h.batch("acme", ann.secret, maxBatch, readApp))
	if got := strings.Count(a.body, logLine); a.status != 200 || got != maxBatch {
		t.Errorf("a full batch: %d with %d results", a.status, got)
	}
	if got := len(h.rows()); got != maxBatch {
		t.Errorf("a full batch has %d rows", got)
	}
}

// followers starts as many calls as one user may run.
func (h *hub) followers(ctx context.Context, p person) chan result {
	h.t.Helper()
	cs := h.client("acme", p.secret, "")
	var c struct{ Cursor string }
	h.must(json.Unmarshal([]byte(tool(ctx, cs, "read_log_chunk", obj{"sourceId": "app"}).text), &c))
	done := make(chan result, maxCalls)
	for range maxCalls {
		go func() {
			done <- tool(ctx, cs, "follow_log", obj{"sourceId": "app", "cursor": c.Cursor, "timeoutMs": 30000, "pollIntervalMs": 10})
		}()
	}
	h.eventually("the calls to run", func() bool { return strings.Count(h.log.String(), "tool=follow_log") == maxCalls })
	return done
}

func (h *hub) lastRow() store.AuditRow {
	h.t.Helper()
	rows := h.rows()
	return rows[len(rows)-1]
}

func TestCallLimit(t *testing.T) {
	h := newHub(t)
	h.h.callWait = 50 * time.Millisecond
	ann, bob := h.person("ann", "acme", "globex"), h.person("bob", "globex")
	done := h.followers(context.Background(), ann)

	// The limit is one for all projects and tools.
	for id, name := range map[string]string{"acme": "read_log_chunk", "globex": "globex_echo"} {
		r := tool(context.Background(), h.client(id, ann.secret, ""), name, obj{"sourceId": "app"})
		if !r.isErr || !strings.Contains(r.text, "busy, try again") {
			t.Errorf("%s: %v", name, r)
		}
		if row := h.lastRow(); row.Action != name || row.Project != id || row.User != ann.id || row.Result != "error" {
			t.Errorf("%s: row %+v", name, row)
		}
	}
	tool(context.Background(), h.client("acme", ann.secret, ""), "login", nil)
	if row := h.lastRow(); row.Action != "unknown tool" || row.Args != "login" {
		t.Errorf("unknown tool at the limit: %+v", row)
	}
	if strings.Contains(h.log.String(), "tool=globex_echo") {
		t.Error("a call that waited had started")
	}
	if r := tool(context.Background(), h.client("globex", bob.secret, ""), "read_log_chunk", obj{"sourceId": "app"}); r.err != nil || r.isErr {
		t.Errorf("another user's read: %v", r)
	}
	if len(done) > 0 {
		t.Fatalf("a running call ended: %v", <-done)
	}

	// A waiting call gets the place of one that ends.
	h.h.callWait = time.Minute
	waiting := make(chan result, 1)
	cs := h.client("acme", ann.secret, "")
	go func() { waiting <- tool(context.Background(), cs, "read_log_chunk", obj{"sourceId": "app"}) }()
	h.eventually("the call to wait", func() bool { return h.h.calls.of(ann.id) == maxCalls+1 })
	h.write(filepath.Join(h.logs, "acme", "app.log"), logLine+" in acme\nmore\n")
	if r := soon(t, "the waiting call", waiting); r.err != nil || r.isErr {
		t.Errorf("the waiting call: %v", r)
	}
	for range maxCalls {
		if r := soon(t, "the calls", done); r.err != nil || r.isErr {
			t.Errorf("follow_log: %v", r)
		}
	}
	h.idle()
}

// idle checks that nothing is kept for users without requests.
func (h *hub) idle() {
	h.t.Helper()
	h.eventually("all places to be free", func() bool { return h.h.calls.users() == 0 && h.h.requests.users() == 0 })
}

func TestCancelledCallsFreeTheirPlaces(t *testing.T) {
	h := newHub(t)
	ann := h.person("ann", "acme")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := h.followers(ctx, ann)
	waitCtx, leave := context.WithCancel(context.Background())
	defer leave()
	waiting := make(chan result, 1)
	cs := h.client("acme", ann.secret, "")
	go func() { waiting <- tool(waitCtx, cs, "get_log_skill", obj{"sourceId": "app"}) }()
	h.eventually("the call to wait", func() bool { return h.h.calls.of(ann.id) == maxCalls+1 })
	leave()
	soon(t, "the waiting call", waiting)
	h.eventually("its row", func() bool { r := h.lastRow(); return r.Action == "get_log_skill" && r.Result == "error" })
	h.eventually("it to be forgotten", func() bool { return h.h.calls.of(ann.id) == maxCalls })
	cancel()
	for range maxCalls {
		soon(t, "the calls", done)
	}
	h.idle()
}

func TestFailedCallsFreeTheirPlaces(t *testing.T) {
	h := newHub(t)
	ann := h.person("ann", "acme")
	cs := h.client("acme", ann.secret, "")
	for range maxCalls + 1 {
		tool(context.Background(), cs, "acme_fail", nil)
		tool(context.Background(), cs, "nosuch", nil)
	}
	h.idle()

	u, err := h.st.User(ann.id)
	h.must(err)
	c := &caller{user: u, ctx: context.Background()}
	req := &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: "read_log_chunk"},
		Extra: &mcp.RequestExtra{TokenInfo: &auth.TokenInfo{Extra: map[string]any{callerKey: c}}}}
	panicked := false
	func() {
		defer func() { panicked = recover() != nil }()
		h.h.middleware("acme")(func(context.Context, string, mcp.Request) (mcp.Result, error) {
			if h.h.calls.of(ann.id) != 1 {
				t.Error("the call has no place")
			}
			panic("broken")
		})(context.Background(), "tools/call", req)
	}()
	if !panicked {
		t.Error("the panic was lost")
	}
	h.idle()
}

func TestRequestLimit(t *testing.T) {
	h := newHub(t)
	h.h.requests.max = 3
	ann, bob := h.person("ann", "acme"), h.person("bob", "acme")
	full := func(r *http.Request) {
		t.Helper()
		if a := h.do(r); a.status != http.StatusTooManyRequests || a.header.Get("Retry-After") == "" {
			t.Errorf("%d %v", a.status, a.header)
		}
	}
	first := h.listen("acme", ann.secret)
	// Each message of a batch counts: its result has to be kept as well.
	full(h.batch("acme", ann.secret, 3, readApp))
	h.wantRows()
	if a := h.do(h.batch("acme", ann.secret, 2, readApp)); a.status != 200 {
		t.Errorf("a batch that fits: %d", a.status)
	}
	h.eventually("the batch to end", func() bool { return h.h.requests.of(ann.id) == 1 })
	h.listen("acme", ann.secret)
	h.listen("acme", ann.secret)
	full(h.request("acme", ann.secret, mcp1, "tools/list", ""))
	if a := h.call("acme", bob.secret, mcp1, "tools/list", ""); a.status != 200 {
		t.Errorf("another user: %d", a.status)
	}
	if a := h.call("globex", ann.secret, mcp1, "tools/list", ""); a.status != 404 {
		t.Errorf("no role, at the limit: %d", a.status)
	}
	h.must(h.m.Rebuild("acme"))
	soon(t, "the stream to end", first)
	h.idle()
	if a := h.call("acme", ann.secret, mcp1, "tools/list", ""); a.status != 200 {
		t.Errorf("after the streams: %d", a.status)
	}
}

func TestSlowBody(t *testing.T) {
	h := newHub(t)
	h.h.bodyWait = 50 * time.Millisecond
	ann := h.person("ann", "acme")
	pr, pw := io.Pipe()
	defer pw.Close()
	r := h.request("acme", ann.secret, mcp1, "tools/list", "")
	r.Body, r.ContentLength, r.GetBody = pr, -1, nil
	go pw.Write([]byte(`{"jsonrpc":`))
	done := make(chan answer, 1)
	go func() { done <- h.do(r) }()
	if a := soon(t, "the answer", done); a.status != http.StatusRequestTimeout {
		t.Errorf("%+v", a)
	}
	h.idle()
}

func TestRevokedClientThatDoesNotRead(t *testing.T) {
	h := newHub(t)
	ann := h.person("ann", "acme")
	h.write(filepath.Join(h.logs, "acme", "app.log"), strings.Repeat(strings.Repeat("x", 2000)+"\n", 500))
	r := h.batch("acme", ann.secret, maxBatch, `{"name":"read_log_chunk","arguments":{"sourceId":"app","maxLines":500}}`)
	conn, err := net.Dial("tcp", strings.TrimPrefix(h.url, "http://"))
	h.must(err)
	defer conn.Close()
	h.must(r.Write(conn))
	h.eventually("the calls to end", func() bool { return len(h.rows()) == maxBatch && h.h.calls.users() == 0 })
	from := h.checks.Load()
	h.eventually("some checks", func() bool { return h.checks.Load() >= from+5 })
	if h.h.requests.of(ann.id) == 0 {
		t.Fatal("the answer was not stuck")
	}
	h.must(h.st.RevokeToken(ann.token, ann.id, false))
	h.idle()
}

func TestLongArguments(t *testing.T) {
	h := newHub(t)
	ann := h.person("ann", "acme")
	cs := h.client("acme", ann.secret, "")
	junk := strings.Repeat(`é\n`, 5000)
	for _, args := range []string{
		`{"junk":"` + junk + `","q":"order 4711","n":7}`,
		`{"q":"order 4711","n":7,"junk":"` + junk + `"}`,
		`{"a":{"b":["` + junk + `",{"q":"order 4711","n":7}]},"junk":"` + junk + `"}`,
	} {
		if r := tool(context.Background(), cs, "acme_echo", json.RawMessage(args)); r.err != nil || r.isErr {
			t.Errorf("%.40s: %v", args, r)
		}
		got := h.lastRow().Args
		if len(got) > 4096 || !json.Valid([]byte(got)) || !strings.Contains(got, `"q":"order 4711","n":7`) ||
			!strings.Contains(got, `"junk":"é`) || !strings.Contains(got, "[cut]") {
			t.Errorf("%.40s: stored %d bytes: %s", args, len(got), got)
		}
	}

	runs := strings.Count(h.log.String(), "tool=acme_echo")
	var many strings.Builder
	for i := range 1000 {
		fmt.Fprintf(&many, `"key%d":"value",`, i)
	}
	for _, args := range []string{"{" + many.String() + `"q":"x"}`, `{"n":0.` + strings.Repeat("0", 5000) + `}`} {
		for name, action := range map[string]string{"acme_echo": "acme_echo", "login": "unknown tool"} {
			r := tool(context.Background(), cs, name, json.RawMessage(args))
			if !r.isErr || !strings.Contains(r.text, "too long") {
				t.Errorf("%s: %v", name, r)
			}
			row := h.lastRow()
			if row.Action != action || row.Result != "error" || len(row.Args) > 4096 ||
				action == "acme_echo" && !strings.HasSuffix(row.Args, "[cut]") || action != "acme_echo" && row.Args != name {
				t.Errorf("%s: row %+v", name, row)
			}
		}
	}
	if got := strings.Count(h.log.String(), "tool=acme_echo"); got != runs {
		t.Error("a refused call ran")
	}
}

// The tool is gone when the row is written, but the call has run.
func TestToolRemovedDuringItsCall(t *testing.T) {
	h := newHub(t)
	ann := h.person("ann", "acme")
	cs := h.client("acme", ann.secret, "")
	done := make(chan result, 1)
	go func() { done <- tool(context.Background(), cs, "acme_wait", obj{"q": "order 4711"}) }()
	h.eventually("the call to run", func() bool { return strings.Contains(h.log.String(), "tool=acme_wait") })
	paths, err := h.m.Paths("acme")
	h.must(err)
	h.write(paths.Config(), `{"sources": []}`)
	h.must(h.m.Refresh("acme"))
	if r := soon(t, "the call", done); !r.isErr {
		t.Errorf("%v", r)
	}
	if row := h.lastRow(); row.Action != "acme_wait" || row.Args != `{"q":"order 4711"}` {
		t.Errorf("row %+v", row)
	}
}
