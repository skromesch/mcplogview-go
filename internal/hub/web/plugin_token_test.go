package web

import (
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/hub/access"
	"github.com/skromesch/mcplogview-go/internal/hub/mcpapi"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
)

// pricePlugin reads the API when its tool is called, and with the option eager
// also while it loads.
const pricePlugin = `return { api_version = 1, setup = function(o)
  if o and o.eager then mcp.http.get("/ready") end
  mcp.tool.register{ name = "price", description = "x", schema = { type = "object" }, handler = function(a) return mcp.http.get(a.path) end }
end }`

func (s *site) prices(t *testing.T, http obj, more ...any) {
	t.Helper()
	p := obj{"name": "prices", "allow": []string{"http"}, "http": http}
	for i := 0; i < len(more); i += 2 {
		p[more[i].(string)] = more[i+1]
	}
	b, err := json.Marshal(obj{"plugins": []obj{p}})
	must(t, err)
	s.broken(t, "shop", string(b))
}

// ask calls the tool of pricePlugin over MCP.
func (s *site) ask(t *testing.T, p *person, path string) string {
	t.Helper()
	secret, _, err := s.st.CreateToken(p.user.ID, "laptop", 30)
	must(t, err)
	r := httptest.NewRequest("POST", "/p/shop/mcp", strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"price","arguments":{"path":%q}}}`, path)))
	for k, v := range map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream", "Authorization": "Bearer " + secret, "Mcp-Protocol-Version": "2025-11-25"} {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	mcpapi.New(s.st, s.d.Manager, s.Accepts, s.log).ServeHTTP(w, r)
	code(t, w, 200)
	return w.Body.String()
}

func TestPluginToken(t *testing.T) {
	var mu sync.Mutex
	var sent []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		sent = append(sent, r.Header.Get("Authorization"))
		fmt.Fprint(w, "price list")
		if r.URL.Path == "/v1/echo" {
			fmt.Fprint(w, r.Header.Get("Authorization"))
		}
	}))
	defer api.Close()
	last := func() string {
		mu.Lock()
		defer mu.Unlock()
		if len(sent) == 0 {
			return ""
		}
		return sent[len(sent)-1]
	}

	const page, target = plugURL + "?name=prices", plugURL + "/token"
	first, second := "MARK-first-0123456789", "MARK-second-0123456789"
	s := newOffice(t)
	s.pluginFile(t, "prices", pricePlugin)
	s.prices(t, obj{"baseURL": api.URL + "/v1", "tokenFile": "secrets/prices"})
	admin, reader := s.sysadmin(t, "sam"), s.person(t, "rita", on("project", "shop", access.Reader))
	paul := s.person(t, "paul", on("project", "shop", access.Admin))
	form := func(kv ...string) []string {
		return append([]string{"digest", s.digest(t, "shop"), "name", "prices", "stay", "1"}, kv...)
	}
	audited := func(action string) {
		t.Helper()
		if r := s.lastChange(t); r.Action != action || r.Project != "shop" || r.User != admin.user.ID || r.Result != "ok" || r.Args != `name="prices"` {
			t.Errorf("audit row %+v", r)
		}
	}
	host := strings.TrimPrefix(api.URL, "http://")

	w := admin.get(page)
	checkPage(t, "without a token", w)
	has(t, w, "Nincs beállítva", `action="`+target+`"`, `type="password"`, "titkosítatlanul")
	hasNot(t, w, target+"/delete")
	if got := s.ask(t, reader, "/x"); !strings.Contains(got, "the token is not set") || last() != "" {
		t.Errorf("without a token: %s", got)
	}

	redirect(t, admin.post(target, form("token", " "+first+"\r\n")...), plugURL+"?done=plugin-token-set&name=prices")
	audited("plugin token set")
	if got := s.ask(t, reader, "/x"); !strings.Contains(got, "price list") || last() != "Bearer "+first {
		t.Errorf("%s, sent %q", got, last())
	}
	redirect(t, admin.post(target, form("token", second)...), plugURL+"?done=plugin-token-set&name=prices")
	if got := s.ask(t, reader, "/x"); !strings.Contains(got, "price list") || last() != "Bearer "+second {
		t.Errorf("after the exchange: %s, sent %q", got, last())
	}
	if got := s.ask(t, reader, "/echo"); strings.Contains(got, "MARK") || !strings.Contains(got, "withheld") {
		t.Errorf("an echo: %s", got)
	}
	w = admin.get(page + "&done=plugin-token-set")
	checkPage(t, "with a token", w)
	has(t, w, "A tokent elmentetted", "Beállítva: ", target+"/delete")
	hasNot(t, w, "MARK", "Nincs beállítva")

	// What is refused changes nothing and is not repeated.
	for _, c := range []struct {
		code int
		form []string
	}{{400, form("token", "")}, {400, form("token", "MARK two")}, {400, form("token", "MARK"+strings.Repeat("a", 9000))}, {400, form()},
		{409, []string{"digest", "x", "name", "prices", "token", "MARK-third"}}, {404, []string{"digest", s.digest(t, "shop"), "name", "none", "token", "MARK-third"}}} {
		w := admin.post(target, c.form...)
		code(t, w, c.code)
		hasNot(t, w, "MARK")
	}
	for _, who := range []*person{paul, reader} {
		code(t, who.post(target, form("token", "MARK-third")...), 403)
		code(t, who.post(target+"/delete", form("confirm", "yes")...), 403)
	}
	file := filepath.Join(s.paths(t, "shop").Secrets(), "prices")
	if b, err := os.ReadFile(file); err != nil || string(b) != second+"\n" {
		t.Errorf("%q %v", b, err)
	}

	// A project admin learns neither that there is a token nor where it goes.
	for _, w := range []*httptest.ResponseRecorder{paul.get(page), paul.get("/projects/shop"), paul.get("/projects/shop/audit"), paul.get("/projects/shop/keys")} {
		code(t, w, 200)
		hasNot(t, w, "MARK", "secrets/", host, "tokenje", `type="password"`)
	}

	w = admin.post(target+"/delete", form()...)
	code(t, w, 200)
	checkPage(t, "confirm", w)
	has(t, w, "Törlöd", `name="confirm"`)
	redirect(t, admin.post(target+"/delete", form("confirm", "yes")...), plugURL+"?done=plugin-token-deleted&name=prices")
	audited("plugin token delete")
	if _, err := os.Lstat(file); !os.IsNotExist(err) {
		t.Errorf("%v", err)
	}
	code(t, admin.post(target+"/delete", form("confirm", "yes")...), 400)
	if got := s.ask(t, reader, "/x"); !strings.Contains(got, "the token is not set") {
		t.Errorf("after the removal: %s", got)
	}

	// The address stays in the hub as well.
	redirect(t, admin.post(target, form("token", first)...), plugURL+"?done=plugin-token-set&name=prices")
	api.Close()
	if got := s.ask(t, reader, "/x"); !strings.Contains(got, "the API cannot be read") || strings.Contains(got, host) || strings.Contains(got, "127.0.0.1") {
		t.Errorf("an API that is down: %s", got)
	}

	for _, no := range []string{"MARK", host} {
		if strings.Contains(s.log.String(), no) {
			t.Errorf("the log has %q: %s", no, s.log)
		}
		for _, r := range s.audit(t) {
			if strings.Contains(fmt.Sprintf("%+v", r), no) {
				t.Errorf("audit row %+v", r)
			}
		}
	}
}

// A plugin that reads the API while it loads starts once the token is there.
func TestPluginStartsWithItsToken(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "price list") }))
	defer api.Close()
	s := newOffice(t)
	s.pluginFile(t, "prices", pricePlugin)
	s.prices(t, obj{"baseURL": api.URL, "tokenFile": "secrets/prices"}, "opts", obj{"eager": true})
	p := s.sysadmin(t, "sam")
	has(t, p.get(plugURL+"?name=prices"), "A plugin betöltése hibával leállt.")
	redirect(t, p.post(plugURL+"/token", "digest", s.digest(t, "shop"), "name", "prices", "token", "MARK-token"), plugURL+"?done=plugin-token-set")
	hasNot(t, p.get(plugURL+"?name=prices"), "A plugin betöltése hibával leállt.")
	if got := s.ask(t, p, "/x"); !strings.Contains(got, "price list") {
		t.Error(got)
	}
	if strings.Contains(s.log.String(), "MARK") {
		t.Error("the log has the token")
	}
}

func TestPluginTokenFormNeedsATokenFile(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	for _, http := range []obj{{"baseURL": "https://api.example"}, {"baseURL": "https://api.example", "tokenFile": "/etc/passwd"}, {"baseURL": "https://api.example", "tokenFile": "secrets/../x"}} {
		s.prices(t, http)
		hasNot(t, p.get(plugURL+"?name=prices"), plugURL+"/token")
		w := p.post(plugURL+"/token", "digest", s.digest(t, "shop"), "name", "prices", "token", "MARK-token")
		code(t, w, 400)
		hasNot(t, w, "MARK")
	}
	if entries, err := os.ReadDir(s.paths(t, "shop").Secrets()); err != nil || len(entries) != 0 {
		t.Errorf("%v %v", entries, err)
	}
	s.broken(t, "shop", `{"plugins":[{"name":"prices","allow":["http"],"http":{"baseURL":"https://api.example","tokenFile":"secrets/a"}},{"name":"stock","allow":["http"],"http":{"baseURL":"https://api.example","tokenFile":"secrets/A"}}]}`)
	has(t, p.get(plugURL+"?name=prices"), "Ugyanezt a tokent használja: stock")
	has(t, p.post(plugURL+"/token/delete", "digest", s.digest(t, "shop"), "name", "stock"), "Ugyanezt a tokent használja: prices")
	has(t, p.post(plugURL+"/delete", "digest", s.digest(t, "shop"), "name", "stock"), "Az API tokenje is a szerveren marad")
}

// Saving a block must not turn another plugin's certificate into a token.
func TestPluginFormKeepsTokensAndCertificatesApart(t *testing.T) {
	s := newOffice(t)
	s.prices(t, obj{"baseURL": "https://api.example", "tokenFile": "secrets/a"})
	p := s.sysadmin(t, "sam")
	before := s.file(t, "shop")
	api := httptest.NewTLSServer(http.NotFoundHandler())
	defer api.Close()
	must(t, project.SetCA(s.paths(t, "shop"), "ca.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: api.Certificate().Raw})))
	must(t, os.Rename(filepath.Join(s.paths(t, "shop").Secrets(), "ca.pem"), filepath.Join(s.paths(t, "shop").Secrets(), "a")))
	w := p.post(plugURL, "digest", s.digest(t, "shop"), "block", `{"name":"stock","allow":["http"],"http":{"baseURL":"https://api.example","caFile":"secrets/a"}}`)
	code(t, w, 400)
	has(t, w, "tokenFile", "caFile")
	if s.file(t, "shop") != before {
		t.Error("the file was changed")
	}
	w = p.post(plugURL+"/edit", "digest", s.digest(t, "shop"), "name", "prices", "block", `{"name":"prices","allow":["http"],"http":{"baseURL":"https://api.example","caFile":"secrets/a"}}`)
	redirect(t, w, plugURL+"?done=saved") // its own old block does not count
}
