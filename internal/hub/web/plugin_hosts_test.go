package web

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/skromesch/mcplogview-go/internal/hub/access"
	"github.com/skromesch/mcplogview-go/internal/hub/mcpapi"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

// askingPlugin asks the server whose address is the argument of its tool, or
// the name of an entry of its source; listing that asks one out of reach.
const askingPlugin = `return { api_version = 1, setup = function()
  mcp.tool.register{ name = "ask", description = "x", schema = { type = "object" }, handler = function(a) return mcp.ssh(a.host):exec("echo hello from the server") end }
  mcp.source.register{ id = "webservers", label = "Web servers",
    children = function() mcp.ssh("10.9.9.9") return {} end,
    read = function(path) mcp.ssh(path[1]) return { lines = {} } end }
end }`

// reach is the ssh block of the plugin orders. The range 10.77.0.0/16 stands
// for what a project admin must not learn.
func reach(port int, kv ...any) obj {
	o := obj{"allowedCIDRs": []string{"127.0.0.1/32", "10.77.0.0/16"}, "user": "secretuser", "identityFile": "ssh/keys/deploy", "port": port, "strictHostKeyChecking": true}
	for i := 0; i < len(kv); i += 2 {
		o[kv[i].(string)] = kv[i+1]
	}
	return o
}

func (s *site) orders(t *testing.T, ssh obj, more ...obj) {
	t.Helper()
	b, err := json.Marshal(obj{"plugins": append([]obj{{"name": "orders", "allow": []string{"ssh"}, "ssh": ssh, "opts": obj{"password": "SECRET-OPT"}}}, more...)})
	must(t, err)
	s.broken(t, "shop", string(b))
}

var blockSecrets = []string{"10.77", "127.0.0.1/32", "secretuser", "SECRET-OPT", "allowedCIDRs", "known_hosts"}

// plugged is a hub whose project shop has the plugin orders, which reaches an
// sshHost, and no source.
func plugged(t *testing.T) (s *site, h *sshHost, p *person) {
	t.Helper()
	s = newOffice(t)
	h = newSSHHost(t, s.key(t, "shop", "deploy").PublicKey)
	s.pluginFile(t, "orders", askingPlugin)
	s.orders(t, reach(h.port))
	return s, h, s.person(t, "paul", on("project", "shop", access.Admin))
}

func hostForm(fingerprint string, more ...string) []string {
	return append([]string{"name", "orders", "host", "127.0.0.1", "type", "ssh-ed25519", "fingerprint", fingerprint}, more...)
}

func TestTrustAPluginsHost(t *testing.T) {
	s, h, p := plugged(t)
	secret := append([]string{s.d.Settings.DataDir}, blockSecrets...)
	see := func(w *httptest.ResponseRecorder, want ...string) {
		t.Helper()
		code(t, w, 200)
		checkPage(t, "page", w)
		has(t, w, want...)
		hasNot(t, w, secret...)
	}
	check := func() *httptest.ResponseRecorder {
		return p.post(plugURL+"/check", "name", "orders", "host", " 127.0.0.1 ")
	}
	see(p.get(plugURL), "a plugin oldalán lehet jóváhagyni")
	see(p.get(plugURL+"?name=orders"), `action="`+plugURL+`/check"`, `name="name" value="orders"`, "Kulcs lekérése")

	first := h.present(t)
	w := check()
	see(w, first, "Megbízom benne", "ssh-ed25519", fmt.Sprintf("127.0.0.1:%d", h.port), `action="`+plugURL+`/trust"`, "Vissza a pluginhez")
	hasNot(t, w, "jóváhagyva", `name="port"`)
	if s.known(t) != "" {
		t.Error("trusted without a question")
	}
	w = p.post(plugURL+"/trust", hostForm(first)...)
	see(w, "jóváhagyva", first, "A kulcsot elfogadtad", "nem lépett be")
	see(check(), "jóváhagyva", "nem lépett be")
	see(p.get("/projects/shop/keys"), fmt.Sprintf("127.0.0.1:%d", h.port), first)

	// Another key: a warning first, then a confirmation of its own.
	second, known := h.present(t), s.known(t)
	w = check()
	see(w, first, second, "megváltozott")
	hasNot(t, w, "Megbízom benne", "jóváhagyva")
	w = p.post(plugURL+"/trust", hostForm(second)...)
	see(w, first, second, `name="changed" value="yes"`, `name="name" value="orders"`, `action="`+plugURL+`/trust"`, `href="`+plugURL+`"`)
	if s.known(t) != known {
		t.Error("the changed key was accepted without a confirmation")
	}
	see(p.post(plugURL+"/trust", hostForm(second, "changed", "yes")...), "jóváhagyva")
	if strings.Contains(s.known(t), known) {
		t.Error("the old key is still trusted")
	}
	if n := h.logins.Load(); n != 0 {
		t.Errorf("%d logins", n)
	}

	var got []string
	for _, r := range s.audit(t) {
		if r.Project != "shop" || r.User != p.user.ID || r.Source != "" || !strings.HasPrefix(r.Args, fmt.Sprintf(`name="orders" host=127.0.0.1 port=%d type=ssh-ed25519 fingerprint=SHA256:`, h.port)) {
			t.Errorf("audit row %+v", r)
		}
		got = append(got, r.Action+" "+r.Result)
	}
	want := "host key trust ok\nhost key fetch changed\nhost key fetch changed\nhost key fetch changed\nhost key fetch known\nhost key trust ok\nhost key fetch unknown\nhost key fetch unknown"
	if strings.Join(got, "\n") != want {
		t.Errorf("audit rows:\n%s", strings.Join(got, "\n"))
	}
	see(p.get("/projects/shop/audit"), "host key trust", "orders")
}

// Only an address that the plugin's ssh would accept is asked, at the port of
// its block.
func TestPluginHostMustBeInReach(t *testing.T) {
	s, h, p := plugged(t)
	key := h.present(t)
	other := newSSHHost(t, "")
	refused := func(name, host string, want int) {
		t.Helper()
		for _, target := range []string{"/check", "/trust"} {
			w := p.post(plugURL+target, "name", name, "host", host, "port", fmt.Sprint(other.port), "type", "ssh-ed25519", "fingerprint", key, "changed", "yes")
			code(t, w, want)
			hasNot(t, w, append(blockSecrets, "Megbízom", key)...)
			if want == 400 {
				has(t, w, "Ezt a szervert ez a plugin nem érheti el")
				if r := s.lastAudit(t); r.Action != "host key fetch" || r.Result != "refused" || !strings.Contains(r.Args, `name="orders" host="`) || len(r.Args) > 300 {
					t.Errorf("audit row %+v", r)
				}
			}
		}
	}
	for _, host := range []string{"", "127.0.0.2", "10.0.0.5", "localhost", "::1", "::ffff:127.0.0.1", "127.0.0.01", "127.1", "2130706433", "127.0.0.1:22", "127.0.0.1%lo0", "127.0.0.1 -x", "-oProxyCommand=x", "127.0.0.1/8", strings.Repeat("a", 5000)} {
		refused("orders", host, 400)
	}
	// Without a usable ssh block there is nothing to ask.
	block := func(name string, kv ...any) obj {
		o := obj{"name": name, "allow": []string{"ssh"}, "ssh": reach(h.port)}
		for i := 0; i < len(kv); i += 2 {
			o[kv[i].(string)] = kv[i+1]
		}
		return o
	}
	s.orders(t, reach(h.port), block("plain", "allow", []string{}), block("keyless", "ssh", reach(h.port, "identityFile", "ssh/keys/none")), block("orders", "ssh", reach(other.port)))
	for _, name := range []string{"plain", "keyless", "nope", ""} {
		refused(name, "127.0.0.1", 404)
	}
	n := 0
	for i, name := range []string{"orders", "plain", "keyless", "orders"} {
		n += strings.Count(p.get(plugURL+fmt.Sprintf("?name=%s&n=%d", name, i)).Body.String(), `action="`+plugURL+`/check"`)
	}
	if n != 1 {
		t.Errorf("%d forms", n)
	}
	if h.conns.Load() != 0 || other.conns.Load() != 0 {
		t.Fatal("a host was contacted")
	}

	// What the form says about the port does not count.
	has(t, p.post(plugURL+"/check", "name", "orders", "host", "127.0.0.1", "port", fmt.Sprint(other.port)), key)
	// The block may change before the answer to the question.
	s.orders(t, reach(h.port, "allowedCIDRs", []string{"10.77.0.0/16"}))
	refused("orders", "127.0.0.1", 400)
	if s.known(t) != "" || other.conns.Load() != 0 {
		t.Error("a host was trusted")
	}
}

func TestPluginHostNeedsTheSameKey(t *testing.T) {
	s, h, p := plugged(t)
	shown := h.present(t)
	has(t, p.post(plugURL+"/check", "name", "orders", "host", "127.0.0.1"), shown)
	now := h.present(t)
	form := hostForm(now)
	form[5] = "ssh-rsa"
	for _, form := range [][]string{hostForm(shown), hostForm(shown, "changed", "yes"), hostForm(""), form} {
		w := p.post(plugURL+"/trust", form...)
		code(t, w, 409)
		has(t, w, now)
		hasNot(t, w, "jóváhagyva")
	}
	if s.known(t) != "" {
		t.Errorf("known_hosts: %s", s.known(t))
	}
}

func TestPluginHostRightsAreReadAfterTheAnswer(t *testing.T) {
	for _, loss := range []string{"demoted", "disabled", "signed out"} {
		for _, action := range []string{"/trust", "/check"} {
			s, h, p := plugged(t)
			key, want := h.present(t), 401
			lose := sync.OnceFunc(func() {
				var err error
				switch loss {
				case "demoted":
					sc := store.Scope{Kind: "project", ID: "shop"}
					m, _ := s.st.Members(sc)
					err = s.st.DeleteMember(sc, m[0].ID)
				case "disabled":
					err = s.st.SetDisabled(p.user.ID, true)
				default:
					err = s.st.DeleteSession(p.session())
				}
				if err != nil {
					t.Error(err)
				}
			})
			h.asked.Store(&lose)
			if loss == "demoted" {
				want = 404
			}
			w := p.post(plugURL+action, hostForm(key)...)
			if w.Code != want || strings.Contains(w.Body.String(), "SHA256") || s.known(t) != "" {
				t.Errorf("%s, %s: status %d, want %d; known %q", loss, action, w.Code, want, s.known(t))
			}
		}
	}
}

func TestPluginHostLimits(t *testing.T) {
	s, h, p := plugged(t)
	stall := make(chan struct{})
	release := sync.OnceFunc(func() { close(stall) })
	defer release()
	h.stall.Store(&stall)
	s.remoteWait = 50 * time.Millisecond
	w := p.post(plugURL+"/check", "name", "orders", "host", "127.0.0.1")
	code(t, w, 200)
	has(t, w, "hiba", "nem válaszolt")

	s.remoteWait = time.Minute
	before := h.conns.Load()
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() { p.post(plugURL+"/check", "name", "orders", "host", "127.0.0.1") })
	}
	for end := time.Now().Add(20 * time.Second); h.conns.Load() < before+2; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the checks do not run")
		}
	}
	for _, target := range []string{"/check", "/trust"} {
		w := p.post(plugURL+target, hostForm("x")...)
		code(t, w, 429)
		has(t, w, "Egyszerre legfeljebb 2")
	}
	release()
	wg.Wait()
}

// call calls a tool as an agent does.
func (s *site) call(t *testing.T, p *person, tool string, args obj) string {
	t.Helper()
	secret, _, err := s.st.CreateToken(p.user.ID, "laptop", 30)
	must(t, err)
	body, err := json.Marshal(obj{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": obj{"name": tool, "arguments": args}})
	must(t, err)
	r := httptest.NewRequest("POST", "/p/shop/mcp", strings.NewReader(string(body)))
	for k, v := range map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream", "Authorization": "Bearer " + secret, "Mcp-Protocol-Version": "2025-11-25"} {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	mcpapi.New(s.st, s.d.Manager, s.Accepts, s.log).ServeHTTP(w, r)
	code(t, w, 200)
	return w.Body.String()
}

// askServer asks the sshHost with the tool of the plugin orders.
func (s *site) askServer(t *testing.T, p *person) string {
	t.Helper()
	return s.call(t, p, "ask", obj{"host": "127.0.0.1"})
}

// The range of a plugin is for system administrators only, and every reader
// can make a plugin ask for an address outside it.
func TestAgentDoesNotLearnTheRange(t *testing.T) {
	s, h, p := plugged(t)
	rita := s.person(t, "rita", on("project", "shop", access.Reader))
	check := func(what, text string) {
		t.Helper()
		for _, no := range append(blockSecrets, s.d.Settings.DataDir) {
			if strings.Contains(text, no) {
				t.Errorf("%s: %q in %s", what, no, text)
			}
		}
	}
	for _, c := range []struct {
		tool string
		args obj
	}{{"ask", obj{"host": "10.9.9.9"}}, {"list_logs", obj{"parent": "webservers"}}, {"read_log_chunk", obj{"sourceId": "webservers/10.9.9.9"}}, {"follow_log", obj{"sourceId": "webservers/10.9.9.9"}}} {
		out := s.call(t, rita, c.tool, c.args)
		check(c.tool, out)
		for _, want := range []string{`"isError":true`, "10.9.9.9", "outside what this plugin may reach", "system administrator"} {
			if !strings.Contains(out, want) {
				t.Errorf("%s: no %q in %s", c.tool, want, out)
			}
		}
		if r := s.lastAudit(t); r.Action != c.tool || r.Result != "error" {
			t.Errorf("audit row %+v", r)
		}
	}
	w := p.get("/projects/shop/audit")
	has(t, w, "ask", "webservers/10.9.9.9")
	check("the audit page", w.Body.String())
	// One that asks while it loads fails; the log says only that.
	s.pluginFile(t, "orders", `mcp.ssh("10.9.9.9") return { api_version = 1 }`)
	s.orders(t, reach(h.port, "user", "app"))
	if !strings.Contains(s.log.String(), "plugin orders: load failed") {
		t.Error("the plugin was loaded")
	}
	check("hub.log", s.log.String())
	check("the plugins page", p.get(plugURL).Body.String())
	check("the plugin's page", p.get(plugURL+"?name=orders").Body.String())
	if h.conns.Load() != 0 {
		t.Error("a host was contacted")
	}
}

// ssh quotes the files it uses. An agent gets the rest of what it says.
func TestAgentGetsNoPathOfTheHub(t *testing.T) {
	needSSH(t)
	s, h, p := plugged(t)
	s.orders(t, reach(h.port, "user", "app"))
	s.trust(t, h)
	see := func(out string, want ...string) {
		t.Helper()
		for _, w := range append(want, `"isError":true`) {
			if !strings.Contains(out, w) {
				t.Errorf("no %q in %s", w, out)
			}
		}
		for _, no := range []string{s.d.Settings.DataDir, "ssh/keys", "known_hosts", "mlvhub", "PRIVATE"} {
			if strings.Contains(out, no) {
				t.Errorf("%q in %s", no, out)
			}
		}
	}
	h.reply.Store(&sshReply{stderr: "disk trouble in /var/log/x\nsee " + s.paths(t, "shop").KnownHosts() + "\n", status: 3})
	see(s.askServer(t, p), "127.0.0.1: exit status 3: disk trouble in /var/log/x")
	// Without a mux master of the calls before.
	h2 := newSSHHost(t, "")
	s.orders(t, reach(h2.port, "user", "app"))
	s.trust(t, h2)
	must(t, os.WriteFile(filepath.Join(s.paths(t, "shop").Keys(), "deploy"), []byte("-----BEGIN OPENSSH PRIVATE KEY-----\nx\n-----END OPENSSH PRIVATE KEY-----\n"), 0o600))
	see(s.askServer(t, p), "cannot reach 127.0.0.1: ", "Permission denied")
}

// An agent learns who has to do what about a host key, and no path. After the
// approval the same call works.
func TestAgentLearnsWhoApprovesAHost(t *testing.T) {
	needSSH(t)
	s, h, p := plugged(t)
	for _, c := range []struct {
		strict bool
		what   string
	}{{true, "not approved"}, {true, "has changed"}, {false, "has changed"}} {
		s.orders(t, reach(h.port, "strictHostKeyChecking", c.strict))
		key := h.present(t)
		out := s.askServer(t, p)
		for _, want := range []string{`"isError":true`, "cannot reach 127.0.0.1: ", c.what, "admin of the project", "plugins page"} {
			if !strings.Contains(out, want) {
				t.Errorf("strict %t, %s: no %q in %s", c.strict, c.what, want, out)
			}
		}
		for _, no := range []string{s.d.Settings.DataDir, "known_hosts", "@@@", "ssh/keys", "SHA256"} {
			if strings.Contains(out, no) {
				t.Errorf("strict %t, %s: %q in %s", c.strict, c.what, no, out)
			}
		}
		code(t, p.post(plugURL+"/trust", hostForm(key, "changed", "yes")...), 200)
	}
	if h.logins.Load() != 0 {
		t.Error("the hub logged in to a host that was not approved")
	}
	s.askWorks(t, h)
}

// askWorks checks that the tool works with the key that is trusted now.
func (s *site) askWorks(t *testing.T, h *sshHost) {
	t.Helper()
	// The test server lets in the user app only.
	s.orders(t, reach(h.port, "user", "app"))
	if out := s.askServer(t, s.person(t, "rita", on("project", "shop", access.Reader))); !strings.Contains(out, "hello from the server") {
		t.Errorf("after the approval: %s", out)
	}
}

func TestKeysPageListsOtherTrustedHosts(t *testing.T) {
	s := newOffice(t)
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	s.sources(t, "shop", sshSource("web", "host", "10.0.0.9", "port", 22))
	hasNot(t, p.get("/projects/shop/keys"), "További jóváhagyott szerverek")

	key := func() (string, string) {
		k := newHostKey(t).PublicKey()
		return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k))), ssh.FingerprintSHA256(k)
	}
	source, sourceFP := key()
	other, otherFP := key()
	pattern, patternFP := key()
	must(t, os.WriteFile(s.paths(t, "shop").KnownHosts(), []byte("10.0.0.9 "+source+"\n[10.77.0.5]:2222 "+other+"\n10.78.* "+pattern+"\n"), 0o600))
	w := p.get("/projects/shop/keys")
	code(t, w, 200)
	checkPage(t, "keys", w)
	has(t, w, "További jóváhagyott szerverek", "10.77.0.5:2222", otherFP, sourceFP, "1 további sora")
	hasNot(t, w, "10.78", patternFP)
	if n := strings.Count(w.Body.String(), "10.0.0.9:22"); n != 1 {
		t.Errorf("the source's host is listed %d times", n)
	}
	k, err := project.ReadKnownHosts(s.paths(t, "shop"))
	must(t, err)
	if len(k.Keys("10.77.0.5", 2222)) != 1 {
		t.Error("the key is not trusted")
	}
}
