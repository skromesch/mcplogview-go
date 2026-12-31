package web

import (
	"context"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/gittest"
	"github.com/skromesch/mcplogview-go/internal/hub/access"
	"github.com/skromesch/mcplogview-go/internal/pluginmgr"
)

const (
	gitSecret = "MARK-git/0123456789"
	gitForm   = "oauth2:" + gitSecret
)

// privateGit is a hub that really fetches, and the repository acme/tools.git with
// a plugin in tools/logs, which only the user oauth2 with gitSecret can read.
func privateGit(t *testing.T) (s *site, address, commit string) {
	t.Helper()
	root := t.TempDir()
	h, err := gittest.Handler(root, "oauth2", gitSecret)
	if err != nil {
		t.Skip("git or its http-backend is not installed: ", err)
	}
	must(t, os.Mkdir(filepath.Join(root, "acme"), 0o755))
	commit, err = gittest.Commit(filepath.Join(root, "acme"), "tools.git", map[string]string{"README.md": "x", "tools/logs/init.lua": echoPlugin("from-git")})
	must(t, err)
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	must(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600))
	t.Setenv("SSL_CERT_FILE", ca)
	s = newOffice(t)
	s.gitRoot = root
	s.fetch = pluginmgr.Fetch
	s.d.Settings.PluginGitHosts = nil
	s.broken(t, "shop", `{}`)
	return s, srv.URL + "/acme/tools.git", commit
}

// noGitToken fails when the token is anywhere but in its own file.
func (s *site) noGitToken(t *testing.T, pages ...*httptest.ResponseRecorder) {
	t.Helper()
	leaks := func(where, text string) {
		t.Helper()
		for _, x := range []string{gitSecret, base64.StdEncoding.EncodeToString([]byte(gitForm)), "MARK-git%2F"} {
			if strings.Contains(text, x) {
				t.Errorf("%s has the token", where)
			}
		}
	}
	for i, w := range pages {
		leaks(fmt.Sprintf("page %d", i), w.Body.String()+fmt.Sprint(w.Header()))
	}
	leaks("the log", s.log.String())
	leaks("the audit log", fmt.Sprintf("%+v", s.audit(t)))
	must(t, filepath.WalkDir(s.d.Settings.DataDir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && !strings.HasPrefix(d.Name(), ".git-") {
			b, _ := os.ReadFile(p)
			leaks(p, string(b))
		}
		return err
	}))
}

func TestPluginFromAPrivateRepository(t *testing.T) {
	s, address, commit := privateGit(t)
	sam := s.sysadmin(t, "sam")
	page := plugURL + "?name=logs"
	file := filepath.Join(s.paths(t, "shop").Secrets(), ".git-logs")

	// What is refused before anything is added asks for the token again.
	w := s.act(t, sam, "", "logs", "from", "git", "git", "http://x.example/a", "subdir", "tools/logs", "git-token", gitSecret, "git-user", "deploy")
	code(t, w, 400)
	checkPage(t, "refused", w)
	has(t, w, "csak https://", "tokent újra meg kell adni", `value="tools/logs"`, `value="deploy"`)
	s.noGitToken(t, w)
	w = s.act(t, sam, "", "logs", "from", "git", "git", address, "git-token", "MARK with spaces")
	code(t, w, 400)
	hasNot(t, w, "MARK")

	// A wrong token: the plugin is there, and the page tells what to do.
	w = s.act(t, sam, "", "logs", "from", "git", "git", address, "subdir", "tools/logs/", "git-token", "MARK-git/wrong")
	code(t, w, 400)
	checkPage(t, "wrong token", w)
	has(t, w, "kikapcsolva felvetted", "elutasította a belépést", "még érvényes-e", "Hozzáférési token a repóhoz", plugURL+"/git-token/delete")
	hasNot(t, w, "MARK")
	redirect(t, s.act(t, sam, "/git-token", "logs", "git-token", " "+gitSecret+"\n"), plugURL+"?done=plugin-git-token-set")
	if r := s.lastChange(t); r.Action != "plugin git token set" || r.Args != `name="logs"` || r.Result != "ok" {
		t.Errorf("%+v", r)
	}
	if st, err := os.Stat(file); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("%v %v", st, err)
	}
	redirect(t, s.act(t, sam, "/sync", "logs"), plugURL+"?done=plugin-files-off")
	if s.installed(t, "logs") != echoPlugin("from-git") {
		t.Error("not installed")
	}
	if f := s.file(t, "shop"); !strings.Contains(f, `"subdir": "tools/logs"`) {
		t.Error(f)
	}
	lock, err := os.ReadFile(filepath.Join(s.paths(t, "shop").Plugins(), "plugins.lock.json"))
	if err != nil || !strings.Contains(string(lock), `"subdir": "tools/logs"`) || !strings.Contains(string(lock), commit) {
		t.Errorf("%s %v", lock, err)
	}
	w = sam.get(page)
	checkPage(t, "with a token", w)
	has(t, w, "<code>tools/logs</code>", "<code>oauth2</code>", "Beállítva", commit[:12])
	has(t, w, "A legfrissebb változatot fent")
	hasNot(t, w, "Eltérés", "Privát repóhoz előbb")
	delete(sam.cookies, languageCookie)
	en := sam.get(page)
	has(t, en, "Access token for the repository", "Delete access token", "read_repository")
	sam.post("/language", "lang", "hu")
	s.noGitToken(t, w, en, sam.get(plugURL+"/edit?name=logs"), sam.get("/audit"), sam.get("/projects/shop/audit"))
	zipped := sam.post("/projects/shop/download")
	code(t, zipped, 200)
	s.noGitToken(t, zipped)

	// Common mistakes in the block.
	for more, want := range map[string]string{
		`"subdir":"none"`:                    "nincs ilyen mappa (subdir): „none”",
		`"subdir":"tools"`:                   "közvetlenül nincs init.lua, ezért nem plugin: „tools”",
		`"x":1`:                              "add meg azt a plugin oldalán",
		`"subdir":"tools/logs","ref":"none"`: "nincs ilyen ág",
		`"subdir":"tools/logs","ref":"` + strings.Repeat("ab", 20) + `"`: "nincs ilyen ág",
	} {
		redirect(t, s.act(t, sam, "/edit", "logs", "block", `{"name":"logs","git":"`+address+`",`+more+`}`), plugURL+"?done=saved")
		w := s.act(t, sam, "/sync", "logs")
		code(t, w, 400)
		has(t, w, want)
		s.noGitToken(t, w)
	}
	redirect(t, s.act(t, sam, "/edit", "logs", "block", `{"name":"logs","git":"`+address+`","subdir":"tools/logs","ref":"`+commit+`"}`), plugURL+"?done=saved")
	redirect(t, s.act(t, sam, "/sync", "logs"), plugURL+"?done=plugin-files-off")

	// Project admins learn nothing of it.
	w = s.person(t, "paul", on("project", "shop", access.Admin)).get(page)
	code(t, w, 200)
	hasNot(t, w, "ozzáférési", "git-token", "oauth2", "tools/logs")

	w = s.act(t, sam, "/git-token/delete", "logs")
	checkPage(t, "confirm", w)
	has(t, w, `name="confirm"`, "hozzáférési token")
	redirect(t, s.act(t, sam, "/git-token/delete", "logs", "confirm", "yes"), plugURL+"?done=plugin-git-token-deleted")
	if r := s.lastChange(t); r.Action != "plugin git token delete" || r.Result != "ok" {
		t.Errorf("%+v", r)
	}
	code(t, s.act(t, sam, "/git-token/delete", "logs", "confirm", "yes"), 400)
	w = s.act(t, sam, "/sync", "logs")
	code(t, w, 400)
	has(t, w, "Ha a repó privát, lent adj meg", "eddigi változata maradt")

	// It goes with its plugin.
	redirect(t, s.act(t, sam, "/git-token", "logs", "git-token", gitSecret), plugURL+"?done=plugin-git-token-set")
	has(t, s.act(t, sam, "/delete", "logs"), "hozzáférési token törlődik")
	redirect(t, s.act(t, sam, "/delete", "logs", "confirm", "yes"), plugURL+"?done=plugin-deleted")
	if _, err := os.Lstat(file); !os.IsNotExist(err) {
		t.Error("the token is still there")
	}
	s.noGitToken(t)
}

// All at once, and one that an earlier plugin of the name left is not used.
func TestNewPluginWithItsAccessToken(t *testing.T) {
	s, address, _ := privateGit(t)
	sam := s.sysadmin(t, "sam")
	redirect(t, s.act(t, sam, "", "logs", "from", "git", "git", address, "subdir", "tools/logs", "git-token", gitSecret, "git-user", ""), plugURL+"?done=plugin-files-off")
	must(t, s.write(`{"plugins":[]}`))
	for _, form := range [][]string{{"from", "git", "git", address, "subdir", "tools/logs"}, {"block", `{"name":"logs","git":"` + address + `"}`}, {"from", "later", "git-token", gitSecret}} {
		s.act(t, sam, "", "logs", form...)
		if _, err := os.Lstat(filepath.Join(s.paths(t, "shop").Secrets(), ".git-logs")); !os.IsNotExist(err) {
			t.Errorf("%q: there is a token", form[0])
		}
		must(t, s.write(`{"plugins":[]}`))
	}
	s.noGitToken(t)
}

func TestAccessTokenStaysWithItsHost(t *testing.T) {
	s, address, _ := privateGit(t)
	sam := s.sysadmin(t, "sam")
	var sent []string
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = append(sent, r.Header.Get("Authorization"))
		w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer other.Close() // it has the same certificate, but another port
	s.act(t, sam, "", "logs", "from", "git", "git", address, "subdir", "tools/logs", "git-token", gitSecret)
	redirect(t, s.act(t, sam, "/edit", "logs", "block", `{"name":"logs","git":"`+other.URL+`/acme/tools.git","subdir":"tools/logs"}`), plugURL+"?done=saved")
	w := sam.get(plugURL + "?name=logs")
	checkPage(t, "another host", w)
	has(t, w, "A cím hosztja most más", strings.TrimPrefix(other.URL, "https://"), "adj meg újat")
	w = s.act(t, sam, "/sync", "logs")
	code(t, w, 400)
	has(t, w, "másik hoszthoz adták meg")
	if len(sent) == 0 || strings.Join(sent, "") != "" {
		t.Errorf("%d requests, sent %d bytes", len(sent), len(strings.Join(sent, "")))
	}
	// The same through the form for the address.
	redirect(t, s.act(t, sam, "/git", "logs", "git", address, "subdir", "tools/logs"), plugURL+"?done=plugin-git-saved")
	redirect(t, s.act(t, sam, "/sync", "logs"), plugURL+"?done=plugin-files-off")
	sent = nil
	redirect(t, s.act(t, sam, "/git", "logs", "git", other.URL+"/acme/tools.git", "subdir", "tools/logs"), plugURL+"?done=plugin-git-saved")
	has(t, sam.get(plugURL+"?name=logs"), "A cím hosztja most más", "adj meg újat")
	w = s.act(t, sam, "/sync", "logs")
	code(t, w, 400)
	has(t, w, "másik hoszthoz adták meg")
	if len(sent) == 0 || strings.Join(sent, "") != "" {
		t.Errorf("the form: %d requests, sent %d bytes", len(sent), len(strings.Join(sent, "")))
	}
	w = s.act(t, sam, "/git", "logs", "git", other.URL+"/")
	code(t, w, 400)
	has(t, w, "csak a hoszt van")
	redirect(t, s.act(t, sam, "/edit", "logs", "block", `{"name":"logs"}`), plugURL+"?done=saved")
	w = sam.get(plugURL + "?name=logs")
	checkPage(t, "no address", w)
	has(t, w, "nincs használható git cím", plugURL+"/git-token/delete")
	code(t, s.act(t, sam, "/git-token", "logs", "git-token", "MARK-x"), 400)
	s.noGitToken(t, w)
}

// The address, ref and folder can be corrected without the JSON.
func TestChangeTheRepositoryOfAPlugin(t *testing.T) {
	s := newOffice(t)
	s.d.Settings.PluginGitHosts = nil
	sam := s.sysadmin(t, "sam")
	s.broken(t, "shop", `{"plugins":[{"opts":{"n":12345678901234567890},"git":"https://git.example/demmo.git","name":"demo","enabled":false,"ref":"v1"},{"name":"plain"}]}`)
	w := sam.get(plugURL + "?name=demo")
	checkPage(t, "form", w)
	has(t, w, `value="https://git.example/demmo.git"`, `value="v1"`, `action="/projects/shop/plugins/git"`, "Szinkronizálás gombbal", `href="#access-title"`, `"opts": { "setting-name"`)
	hasNot(t, w, `{ "name": "demo"`)
	hasNot(t, sam.get(plugURL+"?name=plain"), `action="/projects/shop/plugins/git"`)
	hasNot(t, s.person(t, "paul", on("project", "shop", access.Admin)).get(plugURL+"?name=demo"), "demmo", `plugins/git"`)

	before := s.file(t, "shop")
	for _, c := range [][3]string{{"", "", "add meg a git repó"}, {"http://git.example/a", "", "csak https://"}, {"https://u:hunter2@git.example/a", "", "csak https://"}, {"https://git.example/a", "../x", "(subdir)"}} {
		w := s.act(t, sam, "/git", "demo", "git", c[0], "ref", "typed", "subdir", c[1])
		code(t, w, 400)
		checkPage(t, "refused", w)
		has(t, w, `value="typed"`)
		if !strings.Contains(strings.ToLower(w.Body.String()), c[2]) {
			t.Errorf("%q: no %q", c[0], c[2])
		}
	}
	code(t, sam.post(plugURL+"/git", "digest", "old", "name", "demo", "git", "https://git.example/a"), 409)
	code(t, s.act(t, sam, "/git", "plain", "git", "https://git.example/a"), 400)
	if s.file(t, "shop") != before || len(s.audit(t)) != 0 {
		t.Error("something was changed")
	}
	s.fetch = func(context.Context, pluginmgr.Repo, string) (string, error) { t.Error("it fetched"); return "", nil }
	redirect(t, s.act(t, sam, "/git", "demo", "git", " https://git.example/demo.git ", "ref", "", "subdir", "tools/logs/"), plugURL+"?done=plugin-git-saved")
	f := s.file(t, "shop")
	for _, x := range []string{"12345678901234567890", `"enabled": false`, `"https://git.example/demo.git"`, `"tools/logs"`} {
		if !strings.Contains(f, x) {
			t.Errorf("no %s in %s", x, f)
		}
	}
	if strings.Contains(f, `"ref"`) {
		t.Error(f)
	}
	if r := s.lastChange(t); r.Action != "plugin edit" || r.Args != `name="demo"` {
		t.Errorf("%+v", r)
	}
	s.d.Settings.PluginGitHosts = []string{"git.example"}
	w = s.act(t, sam, "/git", "demo", "git", "https://other.example/a")
	code(t, w, 400)
	has(t, w, "HUB_PLUGIN_GIT_HOSTS")
	// An address with a password, which only the server's own files can have, is not shown.
	s.broken(t, "shop", `{"plugins":[{"name":"demo","git":"https://u:hunter2@git.example/a"}]}`)
	w = sam.get(plugURL + "?name=demo")
	has(t, w, `action="/projects/shop/plugins/git"`)
	hasNot(t, w, "hunter2")
}
