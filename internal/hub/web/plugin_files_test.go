package web

import (
	"archive/zip"
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/hub/access"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/settings"
	"github.com/skromesch/mcplogview-go/internal/pluginmgr"
)

// zipOf makes a zip file of names and contents.
func zipOf(t *testing.T, kv ...string) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for i := 0; i < len(kv); i += 2 {
		w, err := z.Create(kv[i])
		must(t, err)
		_, _ = w.Write([]byte(kv[i+1]))
	}
	must(t, z.Close())
	return b.Bytes()
}

// shelved writes a file into the plugin folder of the server.
func (s *site) shelved(t *testing.T, name, text string) {
	t.Helper()
	path := filepath.Join(s.d.Settings.PluginDir, filepath.FromSlash(name))
	must(t, os.MkdirAll(filepath.Dir(path), 0o755))
	must(t, os.WriteFile(path, []byte(text), 0o644))
}

// installTwice gives the plugin of shop files and a previous version, whose ID
// it returns.
func (s *site) installTwice(t *testing.T, name string) string {
	t.Helper()
	ok := func() error { return nil }
	for _, source := range []string{"first", "second"} {
		_, err := project.InstallPlugin(t.Context(), s.paths(t, "shop"), project.PluginInstall{Name: name, Allowed: ok,
			Try: func(context.Context, string) error { return nil },
			Get: func(ctx context.Context, dir string) (pluginmgr.LockEntry, error) {
				z := zipOf(t, "init.lua", echoPlugin(source))
				return project.UnpackPlugin(ctx, bytes.NewReader(z), int64(len(z)), dir)
			}})
		must(t, err)
	}
	return s.previous(t, name)
}

func (s *site) previous(t *testing.T, name string) string {
	t.Helper()
	f, err := project.FilesOfPlugin(s.paths(t, "shop"), name)
	must(t, err)
	if f.Previous == nil {
		t.Fatal("no previous version")
	}
	return f.Previous.ID
}

// code of the plugin that is installed; "" for none.
func (s *site) installed(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(s.paths(t, "shop").Plugins(), name, "init.lua"))
	if err != nil {
		return ""
	}
	return string(b)
}

const demoPage = plugURL + "?name=demo"

func TestPluginUpload(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	s.broken(t, "shop", `{"plugins":[{"name":"demo"}]}`)
	digest := s.digest(t, "shop")
	w := p.get(demoPage)
	has(t, detailOf(t, w), "még nincsenek fájljai a szerveren", "Tölts fel egy zipet", "<code>demo.zip</code>", `enctype="multipart/form-data"`, `<label for="file">`)
	checkPage(t, "without files", w)

	one := zipOf(t, "demo/init.lua", echoPlugin("one"), "demo/lib/x.lua", "return 1", "__MACOSX/demo/._init.lua", "x")
	redirect(t, p.post(plugURL+"/upload", "digest", digest, "name", "demo", "file", string(one)), plugURL+"?done=plugin-installed")
	if s.installed(t, "demo") != echoPlugin("one") {
		t.Error(s.installed(t, "demo"))
	}
	files, err := project.FilesOfPlugin(s.paths(t, "shop"), "demo")
	must(t, err)
	if r := s.lastAudit(t); r.Action != "plugin install" || r.Result != "ok" || r.Args != `name="demo" from=upload sha256=`+files.Entry.SHA256[:12] {
		t.Errorf("audit row %+v", r)
	}
	w = p.get(demoPage)
	has(t, detailOf(t, w), files.Entry.SHA256[:12], "feltöltött zipből", ">fut<")
	hasNot(t, w, "nincsenek fájljai", "Előző változat")
	checkPage(t, "with files", w)

	// What does not start does not take the place of what runs.
	for name, bad := range map[string]struct {
		zip  []byte
		text string
	}{
		"fails to load": {zipOf(t, "init.lua", `error("boom")`), "nem indul el"},
		"not Lua":       {zipOf(t, "init.lua", "("), "nem indul el"},
		"no init.lua":   {zipOf(t, "x.lua", ""), "Nincs init.lua"},
		"out of it":     {zipOf(t, "init.lua", "", "../x", ""), "„../x”"},
		"not a zip":     {[]byte("hello"), "nem olvasható zip"},
		"empty":         {nil, "Válassz ki egy zip fájlt."},
	} {
		w := p.post(plugURL+"/upload", "digest", digest, "name", "demo", "file", string(bad.zip))
		if w.Code != 400 || !strings.Contains(w.Body.String(), bad.text) {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
		hasNot(t, w, s.d.Settings.DataDir, os.TempDir())
		if s.installed(t, "demo") != echoPlugin("one") {
			t.Errorf("%s: the files were replaced", name)
		}
	}
	has(t, detailOf(t, p.get(demoPage)), ">fut<")

	// Back and forth.
	redirect(t, p.post(plugURL+"/upload", "digest", digest, "name", "demo", "file", string(zipOf(t, "init.lua", echoPlugin("two")))), plugURL+"?done=plugin-installed")
	for _, want := range []string{"one", "two", "one"} {
		has(t, p.get(demoPage), "Előző változat visszaállítása")
		id := s.previous(t, "demo")
		redirect(t, p.post(plugURL+"/restore", "digest", digest, "name", "demo", "previous", id), plugURL+"?done=plugin-restored")
		if s.installed(t, "demo") != echoPlugin(want) {
			t.Errorf("want %s: %s", want, s.installed(t, "demo"))
		}
		if r := s.lastAudit(t); r.Action != "plugin restore" || !strings.Contains(r.Args, "sha256=") {
			t.Errorf("audit row %+v", r)
		}
		// The button of a page from before.
		code(t, p.post(plugURL+"/restore", "digest", digest, "name", "demo", "previous", id), 409)
	}
	code(t, p.post(plugURL+"/upload", "digest", "old", "name", "demo", "file", string(one)), 409)
}

func TestUploadBounds(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	s.broken(t, "shop", `{"plugins":[{"name":"demo"}]}`)
	kv := []string{"digest", s.digest(t, "shop"), "name", "demo", "file"}
	code(t, p.post(plugURL+"/upload", append(kv, strings.Repeat("x", maxUpload+1))...), 413)
	// More than one MiB is fine for this form only.
	big := strings.Repeat("x", maxBody+1)
	has(t, p.post(plugURL+"/upload", append(kv, big)...), "nem olvasható zip")
	code(t, p.post(plugURL+"/install", append(kv, big)...), 413)

	// Whoever may not send it is refused before the body is read.
	paul := s.person(t, "paul", on("project", "shop", access.Admin))
	for who, c := range map[*person]int{paul: 403, s.person(t, "nora"): 404, {browser: s.browser(t)}: 401} {
		r := httptest.NewRequest("POST", plugURL+"/upload", unread{t})
		r.Header.Set("Content-Type", "multipart/form-data; boundary=x")
		for _, k := range who.cookies {
			r.AddCookie(k)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		code(t, w, c)
	}
	// Uploads of everybody are counted together.
	for range maxUploads {
		leave, ok := s.uploads.enter("")
		if !ok {
			t.Fatal("no place")
		}
		defer leave()
	}
	code(t, p.post(plugURL+"/upload", append(kv, "x")...), http.StatusTooManyRequests)
}

type unread struct{ t *testing.T }

func (u unread) Read([]byte) (int, error) { u.t.Error("the body was read"); return 0, os.ErrClosed }

func TestUploadOverCopiedFiles(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	s.pluginFile(t, "demo", echoPlugin("mine"))
	s.broken(t, "shop", `{"plugins":[{"name":"demo"}]}`)
	kv := []string{"digest", s.digest(t, "shop"), "name", "demo", "file", string(zipOf(t, "init.lua", echoPlugin("one")))}
	has(t, p.get(demoPage), "kézzel bemásolt fájlok", `name="confirm" type="checkbox"`)
	w := p.post(plugURL+"/upload", kv...)
	code(t, w, 409)
	has(t, w, "jelöld be")
	if s.installed(t, "demo") != echoPlugin("mine") {
		t.Fatal("replaced without a confirmation")
	}
	redirect(t, p.post(plugURL+"/upload", append(kv, "confirm", "yes")...), plugURL+"?done=plugin-installed")
	has(t, p.get(demoPage), "Előző változat", "kézzel bemásolt fájlok")
}

func TestPluginFromTheServersFolder(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	s.broken(t, "shop", `{"plugins":[{"name":"demo"},{"name":"repo","git":"https://git.example/repo.git"}]}`)
	digest := s.digest(t, "shop")
	install := func(kv ...string) *httptest.ResponseRecorder {
		return p.post(plugURL+"/install", append([]string{"digest", digest, "name", "demo"}, kv...)...)
	}
	code(t, install(), 400)
	s.shelved(t, "demo.zip", string(zipOf(t, "init.lua", echoPlugin("one"))))
	s.shelved(t, "repo.zip", string(zipOf(t, "init.lua", echoPlugin("r"))))
	has(t, detailOf(t, p.get(demoPage)), "Telepítés a szerver mappájából")
	hasNot(t, detailOf(t, p.get(plugURL+"?name=repo")), "a szerver mappájából: repo", "A szerver mappájában")
	code(t, p.post(plugURL+"/install", "digest", digest, "name", "repo"), 400)
	if s.installed(t, "demo") != "" {
		t.Error("installed by itself")
	}
	redirect(t, install(), plugURL+"?done=plugin-installed")
	if r := s.lastAudit(t); !strings.Contains(r.Args, "from=folder sha256=") {
		t.Errorf("audit row %+v", r)
	}
	d := detailOf(t, p.get(demoPage))
	has(t, d, "naprakész", "a szerver mappájából")
	hasNot(t, d, "Frissítés a szerver")
	hasNot(t, p.get(plugURL), "eltér")

	// Another version, now as a folder. Both at once are refused.
	s.shelved(t, "demo/init.lua", echoPlugin("two"))
	has(t, detailOf(t, p.get(demoPage)), "zip és mappa is van")
	code(t, install(), 400)
	must(t, os.Remove(filepath.Join(s.d.Settings.PluginDir, "demo.zip")))
	has(t, detailOf(t, p.get(demoPage)), "eltér", "Frissítés a szerver mappájából")
	has(t, p.get(plugURL), "fut, eltér")
	paul := s.person(t, "paul", on("project", "shop", access.Admin))
	hasNot(t, paul.get(plugURL), "eltér")
	hasNot(t, paul.get(demoPage), "A plugin fájljai", "eltér")

	// The folder changed after the page was shown: what is there is installed.
	s.shelved(t, "demo/init.lua", echoPlugin("three"))
	redirect(t, install(), plugURL+"?done=plugin-installed")
	if s.installed(t, "demo") != echoPlugin("three") {
		t.Error(s.installed(t, "demo"))
	}
	files, err := project.FilesOfPlugin(s.paths(t, "shop"), "demo")
	must(t, err)
	has(t, detailOf(t, p.get(demoPage)), files.Entry.SHA256[:12], "naprakész")

	// A link in the folder is not followed.
	must(t, os.Symlink(s.d.Settings.DataDir, filepath.Join(s.d.Settings.PluginDir, "demo", "data")))
	w := install()
	code(t, w, 400)
	has(t, w, "Link vagy különleges fájl", "„data”")
	hasNot(t, w, s.d.Settings.PluginDir, s.d.Settings.DataDir)
}

func TestCopiedFilesAndTheServersFolder(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	s.pluginFile(t, "demo", echoPlugin("mine"))
	s.broken(t, "shop", `{"plugins":[{"name":"demo"}]}`)
	s.shelved(t, "demo.zip", string(zipOf(t, "init.lua", echoPlugin("one"))))
	w := p.post(plugURL+"/install", "digest", s.digest(t, "shop"), "name", "demo")
	code(t, w, 200)
	has(t, w, `name="confirm" value="yes"`, "a szerver pluginmappájának tartalma")
	redirect(t, p.post(plugURL+"/install", "digest", s.digest(t, "shop"), "name", "demo", "confirm", "yes"), plugURL+"?done=plugin-installed")
}

func TestWithoutAPluginFolder(t *testing.T) {
	s := newOffice(t).restart(func(set *settings.Settings) { set.PluginDir = "" })
	p := s.sysadmin(t, "sam")
	s.broken(t, "shop", `{"plugins":[{"name":"demo"}]}`)
	d := detailOf(t, p.get(demoPage))
	has(t, d, "Tölts fel egy zipet", "nincs beállított pluginmappája")
	hasNot(t, d, "demo.zip")
	code(t, p.post(plugURL+"/install", "digest", s.digest(t, "shop"), "name", "demo"), 400)
}

// All ways share one place: a sync that runs keeps an upload out.
func TestOneInstallAtATime(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	s.broken(t, "shop", gitPlugin("demo"))
	digest, inner := s.digest(t, "shop"), 0
	zipped := string(zipOf(t, "init.lua", echoPlugin("one")))
	s.fetch = func(ctx context.Context, r pluginmgr.Repo, dir string) (string, error) {
		inner = p.post(plugURL+"/upload", "digest", digest, "name", "demo", "file", zipped).Code
		return pluginRepo("c", echoPlugin("two"))(ctx, r, dir)
	}
	redirect(t, p.post(plugURL+"/sync", "digest", digest, "name", "demo"), plugURL+"?done=plugin-synced")
	if inner != 409 || s.installed(t, "demo") != echoPlugin("two") {
		t.Error(inner, s.installed(t, "demo"))
	}
	// A git plugin can be uploaded, too.
	redirect(t, p.post(plugURL+"/upload", "digest", digest, "name", "demo", "file", zipped), plugURL+"?done=plugin-installed")
}

// A sync that fails its trial leaves the running plugin alone, as uploads do.
func TestSyncTriesTheFiles(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	s.broken(t, "shop", gitPlugin("demo"))
	digest := s.digest(t, "shop")
	redirect(t, p.post(plugURL+"/sync", "digest", digest, "name", "demo"), plugURL+"?done=plugin-synced")
	s.fetch = pluginRepo("c2", `error("boom")`)
	w := p.post(plugURL+"/sync", "digest", digest, "name", "demo")
	code(t, w, 400)
	has(t, w, "nem indul el", "eddigi változata maradt", ">fut<")
	if s.installed(t, "demo") != echoPlugin("one") {
		t.Error("replaced")
	}
}

// The files stay with the project, and go with it.
func TestFilesAfterTheBlockAndTheProject(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	s.broken(t, "shop", `{"plugins":[{"name":"demo"}]}`)
	s.installTwice(t, "demo")
	redirect(t, p.post(plugURL+"/delete", "digest", s.digest(t, "shop"), "name", "demo", "confirm", "yes"), plugURL+"?done=plugin-deleted")
	if s.installed(t, "demo") != echoPlugin("second") || s.previous(t, "demo") == "" {
		t.Error("the files are gone")
	}
	root := s.paths(t, "shop").Root
	if w := p.post("/projects/shop/delete", "confirm", "shop"); w.Code != 303 {
		t.Fatal(w.Code)
	}
	if _, err := os.Lstat(filepath.Join(root, "plugin-previous")); err == nil {
		t.Error("the previous version is still there")
	}
}

// Files that somebody unpacked one folder too deep are not the same as those of
// a zip file, although a zip file may have them there.
func TestFilesInAFolderTooDeep(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	s.broken(t, "shop", `{"plugins":[{"name":"demo"}]}`)
	digest := s.digest(t, "shop")
	zipped := string(zipOf(t, "init.lua", echoPlugin("one")))
	live := filepath.Dir(s.pluginFile(t, "demo/shop-main", echoPlugin("one")))
	live = filepath.Dir(live)
	redirect(t, p.post(plugURL+"/upload", "digest", digest, "name", "demo", "file", zipped, "confirm", "yes"), plugURL+"?done=plugin-installed")
	if s.installed(t, "demo") != echoPlugin("one") {
		t.Fatal("not installed")
	}
	has(t, detailOf(t, p.get(demoPage)), ">fut<")

	// The page does not take the record for the files either.
	s.shelved(t, "demo.zip", zipped)
	has(t, detailOf(t, p.get(demoPage)), "naprakész")
	must(t, os.Mkdir(filepath.Join(live, "deep"), 0o700))
	must(t, os.Rename(filepath.Join(live, "init.lua"), filepath.Join(live, "deep", "init.lua")))
	w := p.get(demoPage)
	hasNot(t, w, "naprakész")
	has(t, w, "nincsenek fájljai", "a szerver mappájából</button>", "eltér")
	redirect(t, p.post(plugURL+"/install", "digest", digest, "name", "demo"), plugURL+"?done=plugin-installed")
	must(t, os.WriteFile(filepath.Join(live, "init.lua"), []byte(echoPlugin("edited")), 0o600))
	w = p.get(demoPage)
	has(t, w, "a telepítés óta megváltoztak", "eltér", "Frissítés a szerver mappájából")
	redirect(t, p.post(plugURL+"/install", "digest", digest, "name", "demo"), plugURL+"?done=plugin-installed")
	if s.installed(t, "demo") != echoPlugin("one") {
		t.Error("not replaced")
	}
}

func TestInstallTellsWhenTheOldFilesCannotBeKept(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	s.broken(t, "shop", gitPlugin("demo"))
	kv := []string{"digest", s.digest(t, "shop"), "name", "demo"}
	redirect(t, p.post(plugURL+"/sync", kv...), plugURL+"?done=plugin-synced")
	must(t, os.WriteFile(filepath.Join(s.paths(t, "shop").Root, "plugin-previous"), nil, 0o600))
	s.fetch = pluginRepo("c2", echoPlugin("two"))
	s.log.reset()
	w := p.post(plugURL+"/sync", kv...)
	code(t, w, 500)
	has(t, w, "eddigi változata maradt")
	if s.installed(t, "demo") != echoPlugin("one") || !strings.Contains(s.log.String(), "not a directory") {
		t.Error(s.installed(t, "demo"), s.log.String())
	}
}

// When the time is over, the page does not say that the files are as installed.
func TestPageThatCannotCheckTheFiles(t *testing.T) {
	s := newOffice(t)
	p := s.sysadmin(t, "sam")
	s.broken(t, "shop", `{"plugins":[{"name":"demo"}]}`)
	zipped := string(zipOf(t, "init.lua", echoPlugin("one")))
	s.shelved(t, "demo.zip", zipped)
	redirect(t, p.post(plugURL+"/upload", "digest", s.digest(t, "shop"), "name", "demo", "file", zipped), plugURL+"?done=plugin-installed")
	w := p.get(demoPage)
	has(t, w, "naprakész")
	hasNot(t, w, "nem ellenőrizhető")
	s.liveWait = 0
	w = p.get(demoPage)
	has(t, w, "fut, nem ellenőrizhető", "Most nem ellenőrizhető")
	hasNot(t, w, "naprakész", "eltér<", "megváltoztak a szerveren")
}
