package web

import (
	"encoding/json"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/hub/access"
	"github.com/skromesch/mcplogview-go/internal/hub/mcpapi"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

func digestOf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	m := digestField.FindStringSubmatch(w.Body.String())
	if m == nil {
		t.Fatalf("no digest: %s", w.Body)
	}
	return m[1]
}

func (s *site) paths(t *testing.T, id string) project.Paths {
	t.Helper()
	p, err := s.d.Manager.Paths(id)
	must(t, err)
	return p
}

// file is the project's config file, "" for none.
func (s *site) file(t *testing.T, id string) string {
	t.Helper()
	b, err := os.ReadFile(s.paths(t, id).Config())
	if !os.IsNotExist(err) {
		must(t, err)
	}
	return string(b)
}

func (s *site) key(t *testing.T, id, name string) project.KeyInfo {
	t.Helper()
	k, err := project.GenerateKey(s.paths(t, id), name)
	must(t, err)
	return k
}

type obj = map[string]any

// sources writes a config file with these sources.
func (s *site) sources(t *testing.T, id string, sources ...obj) {
	t.Helper()
	b, err := json.Marshal(obj{"sources": sources})
	must(t, err)
	s.broken(t, id, string(b))
}

func sshSource(id string, kv ...any) obj {
	o := obj{"type": "ssh", "id": id, "label": "The " + id, "description": "About " + id, "host": "127.0.0.1", "port": 1, "user": "app", "identityFile": "ssh/keys/deploy", "path": "/var/log/" + id + ".log"}
	for i := 0; i < len(kv); i += 2 {
		o[kv[i].(string)] = kv[i+1]
	}
	return o
}

// logFolder grants a new folder with app.log to a project.
func (s *site) logFolder(t *testing.T, id string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	must(t, os.WriteFile(filepath.Join(dir, "app.log"), []byte("line\n"), 0o600))
	must(t, s.st.SetGrants(id, store.Grants{Roots: []string{dir}, Containers: []string{"web-1"}}))
	return dir
}

// served asks list_logs of the MCP endpoint, as a client does.
func (s *site) served(t *testing.T, p *person, id string) string {
	t.Helper()
	secret, _, err := s.st.CreateToken(p.user.ID, "laptop", 30)
	must(t, err)
	r := httptest.NewRequest("POST", "/p/"+id+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_logs","arguments":{}}}`))
	for k, v := range map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream", "Authorization": "Bearer " + secret, "Mcp-Protocol-Version": "2025-11-25"} {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	mcpapi.New(s.st, s.d.Manager, s.Accepts, s.log).ServeHTTP(w, r)
	code(t, w, 200)
	return w.Body.String()
}

// lastChange is the latest audit row that is not a call over MCP.
func (s *site) lastChange(t *testing.T) store.AuditRow {
	t.Helper()
	for _, r := range s.audit(t) {
		if r.Token == "" {
			return r
		}
	}
	return store.AuditRow{}
}

const srcURL = "/projects/shop/sources"

// The manager does not poll in these tests, so what MCP shows is due to the
// refresh after each change.
func TestSourceChanges(t *testing.T) {
	s := newOffice(t)
	dir := s.logFolder(t, "shop")
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	serves := func(want ...string) {
		t.Helper()
		got := s.served(t, p, "shop")
		for _, w := range want {
			if absent, no := strings.CutPrefix(w, "!"); strings.Contains(got, absent) == no {
				t.Errorf("list_logs, %s: %s", w, got)
			}
		}
	}
	audited := func(action, source, args string) {
		t.Helper()
		if r := s.lastChange(t); r.Action != action || r.Source != source || r.Project != "shop" || r.User != p.user.ID || r.Result != "ok" || !strings.Contains(r.Args, args) || strings.Contains(r.Args, dir) {
			t.Errorf("audit row %+v", r)
		}
	}
	serves("!orders")

	w := p.get(srcURL + "/new")
	code(t, w, 200)
	redirect(t, p.post(srcURL, "digest", digestOf(t, w), "type", "local", "id", "orders", "label", "Orders", "description", "All\r\norders", "hint", "", "path", filepath.Join(dir, "app.log")), srcURL+"?done=source-added")
	serves("orders", "Orders")
	audited("source add", "orders", "type=local")
	has(t, p.get(srcURL+"?id=orders&done=source-added"), "A forrást felvetted", "orders", "All\norders", "bekapcsolva")

	w = p.get(srcURL + "/edit?id=orders&n=0")
	has(t, w, `value="orders"`, `value="Orders"`, filepath.Join(dir, "app.log"))
	redirect(t, p.post(srcURL+"/edit", "digest", digestOf(t, w), "old", "orders", "n", "0", "type", "local", "id", "sales", "label", "Sales", "path", filepath.Join(dir, "app.log")), srcURL+"?done=saved")
	serves("sales", "!orders", "!Orders")
	audited("source edit", "sales", `from="orders"`)
	if r := s.lastChange(t); !strings.Contains(r.Args, `to="sales"`) || !strings.Contains(r.Args, "description") {
		t.Errorf("args %q", r.Args)
	}

	// A copy is saved like a new source, so it needs an id of its own.
	w = p.get(srcURL + "/copy?id=sales&n=0")
	has(t, w, `value="Sales"`, filepath.Join(dir, "app.log"))
	hasNot(t, w, `value="sales"`)
	form := []string{"digest", digestOf(t, w), "type", "local", "label", "Sales two", "path", filepath.Join(dir, "app.log")}
	before := s.file(t, "shop")
	code(t, p.post(srcURL, append(form, "id", "")...), 400)
	w = p.post(srcURL, append(form, "id", "sales")...)
	code(t, w, 400)
	has(t, w, "Ez az azonosító már", "Sales two")
	if s.file(t, "shop") != before {
		t.Error("the refused copy was saved")
	}
	redirect(t, p.post(srcURL, append(form, "id", "sales-2")...), srcURL+"?done=source-added")
	serves(`sales`, "sales-2")

	act := func(what string, kv ...string) *httptest.ResponseRecorder {
		t.Helper()
		return p.post(srcURL+"/"+what, append([]string{"digest", digestOf(t, p.get(srcURL+"?id=sales-2&n=1")), "id", "sales-2", "n", "1"}, kv...)...)
	}
	redirect(t, act("disabled", "value", "1"), srcURL+"?done=source-disabled")
	serves("sales", "!sales-2")
	audited("source disable", "sales-2", "")
	has(t, p.get(srcURL), "sales-2", "kikapcsolva")
	redirect(t, act("disabled", "value", "0"), srcURL+"?done=source-enabled")
	serves("sales-2")
	audited("source enable", "sales-2", "")

	w = act("delete")
	code(t, w, 200)
	has(t, w, "sales-2", `name="confirm"`)
	serves("sales-2")
	redirect(t, act("delete", "confirm", "yes"), srcURL+"?done=source-deleted")
	serves("sales", "!sales-2")
	audited("source delete", "sales-2", "")
}

func TestRefusedSourceLeavesTheFile(t *testing.T) {
	s := newOffice(t)
	dir := s.logFolder(t, "shop")
	s.key(t, "shop", "deploy")
	s.key(t, "vault", "other")
	s.sources(t, "shop", sshSource("web"))
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	before, digest := s.file(t, "shop"), digestOf(t, p.get(srcURL+"/new"))
	secret := filepath.Join(t.TempDir(), "secret.log")
	must(t, os.WriteFile(secret, nil, 0o600))
	good := map[string]string{"type": "ssh", "id": "entered-id", "label": "Entered label", "description": "Entered text", "host": "10.0.0.5", "port": "22", "user": "app", "identityFile": "ssh/keys/deploy", "path": "/var/log/x.log"}
	for name, c := range map[string]struct {
		change map[string]string
		msg    string
	}{
		"id":                {map[string]string{"id": "a b"}, "Az azonosító"},
		"no label":          {map[string]string{"label": " "}, "megnevezés"},
		"host":              {map[string]string{"host": "-oProxyCommand=x"}, "hoszt"},
		"user":              {map[string]string{"user": "a b"}, "felhasználónév"},
		"port":              {map[string]string{"port": "70000"}, "port"},
		"port text":         {map[string]string{"port": "ssh"}, "port"},
		"no key":            {map[string]string{"identityFile": ""}, "ssh/keys"},
		"foreign key":       {map[string]string{"identityFile": s.paths(t, "vault").Keys() + "/other"}, "ssh/keys"},
		"type":              {map[string]string{"type": "ftp"}, "forrástípus"},
		"path":              {map[string]string{"path": ""}, "útvonal"},
		"local outside":     {map[string]string{"type": "local", "path": secret}, "engedélyezett mappában"},
		"local traversal":   {map[string]string{"type": "local", "path": dir + "/../x.log"}, "engedélyezett mappában"},
		"local data folder": {map[string]string{"type": "local", "path": "ssh/keys/deploy"}, "engedélyezett mappában"},
		"container":         {map[string]string{"type": "docker", "host": "", "user": "", "port": "", "identityFile": "", "container": "db-9"}, "konténer"},
		"docker, no host":   {map[string]string{"type": "docker", "host": "", "container": "web-1"}, "hoszt"},
		"taken id":          {map[string]string{"id": "web"}, "Ez az azonosító már"},
		"long":              {map[string]string{"label": strings.Repeat("x", 3000)}, "túl hosszú"},
		"not utf-8":         {map[string]string{"label": "a\xff"}, "érvénytelen"},
	} {
		for _, edit := range []bool{false, true} {
			if edit && name == "taken id" {
				continue
			}
			target, kv := srcURL, []string{"digest", digest}
			if edit {
				target, kv = srcURL+"/edit", append(kv, "old", "web", "n", "0")
			}
			for k, v := range good {
				if c, ok := c.change[k]; ok {
					v = c
				}
				kv = append(kv, k, v)
			}
			if c.change["container"] != "" {
				kv = append(kv, "container", c.change["container"])
			}
			w := p.post(target, kv...)
			if w.Code != 400 {
				t.Errorf("%s: %d", name, w.Code)
			}
			has(t, w, c.msg, "Entered text", `value="`+digest+`"`)
			hasNot(t, w, s.d.Settings.DataDir+"/hub")
			if s.file(t, "shop") != before {
				t.Fatalf("%s: the file changed", name)
			}
		}
	}
	if r := s.audit(t); len(r) != 0 {
		t.Errorf("audit rows %+v", r)
	}
}

func TestSourceConflict(t *testing.T) {
	s := newOffice(t)
	s.key(t, "shop", "deploy")
	s.sources(t, "shop", sshSource("web"), sshSource("db"))
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	old := digestOf(t, p.get(srcURL+"?id=web"))
	s.sources(t, "shop", sshSource("db"), sshSource("api"))
	before := s.file(t, "shop")
	for _, c := range [][]string{
		{"", "type", "ssh", "id", "new", "label", "Mine", "host", "h", "user", "u", "identityFile", "ssh/keys/deploy", "path", "/x"},
		{"/edit", "old", "web", "n", "0", "type", "ssh", "id", "web", "label", "Mine", "host", "h", "user", "u", "identityFile", "ssh/keys/deploy", "path", "/x"},
		{"/disabled", "id", "db", "n", "1", "value", "1"}, {"/delete", "id", "db", "n", "1", "confirm", "yes"},
	} {
		w := p.post(srcURL+c[0], append(c[1:], "digest", old)...)
		code(t, w, 409)
		has(t, w, "A beállítás közben megváltozott, töltsd újra")
		if c[0] == "" || c[0] == "/edit" {
			has(t, w, "Mine", `value="`+old+`"`)
		}
	}
	if s.file(t, "shop") != before || len(s.audit(t)) != 0 {
		t.Error("something changed")
	}
	code(t, p.get(srcURL+"/edit?id=web&n=0"), 404)
	code(t, p.get(srcURL+"/copy?id=web"), 404)
	// The place is a hint only; the id decides.
	has(t, p.get(srcURL+"/edit?id=api&n=0"), `value="The api"`)
}

// An edit changes what the form knows and nothing else.
func TestEditKeepsTheRest(t *testing.T) {
	s := newOffice(t)
	s.key(t, "shop", "deploy")
	s.broken(t, "shop", `{"skillsDir":"log-skills","custom":{"a":1},"sources":[{"type":"ssh","id":"web","label":"Web","host":"10.0.0.5","user":"app","identityFile":"ssh/keys/deploy","path":"/var/log/web.log","strictHostKeyChecking":true,"disabled":true,"team":["x",1]}],"plugins":[]}`)
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	w := p.get(srcURL + "/edit?id=web&n=0")
	redirect(t, p.post(srcURL+"/edit", "digest", digestOf(t, w), "old", "web", "n", "0", "type", "ssh", "id", "front", "label", "Front", "host", "10.0.0.5", "port", "", "user", "app", "identityFile", "ssh/keys/deploy", "path", "/var/log/web.log"), srcURL+"?done=saved")
	var f struct {
		SkillsDir string
		Custom    obj
		Sources   []obj
	}
	must(t, json.Unmarshal([]byte(s.file(t, "shop")), &f))
	if f.SkillsDir != "log-skills" || f.Custom["a"] != 1.0 || len(f.Sources) != 1 {
		t.Fatalf("%+v", f)
	}
	want := obj{"type": "ssh", "id": "front", "label": "Front", "host": "10.0.0.5", "port": 22.0, "user": "app", "identityFile": "ssh/keys/deploy", "path": "/var/log/web.log",
		"strictHostKeyChecking": true, "disabled": true, "team": []any{"x", 1.0}}
	if got := f.Sources[0]; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
}

func TestReaderSeesNoHosts(t *testing.T) {
	s := newOffice(t)
	s.key(t, "shop", "deploy")
	s.sources(t, "shop", sshSource("web", "host", "10.1.2.3", "user", "svcuser", "path", "/opt/hidden/x.log", "hint", "Secret hint"), sshSource("off", "disabled", true, "host", "10.1.2.4"), sshSource("bad", "user", "a b"))
	p := s.person(t, "rita", on("project", "shop", access.Reader))
	w := p.get(srcURL)
	code(t, w, 200)
	has(t, w, "web", "The web", "About web")
	hasNot(t, w, "10.1.2", "svcuser", "/opt/hidden", "deploy", "Secret hint", "felhasználónév", `name="digest"`, srcURL+"/", "/projects/shop/keys", "Ellenőrzés")
	hasNot(t, w, "The off", "The bad") // these serve no reader
	w = p.get(srcURL + "?id=web")
	code(t, w, 200)
	has(t, detailOf(t, w), "web", "The web", "About web")
	hasNot(t, w, "10.1.2", "svcuser", "/opt/hidden", "deploy", "Secret hint", "felhasználónév", `name="digest"`, srcURL+"/", "/projects/shop/keys", "Ellenőrzés", "The off", "The bad")
	for _, target := range []string{srcURL + "/new", srcURL + "/edit?id=web", srcURL + "/copy?id=web", "/projects/shop/keys"} {
		w := p.get(target)
		code(t, w, 403)
		hasNot(t, w, "10.1.2")
	}
	s.broken(t, "shop", "{")
	w = p.get(srcURL)
	code(t, w, 200)
	hasNot(t, w, "JSON", "mcplogview.json")
}

func TestSourceList(t *testing.T) {
	s := newOffice(t)
	s.key(t, "shop", "deploy")
	var conns atomic.Int32
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			c.Close()
		}
	}()
	port := l.Addr().(*net.TCPAddr).Port
	var all []obj
	for i := range 100 {
		all = append(all, sshSource(fmt.Sprintf("node-%03d", i), "port", port))
	}
	all[3]["disabled"] = true
	all[4]["user"] = "a b"
	all = append(all, sshSource("node-000", "label", "Second one"))
	s.sources(t, "shop", all...)
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	w := p.get(srcURL)
	code(t, w, 200)
	has(t, w, "node-000", "node-099", "kikapcsolva", "nem működik", "data-filter")
	for n, want := range map[int][]string{50: {fmt.Sprintf("app@127.0.0.1:%d", port), "/var/log/node-050.log", "bekapcsolva"}, 3: {"kikapcsolva"},
		4: {"A felhasználónév hiányzik vagy érvénytelen."}, 100: {"Ez az azonosító már szerepel egy korábbi forrásnál.", "Second one"}} {
		w := p.get(srcURL + fmt.Sprintf("?id=node-%03d&n=%d", n%100, n))
		code(t, w, 200)
		has(t, detailOf(t, w), want...)
		checkPage(t, "source", w)
	}
	if n := strings.Count(w.Body.String(), `class="item"`); n != 101 {
		t.Errorf("%d rows", n)
	}
	if n := conns.Load(); n != 0 {
		t.Errorf("%d connections", n)
	}
	checkPage(t, "sources", w)

	// The second source of the same id can be corrected and deleted.
	w = p.get(srcURL + "/edit?id=node-000&n=100")
	has(t, w, `value="Second one"`)
	form := []string{"digest", digestOf(t, w), "old", "node-000", "n", "100", "type", "ssh", "label", "Second one", "host", "127.0.0.1", "user", "app", "identityFile", "ssh/keys/deploy", "path", "/x"}
	code(t, p.post(srcURL+"/edit", append(form, "id", "node-000")...), 400)
	redirect(t, p.post(srcURL+"/edit", append(form, "id", "extra")...), srcURL+"?done=saved")
	if st := s.d.Manager.Status("shop"); st.Sources != 100-2+1 {
		t.Errorf("status %+v", st)
	}
	redirect(t, p.post(srcURL+"/delete", "digest", digestOf(t, p.get(srcURL+"?id=extra")), "id", "extra", "n", "100", "confirm", "yes"), srcURL+"?done=source-deleted")
	if f := s.file(t, "shop"); strings.Contains(f, "extra") || !strings.Contains(f, "node-000") {
		t.Error("the wrong source was deleted")
	}
	// A source that breaks a rule cannot be switched on.
	redirect(t, p.post(srcURL+"/disabled", "digest", digestOf(t, p.get(srcURL+"?id=node-004")), "id", "node-004", "n", "4", "value", "1"), srcURL+"?done=source-disabled")
	w = p.post(srcURL+"/disabled", "digest", digestOf(t, p.get(srcURL+"?id=node-004")), "id", "node-004", "n", "4", "value", "0")
	code(t, w, 400)
	has(t, w, "A felhasználónév hiányzik vagy érvénytelen.")
}

func TestSourcesOfABrokenFile(t *testing.T) {
	s := newOffice(t)
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	s.broken(t, "shop", "{")
	w := p.get(srcURL)
	code(t, w, 200)
	has(t, w, "hibás JSON")
	hasNot(t, w, srcURL+"/new", s.d.Settings.DataDir)
	code(t, p.get(srcURL+"/new"), 409)
	w = p.post(srcURL, "digest", "", "type", "ssh", "id", "x", "label", "Mine", "host", "h", "user", "u", "path", "/x")
	code(t, w, 409)
	if s.file(t, "shop") != "{" {
		t.Error("the file changed")
	}
	s.broken(t, "shop", `{"sources":[{"id":"x","label":"X","port":"y"},{"id":"z","label":"Z","path":"/z"}]}`)
	w = p.get(srcURL)
	has(t, w, "x", "z", "formátuma hibás")
	hasNot(t, w, srcURL+"/edit", srcURL+"/new")
}

func TestIdentityFileChoice(t *testing.T) {
	s := newOffice(t)
	s.key(t, "shop", "deploy")
	s.key(t, "shop", "backup")
	must(t, os.WriteFile(filepath.Join(s.paths(t, "shop").Keys(), "notes"), []byte("x"), 0o600))
	s.key(t, "vault", "foreign")
	s.sources(t, "shop", sshSource("web"), sshSource("odd", "identityFile", "./ssh/keys/deploy"), sshSource("gone", "identityFile", "ssh/keys/lost"))
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	w := p.get(srcURL + "/edit?id=web")
	has(t, w, `<option value="ssh/keys/deploy" selected>`, `<option value="ssh/keys/backup">`)
	hasNot(t, w, "ssh/keys/notes", "foreign")
	has(t, p.get(srcURL+"/edit?id=odd"), `<option value="./ssh/keys/deploy" selected>`)
	s.sources(t, "shop", sshSource("web", "type", "ftp"), sshSource("gone", "identityFile", "ssh/keys/lost"))
	has(t, p.get(srcURL+"/edit?id=web"), `<option value="ftp" selected>`)
	has(t, p.get(srcURL+"/edit?id=gone"), `<option value="ssh/keys/lost" selected>`, "nincs ilyen kulcs")
}

func TestSourceTextIsEscaped(t *testing.T) {
	s := newOffice(t)
	const evil = `"><script>alert(1)</script>`
	s.sources(t, "shop", sshSource(evil, "label", evil, "description", evil, "host", evil, "user", evil, "path", evil, "identityFile", evil), sshSource("ok", "label", evil, "description", evil))
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	q := "?n=0&id=" + "%22%3E%3Cscript%3Ealert(1)%3C%2Fscript%3E"
	const browse = 4
	for i, w := range []*httptest.ResponseRecorder{p.get(srcURL), p.get(srcURL + "/edit" + q), p.get(srcURL + "/copy" + q),
		p.post(srcURL+"/check", "id", evil, "n", "0"), p.post(srcURL+"/browse", "type", "ssh", "host", evil, "dir", evil),
		p.post(srcURL+"/delete", "id", evil, "n", "0", "digest", digestOf(t, p.get(srcURL+q))), p.get(srcURL + q),
		s.person(t, "rita", on("project", "shop", access.Reader)).get(srcURL)} {
		want := http.StatusOK
		if i == browse {
			want = http.StatusBadRequest
		}
		if w.Code != want || strings.Contains(w.Body.String(), "<script>") || !strings.Contains(html.UnescapeString(w.Body.String()), "script") && i != browse {
			t.Errorf("page %d: %d %s", i, w.Code, w.Body)
		}
	}
}
