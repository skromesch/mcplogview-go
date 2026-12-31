package web

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/hub/access"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/pluginmgr"
)

const plugURL = "/projects/shop/plugins"

// echoPlugin has one source, by which list_logs shows that it runs.
func echoPlugin(name string) string {
	return `return { api_version = 1, setup = function()
  mcp.source.register{ id = "` + name + `", label = "Echo", children = function() return {} end, read = function() return { lines = {} } end }
end }`
}

// pluginRepo stands for a repository whose only file is init.lua.
func pluginRepo(commit, lua string) project.PluginFetch {
	return func(_ context.Context, _ pluginmgr.Repo, dir string) (string, error) {
		return commit, os.WriteFile(filepath.Join(dir, "init.lua"), []byte(lua), 0o600)
	}
}

func (s *site) pluginFile(t *testing.T, name, lua string) string {
	t.Helper()
	path := filepath.Join(s.paths(t, "shop").Plugins(), name, "init.lua")
	must(t, os.MkdirAll(filepath.Dir(path), 0o700))
	must(t, os.WriteFile(path, []byte(lua), 0o600))
	return path
}

func gitPlugin(name string) string {
	return `{"sources":[],"plugins":[{"name":"` + name + `","git":"https://git.example/` + name + `.git","ref":"v1"}]}`
}

// A project admin learns how the plugins are doing and nothing else.
func TestPluginsForAProjectAdmin(t *testing.T) {
	s := newOffice(t)
	s.pluginFile(t, "good", echoPlugin("echo"))
	s.pluginFile(t, "crash", `error("SECRET-TEXT in /srv/hub/x")`)
	s.broken(t, "shop", `{"plugins":[{"name":"good","opts":{"password":"SECRET-OPT"},"git":"https://git.example/SECRET-REPO.git","ref":"SECRET-REF"},
		{"name":"crash"},{"name":"lost"},{"name":"off","enabled":false},{"name":"refused","allow":["fs"],"fs":{"roots":["/srv/SECRET-DIR"]}},{"name":"good"},{"name":3}]}`)
	secret := []string{"SECRET", s.d.Settings.DataDir, "HUB_PLUGIN_GIT_HOSTS", "git.example"}
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	w := p.get(plugURL)
	code(t, w, 200)
	checkPage(t, "plugins", w)
	has(t, w, "good", "fut", "crash", "A plugin betöltése hibával leállt.", "lost", "A plugin fájlja nem található", "off", "kikapcsolva", "refused", "engedélyezett mappában", "(névtelen)")
	hasNot(t, w, append(secret, "<form method=\"post\" action=\""+plugURL, plugURL+"/", "<textarea", `name="digest"`, "Szinkron")...)
	hasNot(t, p.get("/projects/shop"), secret...)
	for i, c := range [][]string{{"good", "fut"}, {"crash", "A plugin betöltése hibával leállt."}, {"lost", "A plugin fájlja nem található"}, {"off", "kikapcsolva"},
		{"refused", "engedélyezett mappában"}, {"good", "nem működik"}, {"", "(névtelen)"}} {
		w := p.get(plugURL + fmt.Sprintf("?name=%s&n=%d", c[0], i))
		code(t, w, 200)
		checkPage(t, c[0], w)
		has(t, w, c...)
		hasNot(t, w, append(secret, "<form method=\"post\" action=\""+plugURL, plugURL+"/", "<textarea", `name="digest"`, "Szinkron")...)
	}
	if n := strings.Count(w.Body.String(), ">fut<"); n != 1 {
		t.Errorf("%d plugins run", n)
	}

	before := s.dump(t)
	for _, target := range []string{plugURL, plugURL + "/edit", plugURL + "/disabled", plugURL + "/delete", plugURL + "/sync"} {
		w := p.post(target, "digest", "x", "name", "good", "block", `{"name":"good"}`, "value", "1", "confirm", "yes")
		code(t, w, 403)
		hasNot(t, w, secret...)
	}
	for _, target := range []string{plugURL + "/new", plugURL + "/edit?name=good"} {
		w := p.get(target)
		code(t, w, 403)
		hasNot(t, w, secret...)
	}
	if s.dump(t) != before {
		t.Error("something changed")
	}

	s.broken(t, "shop", "{\n\"plugins\": SECRET }")
	w = p.get(plugURL)
	code(t, w, 200)
	has(t, w, "hibás JSON (2. sor)")
	hasNot(t, w, secret...)
}

func TestPluginChanges(t *testing.T) {
	s := newOffice(t)
	s.pluginFile(t, "echo", echoPlugin("echo-src"))
	p := s.sysadmin(t, "sam")
	reader := s.person(t, "rita", on("project", "shop", access.Reader))
	serves := func(want bool) {
		t.Helper()
		if got := s.served(t, reader, "shop"); strings.Contains(got, "echo-src") != want {
			t.Errorf("served %t, want %t: %s", !want, want, got)
		}
	}
	audited := func(action string) {
		t.Helper()
		if r := s.lastChange(t); r.Action != action || r.Project != "shop" || r.User != p.user.ID || r.Result != "ok" || r.Args != `name="echo"` {
			t.Errorf("audit row %+v", r)
		}
	}
	w := p.get(plugURL + "/new")
	code(t, w, 200)
	checkPage(t, "new", w)
	block := "{\r\n  \"name\": \"echo\",\r\n  \"x-Note\": {\"big\": 12345678901234567890, \"b\": 1},\r\n  \"opts\": {\"password\": \"SECRET\"}\r\n}"
	redirect(t, p.post(plugURL, "digest", digestOf(t, w), "block", block), plugURL+"?done=plugin-added")
	audited("plugin add")
	serves(false)
	has(t, p.get(plugURL+"?done=plugin-added"), "A plugint felvetted", "echo", "kikapcsolva")
	redirect(t, p.post(plugURL+"/disabled", "digest", s.digest(t, "shop"), "name", "echo", "value", "0"), plugURL+"?done=plugin-enabled")
	serves(true)

	w = p.get(plugURL + "/edit?name=echo")
	checkPage(t, "edit", w)
	has(t, w, `"x-Note": {`, `"big": 12345678901234567890`, "SECRET")
	redirect(t, p.post(plugURL+"/edit", "digest", digestOf(t, w), "name", "echo", "block", `{"name":"echo","x-Note":{"b":2},"instances":2}`), plugURL+"?done=saved")
	audited("plugin edit")
	if f := s.file(t, "shop"); !strings.Contains(f, `"x-Note"`) || strings.Contains(f, "SECRET") || strings.Count(f, `"echo"`) != 1 {
		t.Errorf("the file: %s", f)
	}
	serves(true)

	act := func(what string, kv ...string) *httptest.ResponseRecorder {
		t.Helper()
		return p.post(plugURL+"/"+what, append([]string{"digest", digestOf(t, p.get(plugURL+"?name=echo")), "name", "echo"}, kv...)...)
	}
	redirect(t, act("disabled", "value", "1"), plugURL+"?done=plugin-disabled")
	audited("plugin disable")
	serves(false)
	has(t, p.get(plugURL), "kikapcsolva")
	has(t, p.get(plugURL+"?name=echo"), "kikapcsolva", "Bekapcsolás")
	redirect(t, act("disabled", "value", "0"), plugURL+"?done=plugin-enabled")
	audited("plugin enable")
	serves(true)
	code(t, act("disabled", "value", "x"), 400)

	w = act("delete")
	code(t, w, 200)
	has(t, w, `name="confirm"`, "echo", "a projekt plugins mappájában maradnak")
	serves(true)
	redirect(t, act("delete", "confirm", "yes"), plugURL+"?done=plugin-deleted")
	audited("plugin delete")
	serves(false)
	if _, err := os.Stat(filepath.Join(s.paths(t, "shop").Plugins(), "echo", "init.lua")); err != nil {
		t.Errorf("the files are gone: %v", err)
	}
	code(t, p.post(plugURL+"/delete", "digest", s.digest(t, "shop"), "name", "echo", "confirm", "yes"), 404)
	for _, r := range s.audit(t) {
		if strings.Contains(r.Args, "SECRET") {
			t.Errorf("audit row %+v", r)
		}
	}
	if strings.Contains(s.log.String(), "SECRET") {
		t.Error("the log has a value of the block")
	}
}

func TestRefusedPluginBlock(t *testing.T) {
	s := newOffice(t)
	s.logFolder(t, "shop")
	s.broken(t, "shop", `{"plugins":[{"name":"demo"},{"name":"old","git":"https://elsewhere.example/x"}]}`)
	p := s.sysadmin(t, "sam")
	before, digest := s.file(t, "shop"), digestOf(t, p.get(plugURL+"/new"))
	for block, want := range map[string]string{
		`{"name":"%s",}`:                                       "hibás JSON (1. sor)",
		`{"name":"%s"} {"x":1}`:                                "hibás JSON",
		`[{"name":"%s"}]`:                                      "egyetlen JSON objektum",
		`{"name":"%s","name":"b"}`:                             "többször",
		`{"name":"%s","opts":{"a":1,"a":2}}`:                   "többször",
		`{"name":"%s","Enabled":false}`:                        "„enabled”",
		`{"name":"%s","allow":["fs"],"fs":{"roots":["/etc"]}}`: "engedélyezett mappában",
		`{"name":"%s","allow":["ssh"],"ssh":{"allowedCIDRs":["10.0.0.0/8"],"user":"app","identityFile":"/etc/hosts"}}`: "ssh/keys",
		`{"name":"%s","allow":["exec"]}`:                                    "érvénytelen",
		`{"name":"%s","instances":99}`:                                      "érvénytelen",
		`{"name":"%s","git":"https://git.example/x","ref":"--upload-pack"}`: "érvénytelen",
		`{"name":"%s","git":"https://evil.example/x"}`:                      "hosztja nincs",
		`{"name":"%s","git":"https://u:p@git.example/x"}`:                   "jelszó nélkül",
		`{"name":"%s","git":"ssh://git@git.example/x"}`:                     "csak https://",
		`{"name":"%s","git":"git@git.example:x"}`:                           "csak https://",
		`{"name":"%s","git":"ext::sh -c id"}`:                               "csak https://",
	} {
		for _, name := range []string{"fresh", "demo"} {
			target, kv := plugURL, []string{"digest", digest, "block", fmt.Sprintf(block, name)}
			if name == "demo" {
				target, kv = plugURL+"/edit", append(kv, "name", "demo")
			}
			w := p.post(target, kv...)
			if w.Code != 400 {
				t.Errorf("%s: %d", kv[3], w.Code)
			}
			has(t, w, want, kv[3], `value="`+digest+`"`)
			if s.file(t, "shop") != before {
				t.Fatalf("%s: the file changed", kv[3])
			}
		}
	}
	has(t, p.post(plugURL, "digest", digest, "block", `{"name":"demo"}`), "Ilyen nevű plugin már van")
	has(t, p.post(plugURL, "digest", digest, "block", `{"name":"../x"}`), "A plugin neve csak")
	has(t, p.post(plugURL+"/edit", "digest", digest, "name", "demo", "block", `{"name":"other"}`), "nem változtatható")
	code(t, p.post(plugURL+"/edit", "digest", digest, "name", "none", "block", `{"name":"none"}`), 404)
	w := p.post(plugURL, "digest", digest, "block", `{"name":"</textarea><script>x"}`)
	code(t, w, 400)
	checkPage(t, "escaped", w)
	if s.file(t, "shop") != before || len(s.audit(t)) != 0 {
		t.Error("something changed")
	}
	// An address that was there before the list of hosts can stay.
	redirect(t, p.post(plugURL+"/edit", "digest", digest, "name", "old", "block", `{"name":"old","git":"https://elsewhere.example/x","instances":1}`), plugURL+"?done=saved")
}

func TestPluginConflict(t *testing.T) {
	s := newOffice(t)
	s.broken(t, "shop", gitPlugin("demo"))
	p := s.sysadmin(t, "sam")
	old := digestOf(t, p.get(plugURL+"?name=demo"))
	s.broken(t, "shop", strings.Replace(gitPlugin("demo"), "v1", "v2", 1))
	s.fetch = func(context.Context, pluginmgr.Repo, string) (string, error) {
		t.Error("fetched")
		return "", errors.New("x")
	}
	before := s.dump(t)
	for target, block := range map[string]string{plugURL: `{"name":"typed"}`, plugURL + "/edit": `{"name":"demo","x":"typed"}`, plugURL + "/disabled": "", plugURL + "/delete": "", plugURL + "/sync": ""} {
		w := p.post(target, "digest", old, "name", "demo", "block", block, "value", "1", "confirm", "yes")
		code(t, w, 409)
		has(t, w, "A beállítás közben megváltozott, töltsd újra", block)
		if block != "" {
			has(t, w, `value="`+old+`"`) // sending it again must not overwrite
		}
	}
	if s.dump(t) != before {
		t.Error("something changed")
	}
}

// Blocks written by hand can be such that the editor would hit another one.
func TestOddPluginBlocks(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	s.broken(t, "shop", `{"plugins":[{"name":"a","NAME":"b"},{"name":"c","Enabled":false,"enabled":false},{"name":"d"},{"name":"d","x":1}]}`)
	w := p.get(plugURL + "?name=c")
	code(t, w, 200)
	digest := digestOf(t, w)
	for _, name := range []string{"a", "b"} {
		code(t, p.post(plugURL+"/delete", "digest", digest, "name", name, "confirm", "yes"), 404)
	}
	w = p.post(plugURL+"/disabled", "digest", digest, "name", "c", "value", "0")
	code(t, w, 400)
	has(t, w, "nem kapcsolható be", "„enabled”")
	code(t, p.post(plugURL, "digest", digest, "block", `{"name":"b"}`), 400)

	s.broken(t, "shop", `{"plugins":[{"name":"a"},7]}`)
	w = p.get(plugURL)
	has(t, w, "nem módosíthatók")
	hasNot(t, w, plugURL+"/new")
	digest = digestOf0(w) + digestOf0(p.get(plugURL+"?name=a"))
	before := s.file(t, "shop")
	code(t, p.get(plugURL+"/new"), 409)
	for _, target := range []string{"", "/edit", "/disabled", "/delete"} {
		if w := p.post(plugURL+target, "digest", s.digest(t, "shop"), "name", "a", "block", `{"name":"a"}`, "value", "1", "confirm", "yes"); w.Code < 400 {
			t.Errorf("%q: %d", target, w.Code)
		}
	}
	if s.file(t, "shop") != before || digest != "" {
		t.Error("the file changed, or the page has a digest")
	}
}

func TestPluginSync(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	reader := s.person(t, "rita", on("project", "shop", access.Reader))
	s.broken(t, "shop", gitPlugin("demo"))
	var asked []string
	version, commit := "one", strings.Repeat("a", 40)
	s.fetch = func(ctx context.Context, r pluginmgr.Repo, dir string) (string, error) {
		if d, ok := ctx.Deadline(); !ok || time.Until(d) > 2*time.Minute {
			t.Error("no time limit")
		}
		asked = append(asked, r.URL+" "+r.Ref)
		return pluginRepo(commit, echoPlugin("echo-"+version))(ctx, r, dir)
	}
	sync := func(kv ...string) *httptest.ResponseRecorder {
		t.Helper()
		return p.post(plugURL+"/sync", append([]string{"digest", digestOf(t, p.get(plugURL+"?name=demo")), "name", "demo"}, kv...)...)
	}
	w := p.get(plugURL + "?name=demo")
	has(t, w, "A plugin fájlja nem található", "git.example", "Szinkronizálás", plugURL+"/sync")
	redirect(t, sync(), plugURL+"?done=plugin-synced")
	if got := s.served(t, reader, "shop"); !strings.Contains(got, "echo-one") {
		t.Errorf("not served: %s", got)
	}
	r := s.lastChange(t)
	if r.Action != "plugin sync" || r.Result != "ok" || r.Args != `name="demo" host=git.example commit=`+commit {
		t.Errorf("audit row %+v", r)
	}
	w = p.get(plugURL + "?name=demo&done=plugin-synced")
	checkPage(t, "synced", w)
	has(t, w, commit[:12], "fut")

	// The new version runs, although the config is the same.
	version, commit = "two", strings.Repeat("b", 40)
	redirect(t, sync(), plugURL+"?done=plugin-synced")
	if got := s.served(t, reader, "shop"); !strings.Contains(got, "echo-two") || strings.Contains(got, "echo-one") {
		t.Errorf("the old version is served: %s", got)
	}
	if want := "https://git.example/demo.git v1"; len(asked) != 2 || asked[0] != want || asked[1] != want {
		t.Errorf("asked for %q", asked)
	}

	for name, c := range map[string]struct {
		err  error
		want string
	}{
		"ref":         {pluginmgr.ErrRef, "nincs ilyen ág"},
		"tree":        {pluginmgr.ErrTree, "szimbolikus link"},
		"none":        {pluginmgr.ErrNoPlugin, "init.lua"},
		"large":       {pluginmgr.ErrTooLarge, "túl nagy"},
		"no git":      {&exec.Error{Name: "git", Err: exec.ErrNotFound}, "nincs telepítve a git"},
		"sign-in":     {pluginmgr.ErrSignIn, "elutasította a belépést, vagy nincs ilyen repó"},
		"redirect":    {pluginmgr.ErrRedirect, "nem követ átirányítást"},
		"unreachable": {pluginmgr.ErrUnreachable, "nem éri el a repó hosztját"},
		"certificate": {pluginmgr.ErrCertificate, "SSL_CERT_FILE"},
		"no git repo": {pluginmgr.ErrNotGit, "nincs git repó"},
		"unknown":     {errors.New("remote said <b>HELLO</b> at " + s.d.Settings.DataDir), "nem tölthető le"},
	} {
		s.fetch = func(context.Context, pluginmgr.Repo, string) (string, error) { return "", c.err }
		w := sync()
		if w.Code != 400 {
			t.Errorf("%s: %d", name, w.Code)
		}
		has(t, w, c.want, "eddigi változata maradt")
		hasNot(t, w, "HELLO", s.d.Settings.DataDir)
		if r := s.lastChange(t); r.Action != "plugin sync" || r.Result != "error" || r.Args != `name="demo" host=git.example` {
			t.Errorf("%s: audit row %+v", name, r)
		}
	}
	s.fetch = func(_ context.Context, _ pluginmgr.Repo, dir string) (string, error) {
		return "c", errors.Join(os.WriteFile(filepath.Join(dir, "init.lua"), nil, 0o600), os.Symlink("/etc/hosts", filepath.Join(dir, "x")))
	}
	has(t, sync(), "csak közönséges fájlok")
	s.syncWait = time.Millisecond
	s.fetch = func(ctx context.Context, _ pluginmgr.Repo, _ string) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}
	has(t, sync(), "időkorlátot")
	if got := s.served(t, reader, "shop"); !strings.Contains(got, "echo-two") {
		t.Errorf("a failed sync took the plugin away: %s", got)
	}
}

// The address is checked when it is used, not only when it was entered.
func TestSyncChecksTheStoredBlock(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	s.fetch = func(_ context.Context, r pluginmgr.Repo, _ string) (string, error) {
		t.Errorf("fetched from %s", r.URL)
		return "", errors.New("x")
	}
	for _, git := range []string{"https://evil.example/x", "http://git.example/x", "ssh://git.example/x", "https://u:p@git.example/x", "https://git.example:444/x", "ext::sh", "/srv/x", ""} {
		s.broken(t, "shop", `{"plugins":[{"name":"demo","git":"`+git+`"}]}`)
		for _, target := range []string{plugURL, plugURL + "?name=demo"} {
			w := p.get(target)
			code(t, w, 200)
			hasNot(t, w, plugURL+"/sync")
		}
		w := p.post(plugURL+"/sync", "digest", s.digest(t, "shop"), "name", "demo", "confirm", "yes")
		code(t, w, 400)
	}
	s.broken(t, "shop", `{"plugins":[{"name":"demo","git":"https://git.example/x","ref":"-x"}]}`)
	code(t, p.post(plugURL+"/sync", "digest", s.digest(t, "shop"), "name", "demo"), 400)

	// Without a list every host is fine, but not every address.
	s.d.Settings.PluginGitHosts = nil
	for _, git := range []string{"http://git.example/x", "ssh://git.example/x", "https://u:p@git.example/x", "ext::sh", "/srv/x"} {
		s.broken(t, "shop", `{"plugins":[{"name":"demo","git":"`+git+`"}]}`)
		w := p.post(plugURL+"/sync", "digest", s.digest(t, "shop"), "name", "demo")
		code(t, w, 400)
		has(t, w, "csak https://", "Privát repóhoz hozzáférési tokent adj meg")
	}
	if len(s.audit(t)) != 0 {
		t.Errorf("audit rows %+v", s.audit(t))
	}
}

func TestSyncWithoutAListOfHosts(t *testing.T) {
	s := newOffice(t)
	s.d.Settings.PluginGitHosts = nil
	p := s.sysadmin(t, "sam")
	s.broken(t, "shop", `{"plugins":[{"name":"demo","git":"https://any.example/demo.git","subdir":"tools/logs"}]}`)
	w := p.get(plugURL + "?name=demo")
	checkPage(t, "any host", w)
	has(t, w, "any.example", "<code>tools/logs</code>", plugURL+"/sync")
	hasNot(t, w, "HUB_PLUGIN_GIT_HOSTS")
	redirect(t, s.act(t, p, "/sync", "demo"), plugURL+"?done=plugin-synced")
	hasNot(t, p.get(plugURL+"?name=demo"), "Eltérés")
	s.broken(t, "shop", `{"plugins":[{"name":"demo","git":"https://any.example/demo.git","subdir":"tools/other"}]}`)
	has(t, p.get(plugURL+"?name=demo"), "Eltérés")
	w = p.get(plugURL + "/new")
	has(t, w, `value="git"`, "https://gitlab.example/acme/tools.git")
	hasNot(t, w, "Engedélyezett hosztok")
	for _, sub := range []string{"/etc", "../x", "a/../b", `a\\b`, "a/"} {
		w := s.act(t, p, "/edit", "demo", "block", `{"name":"demo","git":"https://any.example/demo.git","subdir":"`+sub+`"}`)
		code(t, w, 400)
		has(t, w, "(subdir)")
	}
}

func TestSyncAsksBeforeReplacingCopiedFiles(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	file := s.pluginFile(t, "demo", echoPlugin("mine"))
	s.broken(t, "shop", gitPlugin("demo"))
	digest := s.digest(t, "shop")
	w := p.post(plugURL+"/sync", "digest", digest, "name", "demo")
	code(t, w, 200)
	has(t, w, `name="confirm" value="yes"`, `name="digest" value="`+digest+`"`, "demo")
	if b, _ := os.ReadFile(file); string(b) != echoPlugin("mine") {
		t.Error("replaced without a confirmation")
	}
	redirect(t, p.post(plugURL+"/sync", "digest", digest, "name", "demo", "confirm", "yes"), plugURL+"?done=plugin-synced")
	if b, _ := os.ReadFile(file); string(b) != echoPlugin("one") {
		t.Errorf("the file: %s", b)
	}
}

// A sync takes as long as the repository's host likes. What allowed it has to
// be true at its end, too.
func TestSyncIsCheckedAgainAtItsEnd(t *testing.T) {
	for name, c := range map[string]struct {
		during func(s *site, p *person) error
		want   int
	}{
		"demoted":    {func(s *site, p *person) error { return s.st.SetSysAdmin(p.user.ID, false) }, 404},
		"disabled":   {func(s *site, p *person) error { return s.st.SetDisabled(p.user.ID, true) }, 401},
		"signed out": {func(s *site, p *person) error { return s.st.DeleteSession(p.session()) }, 401},
		"other ref":  {func(s *site, _ *person) error { return s.write(strings.Replace(gitPlugin("demo"), "v1", "v2", 1)) }, 409},
		"other repo": {func(s *site, _ *person) error {
			return s.write(strings.Replace(gitPlugin("demo"), "demo.git", "x.git", 1))
		}, 409},
		"removed":     {func(s *site, _ *person) error { return s.write(`{"plugins":[]}`) }, 409},
		"broken file": {func(s *site, _ *person) error { return s.write(`{`) }, 409},
	} {
		s := newOffice(t)
		s.sysadmin(t, "sue") // so that sam is not the last one
		p := s.sysadmin(t, "sam")
		s.broken(t, "shop", gitPlugin("demo"))
		s.fetch = func(ctx context.Context, r pluginmgr.Repo, dir string) (string, error) {
			if err := c.during(s, p); err != nil {
				t.Error(err)
			}
			return pluginRepo("c", echoPlugin("late"))(ctx, r, dir)
		}
		w := p.post(plugURL+"/sync", "digest", s.digest(t, "shop"), "name", "demo")
		if w.Code != c.want {
			t.Errorf("%s: status %d, want %d", name, w.Code, c.want)
		}
		if _, err := os.Lstat(filepath.Join(s.paths(t, "shop").Plugins(), "demo")); err == nil {
			t.Errorf("%s: installed", name)
		}
		if r := s.lastAudit(t); r.Action != "plugin sync" || r.Result != "error" {
			t.Errorf("%s: audit row %+v", name, r)
		}
	}
}

func (s *site) write(config string) error {
	return os.WriteFile(filepath.Join(s.d.Settings.DataDir, "projects", "shop", "mcplogview.json"), []byte(config), 0o600)
}

func TestOneSyncPerProject(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	s.broken(t, "shop", gitPlugin("demo"))
	s.broken(t, "blog", gitPlugin("demo"))
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	s.fetch = func(ctx context.Context, r pluginmgr.Repo, dir string) (string, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		return pluginRepo("c", echoPlugin("e"))(ctx, r, dir)
	}
	digest := s.digest(t, "shop")
	var first *httptest.ResponseRecorder
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		first = p.post(plugURL+"/sync", "digest", digest, "name", "demo")
	}()
	select {
	case <-started:
	case <-ended:
		t.Fatalf("nothing was fetched: %d", first.Code)
	}
	w := p.post(plugURL+"/sync", "digest", digest, "name", "demo")
	code(t, w, 409)
	has(t, w, "épp fut egy szinkronizálás")
	// Deleting the project would pull the folder away from under git.
	code(t, p.post("/projects/shop/delete", "confirm", "shop"), 409)
	redirect(t, p.post("/projects/blog/plugins/sync", "digest", s.digest(t, "blog"), "name", "demo"), "/projects/blog/plugins?done=plugin-synced")
	close(release)
	<-ended
	redirect(t, first, plugURL+"?done=plugin-synced")
	redirect(t, p.post(plugURL+"/sync", "digest", digest, "name", "demo"), plugURL+"?done=plugin-synced")
}

// The admin of another project cannot reach the plugins of this one.
func TestPluginsOfAnotherProject(t *testing.T) {
	s := newOffice(t)
	s.broken(t, "shop", gitPlugin("demo"))
	p := s.person(t, "vera", on("project", "vault", access.Admin))
	code(t, p.get(plugURL), 404)
	code(t, p.post(plugURL+"/sync", "digest", s.digest(t, "shop"), "name", "demo"), 404)
	code(t, p.get("/projects/shop/skills"), 404)
	code(t, p.post("/projects/shop/skills/edit", "id", "web", "text", "x"), 404)
}

// The page after a failed sync shows blocks and digests to system
// administrators only, and a sync leaves time to lose that right.
func TestFailedSyncReadsTheRightsAgain(t *testing.T) {
	for name, c := range map[string]struct {
		during func(s *site, p *person) error
		want   int
	}{
		"demoted":    {func(s *site, p *person) error { return s.st.SetSysAdmin(p.user.ID, false) }, 403},
		"signed out": {func(s *site, p *person) error { return s.st.DeleteSession(p.session()) }, 401},
	} {
		s := newOffice(t)
		s.sysadmin(t, "sue") // so that sam is not the last one
		p := s.person(t, "sam", on("project", "shop", access.Admin))
		must(t, s.st.SetSysAdmin(p.user.ID, true))
		s.broken(t, "shop", gitPlugin("demo"))
		digest := s.digest(t, "shop")
		s.fetch = func(context.Context, pluginmgr.Repo, string) (string, error) {
			return "", errors.Join(errors.New("failed"), c.during(s, p))
		}
		w := p.post(plugURL+"/sync", "digest", digest, "name", "demo")
		if w.Code != c.want {
			t.Errorf("%s: status %d, want %d", name, w.Code, c.want)
		}
		hasNot(t, w, digest, "git.example", plugURL+"/edit")
		if r := s.lastAudit(t); r.Action != "plugin sync" || r.Result != "error" {
			t.Errorf("%s: audit row %+v", name, r)
		}
	}
}

func TestSyncTellsWhenTheProjectWasNotRestarted(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	s.broken(t, "shop", gitPlugin("demo"))
	s.rebuild = func(string) error { return errors.New("it does not start") }
	w := p.post(plugURL+"/sync", "digest", s.digest(t, "shop"), "name", "demo")
	redirect(t, w, plugURL+"?done=plugin-not-live")
	w = p.get(plugURL + "?done=plugin-not-live")
	has(t, w, "nem indult újra", "az előző változat")
	hasNot(t, w, "Az állapotából látod")
}

func TestPluginFilesFromAnotherSource(t *testing.T) {
	const warning = "más címről, refről vagy mappából"
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	s.broken(t, "shop", gitPlugin("demo"))
	const page = plugURL + "?name=demo"
	hasNot(t, p.get(page), warning) // nothing is installed
	redirect(t, p.post(plugURL+"/sync", "digest", s.digest(t, "shop"), "name", "demo"), plugURL+"?done=plugin-synced")
	hasNot(t, p.get(page), warning)
	for _, change := range [][2]string{{"v1", "v2"}, {"demo.git", "other.git"}} {
		s.broken(t, "shop", strings.Replace(gitPlugin("demo"), change[0], change[1], 1))
		has(t, p.get(page), warning)
	}
	hasNot(t, s.person(t, "paul", on("project", "shop", access.Admin)).get(page), warning)
}

// The log tells why the storage failed; the page does not.
func TestStorageErrorsInTheLog(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	root := s.paths(t, "shop").Root
	s.broken(t, "shop", `{"sources":[{"type":"local","id":"web","label":"Web","path":"/x"}],"plugins":[{"name":"demo","git":"https://git.example/demo.git"}]}`)
	for _, dir := range []string{"ssh", "plugins", "log-skills"} {
		must(t, os.RemoveAll(filepath.Join(root, dir)))
		must(t, os.WriteFile(filepath.Join(root, dir), nil, 0o600))
	}
	for target, kv := range map[string][]string{
		"/projects/shop/keys/generate": {"name", "k"},
		"/projects/shop/skills/edit":   {"id", "web", "text", "x"},
		plugURL + "/sync":              {"digest", s.digest(t, "shop"), "name", "demo"},
	} {
		s.log.reset()
		w := p.post(target, kv...)
		code(t, w, 500)
		hasNot(t, w, "not a directory", root)
		if l := s.log.String(); !strings.Contains(l, "not a directory") || strings.Count(l, "\n") != 1 {
			t.Errorf("%s: the log has %q", target, l)
		}
	}
}
