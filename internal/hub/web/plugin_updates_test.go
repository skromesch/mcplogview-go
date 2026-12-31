package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/gittest"
	"github.com/skromesch/mcplogview-go/internal/hub/access"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/settings"
	"github.com/skromesch/mcplogview-go/internal/pluginmgr"
)

// idle waits until no check for a newer version runs.
func (s *site) idle(t *testing.T) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		s.updates.mu.Lock()
		n := len(s.updates.runs) + s.updates.busy
		s.updates.mu.Unlock()
		if n == 0 {
			return
		}
	}
	t.Fatal("a check does not end")
}

// fromGit gives the plugin files as a sync from the address leaves them.
func (s *site) fromGit(t *testing.T, name, address string) {
	t.Helper()
	_, err := project.InstallPlugin(t.Context(), s.paths(t, "shop"), project.PluginInstall{Name: name, Allowed: func() error { return nil },
		Try: func(context.Context, string) error { return nil },
		Get: func(_ context.Context, dir string) (pluginmgr.LockEntry, error) {
			return pluginmgr.LockEntry{Git: address, Commit: "c0"}, os.WriteFile(filepath.Join(dir, "init.lua"), []byte(echoPlugin(name)), 0o600)
		}})
	must(t, err)
}

// remoteCommits stands for repositories: it answers with a commit and counts.
type remoteCommits struct {
	mu     sync.Mutex
	commit string
	err    error
	calls  int
	last   pluginmgr.Repo
}

func (r *remoteCommits) set(commit string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commit, r.err = commit, err
}

func (r *remoteCommits) asked() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func (r *remoteCommits) latest(_ context.Context, repo pluginmgr.Repo) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	r.last = repo
	return r.commit, r.err
}

const (
	commitA = "aaaaaaaaaaaa1111111111111111111111111111"
	commitB = "bbbbbbbbbbbb2222222222222222222222222222"
)

// followed is a hub whose plugin demo is synced from a repository at commitA.
func followed(t *testing.T, block string) (*site, *person, *remoteCommits) {
	t.Helper()
	s := newOffice(t)
	far := &remoteCommits{commit: commitA}
	s.latest, s.fetch = far.latest, pluginRepo(commitA, echoPlugin("one"))
	s.broken(t, "shop", `{"plugins":[`+block+`]}`)
	sam := s.sysadmin(t, "sam")
	redirect(t, s.act(t, sam, "/sync", "demo"), plugURL+"?done=plugin-synced")
	return s, sam, far
}

const demoBlock = `{"name":"demo","git":"https://git.example/demo.git","ref":"main"}`

var primary = regexp.MustCompile(`<(?:button|a)[^>]*class="(?:button )?primary"[^>]*>([^<]*)<`)

func primaries(w *httptest.ResponseRecorder) (out []string) {
	for _, m := range primary.FindAllStringSubmatch(w.Body.String(), -1) {
		out = append(out, m[1])
	}
	return out
}

func TestUpdateStates(t *testing.T) {
	s, sam, far := followed(t, demoBlock)
	see := func(texts ...string) *httptest.ResponseRecorder {
		t.Helper()
		w := sam.get(demoPage)
		code(t, w, 200)
		checkPage(t, "update", w)
		has(t, detailOf(t, w), append(texts, commitA[:12])...)
		return w
	}
	// The list starts nothing and claims nothing.
	w := sam.get(plugURL)
	hasNot(t, w, "naprakész", "újabb változat")
	if far.asked() != 0 {
		t.Error("the list asked the host")
	}
	w = see("ellenőrzés folyamatban", "Töltsd újra")
	hasNot(t, w, "naprakész", "még nem ellenőrizve")
	s.idle(t)
	hasNot(t, see("naprakész", "épp most", plugURL+"/update-check"), "újabb változat", "folyamatban")
	if far.asked() != 1 || far.last.Ref != "main" || far.last.URL != "https://git.example/demo.git" {
		t.Errorf("%d calls, %+v", far.asked(), far.last)
	}

	// It stays for 15 minutes.
	far.set(commitB, nil)
	s.clk.add(14 * time.Minute)
	see("naprakész", "14 perce")
	s.idle(t)
	if far.asked() != 1 {
		t.Errorf("%d calls", far.asked())
	}
	s.clk.add(time.Minute)
	see("naprakész", "15 perce", "most ellenőrzi")
	s.idle(t)
	w = see("újabb változat", commitB[:12], "épp most")
	hasNot(t, w, "naprakész")
	if got := primaries(w); len(got) != 1 || got[0] != "Szinkronizálás" {
		t.Errorf("primary buttons %q", got)
	}
	for _, target := range []string{plugURL, demoPage} {
		has(t, sam.get(target), `<span class="item-note">fut, újabb változat</span>`)
	}
	if far.asked() != 2 {
		t.Errorf("%d calls", far.asked())
	}
	delete(sam.cookies, languageCookie)
	en := sam.get(demoPage)
	has(t, en, "a newer version:", "running, newer version", "Last check: just now", "Check now")
	sam.post("/language", "lang", "hu")

	// A project admin learns neither the commit nor that there is one.
	paul := s.person(t, "paul", on("project", "shop", access.Admin))
	for _, target := range []string{plugURL, demoPage} {
		w := paul.get(target)
		code(t, w, 200)
		hasNot(t, w, "újabb változat", commitA[:12], commitB[:12], "git.example", "update-check", "llenőrzés")
	}

	// A failure is remembered as well, and is never taken for "up to date".
	far.set("", fmt.Errorf("git ls-remote: %w", pluginmgr.ErrUnreachable))
	s.clk.add(15 * time.Minute)
	see("újabb változat", "most ellenőrzi")
	s.idle(t)
	for range 3 {
		w = see("nem ellenőrizhető", "nem éri el a repó hosztját")
		hasNot(t, w, "naprakész", "újabb változat", "most ellenőrzi")
	}
	if far.asked() != 3 {
		t.Errorf("%d calls", far.asked())
	}
	hasNot(t, sam.get(plugURL), "újabb változat")
	far.set("", pluginmgr.ErrRef)
	redirect(t, s.act(t, sam, "/update-check", "demo"), plugURL+"?done=plugin-update-checked")
	hasNot(t, see("nem ellenőrizhető", "Ez az ág vagy címke már nincs meg a repóban: main."), "tölthető le")
	if r := s.lastChange(t); r.Action != "plugin update check" || r.Args != `name="demo" host=git.example` || r.Result != "error" {
		t.Errorf("%+v", r)
	}
	far.set(commitA, nil)
	redirect(t, s.act(t, sam, "/update-check", "demo"), plugURL+"?done=plugin-update-checked")
	see("naprakész")
	if r := s.lastChange(t); r.Result != "ok" {
		t.Errorf("%+v", r)
	}

	// Nothing survives a restart.
	n := s.restart(func(*settings.Settings) {})
	n.latest = far.latest
	b := *sam
	b.browser = &browser{t: t, h: n.Handler, addr: sam.addr, cookies: sam.cookies, header: sam.header}
	calls := far.asked()
	hasNot(t, b.get(plugURL), "naprakész")
	hasNot(t, b.get(demoPage), "naprakész")
	n.idle(t)
	has(t, b.get(demoPage), "naprakész")
	if far.asked() != calls+1 {
		t.Errorf("%d calls after the restart", far.asked()-calls)
	}
}

// After each of these the old result says nothing any more.
func TestUpdateForgets(t *testing.T) {
	block := func(more string) string {
		return `{"name":"demo","git":"https://git.example/demo.git","ref":"main"` + more + `}`
	}
	for name, change := range map[string]func(t *testing.T, s *site, sam *person){
		"sync": func(t *testing.T, s *site, sam *person) {
			s.fetch = pluginRepo(commitB, echoPlugin("two"))
			redirect(t, s.act(t, sam, "/sync", "demo"), plugURL+"?done=plugin-synced")
		},
		"sync without a change": func(t *testing.T, s *site, sam *person) {
			redirect(t, s.act(t, sam, "/sync", "demo"), plugURL+"?done=plugin-synced")
		},
		"token": func(t *testing.T, s *site, sam *person) {
			redirect(t, s.act(t, sam, "/git-token", "demo", "git-token", "x"), plugURL+"?done=plugin-git-token-set")
		},
		"there and back": func(t *testing.T, s *site, sam *person) {
			s.act(t, sam, "/git", "demo", "git", "https://git.example/other.git", "ref", "main")
			redirect(t, s.act(t, sam, "/git", "demo", "git", "https://git.example/demo.git", "ref", "main"), plugURL+"?done=plugin-git-saved")
		},
		"removed and back": func(t *testing.T, s *site, sam *person) {
			redirect(t, s.act(t, sam, "/delete", "demo", "confirm", "yes"), plugURL+"?done=plugin-deleted")
			redirect(t, sam.post(plugURL, "digest", s.digest(t, "shop"), "block", block("")), plugURL+"?done=plugin-added")
		},
		"token on the server": func(t *testing.T, s *site, _ *person) {
			must(t, project.SetGitToken(s.paths(t, "shop"), "demo", "https://git.example/demo.git", "", "x"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, sam, far := followed(t, demoBlock)
			far.set(commitB, nil)
			sam.get(demoPage)
			s.idle(t)
			has(t, sam.get(plugURL), "újabb változat")
			change(t, s, sam)
			far.set("", errors.New("x"))
			hasNot(t, sam.get(plugURL), "újabb változat", "naprakész")
			calls := far.asked()
			w := sam.get(demoPage)
			has(t, w, "ellenőrzés folyamatban")
			hasNot(t, w, "újabb változat", "naprakész")
			s.idle(t)
			if far.asked() != calls+1 {
				t.Errorf("%d calls", far.asked()-calls)
			}
		})
	}
	// Another address, ref or folder: the files are not from there.
	for _, form := range [][]string{{"git", "https://git.example/other.git", "ref", "main"}, {"git", "https://git.example/demo.git", "ref", "v2"}, {"git", "https://git.example/demo.git", "ref", "main", "subdir", "x"}} {
		s, sam, far := followed(t, demoBlock)
		sam.get(demoPage)
		s.idle(t)
		redirect(t, s.act(t, sam, "/git", "demo", form...), plugURL+"?done=plugin-git-saved")
		w := sam.get(demoPage)
		has(t, w, "más címről, refről vagy mappából származnak")
		hasNot(t, w, "naprakész", "ellenőrzés folyamatban", plugURL+"/update-check")
		code(t, s.act(t, sam, "/update-check", "demo"), 400)
		s.idle(t)
		if far.asked() != 1 {
			t.Errorf("%q: %d calls", form, far.asked())
		}
	}
	// A restore brings back what is no longer the latest.
	s, sam, far := followed(t, demoBlock)
	s.fetch = pluginRepo(commitB, echoPlugin("two"))
	far.set(commitB, nil)
	s.act(t, sam, "/sync", "demo")
	sam.get(demoPage)
	s.idle(t)
	has(t, sam.get(demoPage), "naprakész")
	redirect(t, s.act(t, sam, "/restore", "demo", "previous", s.previous(t, "demo")), plugURL+"?done=plugin-restored")
	hasNot(t, sam.get(plugURL), "naprakész", "újabb változat")
	hasNot(t, sam.get(demoPage), "naprakész")
	s.idle(t)
	has(t, sam.get(demoPage), "újabb változat")
}

// What did not come from git, or is fixed, is not compared with it.
func TestNoUpdateCheck(t *testing.T) {
	s, sam, far := followed(t, `{"name":"demo","git":"https://git.example/demo.git","ref":"`+strings.ToUpper(commitA)+`"}`)
	quiet := func(name string, w *httptest.ResponseRecorder) {
		t.Helper()
		checkPage(t, name, w)
		hasNot(t, w, "naprakész", "folyamatban", "még nem ellenőrizve", plugURL+"/update-check")
		w = s.act(t, sam, "/update-check", "demo")
		code(t, w, 400)
		s.idle(t)
		if far.asked() != 0 {
			t.Errorf("%s: %d calls", name, far.asked())
		}
	}
	w := sam.get(demoPage)
	has(t, w, "ehhez a commithoz rögzítve")
	quiet("fixed", w)

	s, sam, far = followed(t, demoBlock)
	s.pluginFile(t, "demo", echoPlugin("by hand"))
	w = sam.get(demoPage)
	has(t, w, "A fájlok a telepítés óta megváltoztak a szerveren", "<dt>Változat</dt>", "Nincs összehasonlítva a repóval, mert a fájlokat a szerveren módosították")
	quiet("changed by hand", w)

	s, sam, far = followed(t, demoBlock)
	redirect(t, s.act(t, sam, "/upload", "demo", "file", string(zipOf(t, "init.lua", echoPlugin("zip")))), plugURL+"?done=plugin-installed")
	quiet("a zip", sam.get(demoPage))

	s, sam, far = followed(t, demoBlock)
	must(t, os.Remove(filepath.Join(s.paths(t, "shop").Plugins(), "plugins.lock.json")))
	quiet("copied by hand", sam.get(demoPage))

	s, sam, far = followed(t, demoBlock)
	s.d.Settings.PluginGitHosts = []string{"other.example"}
	w = sam.get(demoPage)
	has(t, w, "HUB_PLUGIN_GIT_HOSTS")
	quiet("a host that is not on the list", w)
}

func TestUpdateOfAFolder(t *testing.T) {
	s, sam, far := followed(t, `{"name":"demo","git":"https://git.example/demo.git","subdir":"tools/logs"}`)
	far.set(commitB, nil)
	sam.get(demoPage)
	s.idle(t)
	w := sam.get(demoPage)
	has(t, w, "a repóban újabb commit van", commitB[:12], "lehet, hogy a plugint nem érinti", "fut, a repóban újabb commit van</span>")
	delete(sam.cookies, languageCookie)
	has(t, sam.get(plugURL), "running, the repository has a newer commit</span>")
	sam.post("/language", "lang", "hu")
	hasNot(t, w, "újabb változat", "naprakész")
}

// One check of a plugin at a time, a few of the hub, and no page waits.
func TestUpdateChecksAreFew(t *testing.T) {
	s, sam, _ := followed(t, demoBlock)
	var now, most, calls atomic.Int32
	release := make(chan struct{})
	s.latest = func(ctx context.Context, _ pluginmgr.Repo) (string, error) {
		calls.Add(1)
		n := now.Add(1)
		defer now.Add(-1)
		for old := most.Load(); n > old && !most.CompareAndSwap(old, n); old = most.Load() {
		}
		select {
		case <-release:
			return commitA, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	start := time.Now()
	var wg sync.WaitGroup
	for range 20 {
		b := &browser{t: t, h: s.Handler, addr: sam.addr, cookies: map[string]*http.Cookie{"hub_session": sam.cookies["hub_session"]}, header: http.Header{}}
		wg.Go(func() {
			if w := b.get(demoPage); w.Code != 200 || !strings.Contains(w.Body.String(), "checking now") {
				t.Errorf("%d", w.Code)
			}
		})
	}
	wg.Wait()
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("the pages took %s", d)
	}
	if calls.Load() != 1 {
		t.Errorf("%d checks of one plugin", calls.Load())
	}
	// Check now waits for the one that runs.
	answer := make(chan *httptest.ResponseRecorder)
	other := &person{&browser{t: t, h: s.Handler, addr: sam.addr, cookies: map[string]*http.Cookie{"hub_session": sam.cookies["hub_session"]}, header: http.Header{}}, sam.user, sam.csrf}
	digest := s.digest(t, "shop")
	go func() { answer <- other.post(plugURL+"/update-check", "digest", digest, "name", "demo") }()
	select {
	case <-answer:
		t.Error("it did not wait")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	redirect(t, <-answer, plugURL+"?done=plugin-update-checked")
	s.idle(t)
	if calls.Load() != 1 {
		t.Errorf("%d checks of one plugin", calls.Load())
	}

	// Many plugins.
	release = make(chan struct{})
	var blocks []string
	for i := range maxUpdateChecks + 3 {
		blocks = append(blocks, fmt.Sprintf(`{"name":"p%d","enabled":false,"git":"https://git.example/p"}`, i))
	}
	s.broken(t, "shop", `{"plugins":[`+strings.Join(blocks, ",")+`]}`)
	for i := range blocks {
		s.fromGit(t, fmt.Sprintf("p%d", i), "https://git.example/p")
	}
	calls.Store(0)
	most.Store(0)
	for i := range blocks {
		w := sam.get(fmt.Sprintf("%s?name=p%d", plugURL, i))
		if i < maxUpdateChecks {
			has(t, w, "ellenőrzés folyamatban")
			hasNot(t, w, "más ellenőrzések")
		} else {
			has(t, w, "még nem ellenőrizve", "A hubon épp más ellenőrzések futnak. Töltsd újra az oldalt kicsit később.")
		}
	}
	w := s.act(t, sam, "/update-check", fmt.Sprintf("p%d", len(blocks)-1))
	code(t, w, 409)
	has(t, w, "más ellenőrzések")
	close(release)
	s.idle(t)
	if most.Load() > maxUpdateChecks || calls.Load() != maxUpdateChecks {
		t.Errorf("%d at the same time, %d in all", most.Load(), calls.Load())
	}
}

// A change stops the check that it makes useless, and its answer does not count.
func TestUpdateCheckStops(t *testing.T) {
	s, sam, _ := followed(t, demoBlock)
	started, stopped := make(chan struct{}, 9), make(chan struct{}, 9)
	hang := func(ctx context.Context, _ pluginmgr.Repo) (string, error) {
		started <- struct{}{}
		<-ctx.Done()
		stopped <- struct{}{}
		return commitB, nil // as if the answer had come at the same moment
	}
	s.latest = hang
	ends := func(what string) {
		t.Helper()
		select {
		case <-stopped:
		case <-time.After(10 * time.Second):
			t.Fatal(what, "did not stop it")
		}
		s.idle(t)
		if len(s.updates.known) != 0 {
			t.Errorf("%s: its answer was kept", what)
		}
	}
	sam.get(demoPage)
	<-started
	s.act(t, sam, "/git-token", "demo", "git-token", "x")
	ends("a new token")
	sam.get(demoPage)
	<-started
	redirect(t, s.act(t, sam, "/sync", "demo"), plugURL+"?done=plugin-synced")
	ends("a sync")

	s.updateWait = 50 * time.Millisecond
	redirect(t, s.act(t, sam, "/update-check", "demo"), plugURL+"?done=plugin-update-checked")
	<-started
	<-stopped
	s.idle(t)
	has(t, sam.get(demoPage), "nem ellenőrizhető", "nem válaszolt időben")
	s.updateWait = updateWait

	s.act(t, sam, "/sync", "demo")
	sam.get(demoPage)
	<-started
	redirect(t, sam.post("/projects/shop/delete", "confirm", "shop"), "/groups/web?done=project-deleted")
	ends("the removal of the project")

	s, sam, _ = followed(t, demoBlock)
	s.latest = hang
	sam.get(demoPage)
	<-started
	s.d.Manager.Close()
	if len(stopped) != 1 {
		t.Error("the stop of the hub did not wait for the check")
	}
	<-stopped
	s.idle(t)
	has(t, sam.get(demoPage), "még nem ellenőrizve")
}

// With a real git and a real, private repository.
func TestUpdateFromAPrivateRepository(t *testing.T) {
	s, address, commit := privateGit(t)
	s.latest = pluginmgr.Latest
	sam := s.sysadmin(t, "sam")
	page := plugURL + "?name=logs"
	redirect(t, s.act(t, sam, "", "logs", "from", "git", "git", address, "ref", "main", "subdir", "tools/logs", "git-token", gitSecret), plugURL+"?done=plugin-files-off")
	see := func(texts ...string) *httptest.ResponseRecorder {
		t.Helper()
		redirect(t, s.act(t, sam, "/update-check", "logs"), plugURL+"?done=plugin-update-checked")
		w := sam.get(page)
		checkPage(t, "update", w)
		has(t, w, texts...)
		return w
	}
	see("naprakész", commit[:12])
	next, err := gittest.Commit(filepath.Join(s.gitRoot, "acme"), "tools.git", map[string]string{"README.md": "new"})
	must(t, err)
	w := see("a repóban újabb commit van", next[:12])
	if got := primaries(w); len(got) != 1 {
		t.Errorf("primary buttons %q", got)
	}
	redirect(t, s.act(t, sam, "/sync", "logs"), plugURL+"?done=plugin-files-off")
	see("naprakész", next[:12])

	redirect(t, s.act(t, sam, "/git-token", "logs", "git-token", "MARK-git/wrong"), plugURL+"?done=plugin-git-token-set")
	w = see("nem ellenőrizhető", "elutasította a belépést", "még érvényes-e")
	hasNot(t, w, "naprakész", "MARK")
	if strings.Contains(s.log.String(), "MARK") {
		t.Error("the log has the token")
	}
	redirect(t, s.act(t, sam, "/git-token", "logs", "git-token", gitSecret), plugURL+"?done=plugin-git-token-set")
	_, err = gittest.Git(filepath.Join(s.gitRoot, "acme", "tools.git"), "branch", "-m", "main", "other")
	must(t, err)
	w = see("nem ellenőrizhető", "Ez az ág vagy címke már nincs meg a repóban: main.")
	s.noGitToken(t, w, sam.get("/audit"))
}

// The page answers at once although the host does not.
func TestUpdateFromASilentHost(t *testing.T) {
	s, _, _ := privateGit(t)
	s.latest = pluginmgr.Latest
	quiet := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-quiet:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(quiet) })
	s.fetch = pluginRepo(commitA, echoPlugin("one"))
	s.broken(t, "shop", `{"plugins":[{"name":"demo","git":"`+srv.URL+`/x.git"}]}`)
	sam := s.sysadmin(t, "sam")
	redirect(t, s.act(t, sam, "/sync", "demo"), plugURL+"?done=plugin-synced")
	start := time.Now()
	has(t, sam.get(demoPage), "ellenőrzés folyamatban")
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("the page took %s", d)
	}
	start = time.Now()
	s.d.Manager.Close()
	s.idle(t)
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("the stop took %s", d)
	}
}

func TestAgo(t *testing.T) {
	for d, want := range map[time.Duration][2]string{-time.Hour: {"just now", "épp most"}, 59 * time.Second: {"just now", "épp most"}, time.Minute: {"1 minute ago", "1 perce"}, 59 * time.Minute: {"59 minutes ago", "59 perce"},
		time.Hour: {"1 hour ago", "1 órája"}, 47 * time.Hour: {"47 hours ago", "47 órája"}, 48 * time.Hour: {"2 days ago", "2 napja"}} {
		if en, hu := pick("en", ago(d)), pick("hu", ago(d)); en != want[0] || hu != want[1] {
			t.Errorf("%s: %v, %v", d, en, hu)
		}
	}
}

// While the hub does not know whether the files are as installed, it neither
// claims anything nor says that they were changed.
func TestUpdateWhileTheFilesAreNotRead(t *testing.T) {
	s, sam, far := followed(t, demoBlock)
	far.set(commitB, nil)
	sam.get(demoPage)
	s.idle(t)
	wait := s.liveWait
	s.liveWait = 0
	s.clk.add(time.Hour)
	w := sam.get(demoPage)
	checkPage(t, "unknown", w)
	has(t, w, "<dt>Változat</dt>", commitA[:12], "most nem ellenőrizhető", "A hub nem tudta időben elolvasni a plugin fájljait. Töltsd újra", "fut, nem ellenőrizhető")
	hasNot(t, w, "újabb változat", "naprakész", "módosították")
	has(t, sam.get(plugURL), "fut, nem ellenőrizhető")
	w = s.act(t, sam, "/update-check", "demo")
	code(t, w, 409)
	has(t, w, "A hub nem tudta időben elolvasni a plugin fájljait. Próbáld újra kicsit később.")
	hasNot(t, w, "Nincs mit összehasonlítani")
	s.idle(t)
	if far.asked() != 1 {
		t.Errorf("%d calls", far.asked())
	}
	s.liveWait = wait
	has(t, sam.get(plugURL), "fut, újabb változat")
}

// Files without a digest: from an earlier version of the hub, or with a name that
// has none.
func TestUpdateWithoutADigest(t *testing.T) {
	const note = "A hub nem tudja megmondani, módosította-e valaki azóta a fájlokat a szerveren"
	s, sam, _ := followed(t, demoBlock)
	sam.get(demoPage)
	s.idle(t)
	hasNot(t, sam.get(demoPage), note)
	lock := filepath.Join(s.paths(t, "shop").Plugins(), "plugins.lock.json")
	b, err := os.ReadFile(lock)
	must(t, err)
	old := regexp.MustCompile(`,\s*"sha256": *"[0-9a-f]*"`).ReplaceAll(b, nil)
	if len(old) == len(b) {
		t.Fatalf("%s", b)
	}
	must(t, os.WriteFile(lock, old, 0o600))
	w := sam.get(demoPage)
	checkPage(t, "no digest", w)
	has(t, w, "naprakész", note, "Szinkronizálás után általában már igen")
	redirect(t, s.act(t, sam, "/sync", "demo"), plugURL+"?done=plugin-synced")
	hasNot(t, sam.get(demoPage), note)

	s.fetch = func(_ context.Context, _ pluginmgr.Repo, dir string) (string, error) {
		must(t, os.WriteFile(filepath.Join(dir, "a\\b.txt"), nil, 0o600))
		return commitB, os.WriteFile(filepath.Join(dir, "init.lua"), []byte(echoPlugin("two")), 0o600)
	}
	redirect(t, s.act(t, sam, "/sync", "demo"), plugURL+"?done=plugin-synced")
	has(t, sam.get(demoPage), note)
	if !strings.Contains(s.log.String(), "no checksum of the files of the plugin demo") {
		t.Error("not logged")
	}
}

// A check that a change stopped has no result, and the message does not claim one.
func TestCheckNowThatIsStopped(t *testing.T) {
	s, sam, far := followed(t, demoBlock)
	started := make(chan struct{}, 1)
	s.latest = func(ctx context.Context, _ pluginmgr.Repo) (string, error) {
		started <- struct{}{}
		<-ctx.Done()
		return "", ctx.Err()
	}
	digest := s.digest(t, "shop")
	answer := make(chan *httptest.ResponseRecorder)
	go func() { answer <- sam.post(plugURL+"/update-check", "digest", digest, "name", "demo", "stay", "1") }()
	<-started
	s.updates.forget("shop", "demo")
	w := <-answer
	redirect(t, w, plugURL+"?done=plugin-update-stopped&name=demo")
	if r := s.lastChange(t); r.Action != "plugin update check" || r.Result != "stopped" {
		t.Errorf("%+v", r)
	}
	s.latest = far.latest
	w = sam.get(w.Header().Get("Location"))
	has(t, w, "Az ellenőrzés eredmény nélkül leállt", `class="notice warn"`)
	hasNot(t, w, "véget ért")
	s.idle(t)

	// What the hub has no text for is in its log.
	far.set("", errors.New("odd"))
	s.act(t, sam, "/update-check", "demo")
	w = sam.get(demoPage)
	has(t, w, "A repót nem sikerült ellenőrizni. A részletek a hub naplójában vannak.")
	hasNot(t, w, "nem tölthető le")
	if log := s.log.String(); !strings.Contains(log, "could not be checked") || strings.Contains(log, "could not be fetched") {
		t.Error(log)
	}
}
