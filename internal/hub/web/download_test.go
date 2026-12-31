package web

import (
	"archive/zip"
	"bytes"
	"database/sql"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/hub/access"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

const loadURL = "/projects/shop/download"

// unzip returns the files of a download by name.
func unzip(t *testing.T, w *httptest.ResponseRecorder) map[string]string {
	t.Helper()
	code(t, w, 200)
	z, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	must(t, err)
	out := map[string]string{}
	for _, f := range z.File {
		r, err := f.Open()
		must(t, err)
		b, err := io.ReadAll(r)
		must(t, err)
		out[f.Name] = string(b)
	}
	return out
}

// A marker stands in every place of a secret: which of them does each role get?
func TestDownloadHasNoSecrets(t *testing.T) {
	s := newOffice(t)
	folder := filepath.Join(s.d.Settings.DataDir, "projects", "shop")
	for name, text := range map[string]string{
		"ssh/keys/deploy": "MARK-KEY", "ssh/keys/other": "MARK-KEY", "ssh/keys/deploy.pub": "MARK-KEY", "ssh/notes": "MARK-KEY", "hub-token": "MARK-TOKEN", "secrets/api": "MARK-TOKEN-API", "secrets/spare": "MARK-TOKEN-API", ".env": "MARK-TOKEN",
		"plugins/kit/init.lua": echoPlugin("kit"), "plugins/kit/pass.lua": "-- MARK-CODE", "plugins/kit/.git/config": "MARK-GIT", "plugins/none/init.lua": "MARK-NONE",
		"log-skills/web.md": "# Web skill", "log-skills/none.md": "MARK-SKILL",
	} {
		path := filepath.Join(folder, name)
		must(t, os.MkdirAll(filepath.Dir(path), 0o700))
		must(t, os.WriteFile(path, []byte(text), 0o600))
	}
	private := s.key(t, "shop", "real")
	keyText, err := os.ReadFile(filepath.Join(folder, "ssh", "keys", private.Name))
	must(t, err)
	s.broken(t, "shop", `{"transport":{"authToken":"MARK-TOKEN-0123456789"},"x":"MARK-FIELD","sources":[
		{"type":"ssh","id":"web","label":"Web","host":"10.0.0.5","user":"app","identityFile":"`+filepath.Join(folder, "ssh/keys/real")+`","path":"/var/log/app.log","x":"MARK-FIELD"},
		{"type":"local","id":"own","label":"Own","path":"/logs/MARK-PATH/app.log"}],
		"plugins":[{"name":"kit","x":"MARK-FIELD","opts":{"password":"MARK-CFG"},"allow":["ssh","fs","http"],"http":{"baseURL":"https://api.example","tokenFile":"secrets/api"},"fs":{"roots":["/logs/MARK-PATH"]},
			"ssh":{"allowedCIDRs":["10.77.0.0/16"],"user":"app","identityFile":"ssh/keys/real"}}]}`)

	common := []string{"shop/OLVASSEL.md", "shop/log-skills/web.md", "shop/mcplogview.json"}
	for _, c := range []struct {
		who     string
		files   []string
		marks   []string // the only ones allowed, each in one file
		plugins string   // in the audit row
	}{
		{"project admin", common, nil, "plugins left out: sources=1 skills=1 plugins=0 "},
		{"group admin", common, nil, "plugins left out: "},
		{"sysadmin", append(slices.Clone(common), "shop/plugins/kit/init.lua", "shop/plugins/kit/pass.lua"), []string{"MARK-CFG", "MARK-CODE"}, "plugins included: sources=1 skills=1 plugins=1 "},
	} {
		p := s.persona(t, c.who)
		w := p.post(loadURL)
		files := unzip(t, w)
		if h := w.Header(); h.Get("Cache-Control") != "no-store" || h.Get("Content-Type") != "application/zip" || h.Get("Content-Disposition") != `attachment; filename="shop-mcplogview.zip"` {
			t.Errorf("%s: %v", c.who, h)
		}
		var names []string
		all := ""
		for n, text := range files {
			names = append(names, n)
			all += n + "\n" + text + "\n"
		}
		slices.Sort(names)
		slices.Sort(c.files)
		if !slices.Equal(names, c.files) {
			t.Errorf("%s: %v", c.who, names)
		}
		for _, m := range c.marks {
			if strings.Count(all, m) != 1 {
				t.Errorf("%s: %s is there %d times", c.who, m, strings.Count(all, m))
			}
			all = strings.Replace(all, m, "", 1)
		}
		for _, no := range []string{"MARK", "mlv_", "PRIVATE KEY", strings.Split(string(keyText), "\n")[1], s.d.Settings.DataDir, "ssh/keys", "/logs/"} {
			if strings.Contains(all, no) {
				t.Errorf("%s: the zip has %q: %s", c.who, no, all)
			}
		}
		if c.who != "sysadmin" && (strings.Contains(all, "10.77.") || strings.Contains(all, "api.example")) {
			t.Errorf("%s: the zip has the range of a plugin", c.who)
		}
		if r := s.lastAudit(t); r.Action != "project download" || r.Project != "shop" || r.User != p.user.ID || r.Result != "ok" || !strings.HasPrefix(r.Args, c.plugins) {
			t.Errorf("%s: audit row %+v", c.who, r)
		}
	}
}

// The zip tells an admin about no server that the page of the keys does not.
func TestDownloadedHostsAreThoseOfThePage(t *testing.T) {
	s := newOffice(t)
	_, public := privateKey(t, "")
	var known strings.Builder
	for _, host := range []string{"10.0.0.5", "[10.0.0.6]:2222", "*.pattern.example", "@revoked revoked.example"} {
		known.WriteString(host + " " + public + "\n")
	}
	must(t, os.WriteFile(s.paths(t, "shop").KnownHosts(), []byte(known.String()), 0o600))
	s.sources(t, "shop", sshSource("web", "host", "10.0.0.5", "port", 22))
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	page, file := p.get("/projects/shop/keys"), unzip(t, p.post(loadURL))["shop/known_hosts"]
	has(t, page, "10.0.0.5:22", "10.0.0.6:2222", "2 további sora")
	if want := "10.0.0.5 " + public + "\n[10.0.0.6]:2222 " + public + "\n"; file != want {
		t.Errorf("known_hosts: %s", file)
	}
}

func TestDownloadPage(t *testing.T) {
	s := newOffice(t)
	const link = `<a class="button" href="/projects/shop/download">Letöltés</a>`
	reader := s.person(t, "rita", on("project", "shop", access.Reader))
	hasNot(t, reader.get("/projects/shop"), "/download", "Letöltés")
	admin := s.person(t, "paul", on("project", "shop", access.Admin))
	has(t, admin.get("/projects/shop"), link)
	w := admin.get(loadURL)
	checkPage(t, "admin", w)
	has(t, w, "Ami nincs benne", "privát SSH kulcsok", "csak rendszeradmin töltheti le", "ahogy beírták", "amelyeket a hub nem ismer", "hiányos vagy hibás")
	hasNot(t, w, "fs.roots", "plugins/", "A pluginek beállításai és fájljai változatlanul")
	w = s.sysadmin(t, "sam").get(loadURL)
	has(t, w, `<p class="notice warn">`, "jelszó vagy más titok", "a pluginek fájljai")
}

func TestDownloadFailures(t *testing.T) {
	s := newOffice(t)
	p := s.person(t, "paul", on("project", "shop", access.Admin))
	s.broken(t, "shop", "{\nMARK")
	w := p.post(loadURL)
	code(t, w, 409)
	has(t, w, "hibás JSON (2. sor)", "Zip letöltése")
	hasNot(t, w, "MARK")
	failed := func(who *person) {
		t.Helper()
		if r := s.lastAudit(t); r.Action != "project download" || r.Result != "error" || r.Project != "shop" || r.User != who.user.ID || r.Args != "plugins left out" {
			t.Errorf("audit row %+v", r)
		}
	}
	failed(p)

	s.sources(t, "shop")
	leave, _ := s.downloads.enter(p.user.ID)
	w = p.post(loadURL)
	code(t, w, 429)
	has(t, w, "Még tart egy letöltésed", "Várd meg a végét")
	hasNot(t, w, "<dt>Források") // counting would be the work that is refused
	leave()
	var others []func()
	for {
		leave, ok := s.allDownloads.enter("")
		if !ok {
			break
		}
		others = append(others, leave)
	}
	if len(others) < 2 || len(others) > 8 {
		t.Errorf("%d downloads at once", len(others))
	}
	w = p.post(loadURL)
	code(t, w, 429)
	has(t, w, "Most mások is letöltenek", "Zip letöltése")
	hasNot(t, w, "<dt>Források")
	if len(s.audit(t)) != 1 {
		t.Error("a download that did not start is in the audit log")
	}
	for _, leave := range others {
		leave()
	}
	code(t, p.post(loadURL), 200)
	code(t, p.post(loadURL), 200) // both places are free again

	must(t, os.RemoveAll(s.paths(t, "shop").Skills()))
	must(t, os.WriteFile(s.paths(t, "shop").Skills(), nil, 0o600)) // not a folder
	w = p.post(loadURL)
	code(t, w, 500)
	has(t, w, "log-skills mappája nem használható")
	hasNot(t, w, s.d.Settings.DataDir)
	failed(p)
}

// An admin knows before the download what it will have.
func TestDownloadCounts(t *testing.T) {
	s := newOffice(t)
	admin, sam := s.person(t, "paul", on("project", "shop", access.Admin)), s.sysadmin(t, "sam")
	const empty = "nem lesz sem forrás, sem plugin"
	s.broken(t, "shop", `{"sources":[{"type":"local","id":"own","label":"Own","path":"/logs/app.log"}],"plugins":[{"name":"kit"},{"name":"../up"}]}`)
	w := admin.get(loadURL)
	checkPage(t, "admin", w)
	has(t, w, "<dd>0, összesen 1 van a projektben</dd>", "<dd>nincs benne, 2 van a projektben</dd>", empty)
	w = sam.get(loadURL)
	has(t, w, "<dd>0, összesen 1 van a projektben</dd>", "<dd>1, összesen 2 van a projektben</dd>")
	hasNot(t, w, empty)

	s.sources(t, "shop", sshSource("web", "host", "10.0.0.5", "port", 22))
	must(t, os.MkdirAll(s.paths(t, "shop").Skills(), 0o700))
	must(t, os.WriteFile(filepath.Join(s.paths(t, "shop").Skills(), "web.md"), []byte("# Web"), 0o600))
	w = admin.get(loadURL)
	has(t, w, "<dt>Források</dt><dd>1</dd>", "<dt>Skillek</dt><dd>1</dd>", "<dt>Pluginek</dt><dd>0</dd>")
	hasNot(t, w, empty)

	s.broken(t, "shop", "{\nMARK")
	w = admin.get(loadURL)
	code(t, w, 200)
	has(t, w, "hibás JSON (2. sor)")
	hasNot(t, w, "MARK", empty, "<dt>Források")
}

// Nothing is sent when the right ends while the zip is built, nor without a row
// in the audit log.
func TestDownloadIsCheckedAgain(t *testing.T) {
	s := newOffice(t)
	s.sysadmin(t, "sue") // so that sam is not the last one
	p := s.sysadmin(t, "sam")
	must(t, s.st.AddMember(store.Scope{Kind: "project", ID: "shop"}, access.Rule{Kind: access.KindEmail, Provider: "acme", Value: p.user.Email, Role: access.Admin}))
	now := s.d.Now
	s.d.Now = func() time.Time { must(t, s.st.SetSysAdmin(p.user.ID, false)); return now() }
	w := p.post(loadURL)
	code(t, w, 403)
	if len(s.audit(t)) != 0 || strings.Contains(w.Header().Get("Content-Type"), "zip") {
		t.Errorf("sent: %v", w.Header())
	}

	s.d.Now = now
	unzip(t, p.post(loadURL))
	db, err := sql.Open("sqlite", filepath.Join(s.d.Settings.DataDir, "hub.db"))
	must(t, err)
	defer db.Close()
	_, err = db.Exec("DROP TABLE audit")
	must(t, err)
	w = p.post(loadURL)
	code(t, w, 500)
	if strings.Contains(w.Body.String(), "OLVASSEL") || strings.Contains(w.Header().Get("Content-Type"), "zip") {
		t.Error("sent without an audit row")
	}
}
