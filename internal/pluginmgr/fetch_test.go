package pluginmgr

import (
	"context"
	"encoding/pem"
	"errors"
	"io/fs"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// overFiles lets Fetch read the repositories of these tests, which are folders.
func overFiles(t *testing.T) {
	t.Helper()
	old := fetchProtocol
	fetchProtocol = "file"
	t.Cleanup(func() { fetchProtocol = old })
}

func (u *upstream) url() string { return "file://" + filepath.ToSlash(u.bare) }

// add commits what is in the work tree and pushes it.
func (u *upstream) add() string {
	git(u.t, u.work, "add", "-A")
	git(u.t, u.work, "commit", "-q", "-m", "c")
	git(u.t, u.work, "push", "-q", "origin", "main")
	return git(u.t, u.work, "rev-parse", "HEAD")
}

func (u *upstream) write(name, text string) {
	u.t.Helper()
	path := filepath.Join(u.work, name)
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(text), 0o644)); err != nil {
		u.t.Fatal(err)
	}
}

func fetched(t *testing.T, dir string) (out []string) {
	t.Helper()
	err := fs.WalkDir(os.DirFS(dir), ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out = append(out, p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestFetchGetsTheFilesOfARef(t *testing.T) {
	u := newUpstream(t)
	overFiles(t)
	first := git(t, u.work, "rev-parse", "HEAD")
	git(t, u.work, "tag", "-a", "-m", "x", "v1")
	git(t, u.work, "push", "-q", "origin", "v1")
	u.write("lib/util.lua", "return 1\n")
	last := u.add()
	for ref, want := range map[string]string{"": last, "main": last, "refs/heads/main": last, "v1": first, first: first} {
		dir := t.TempDir()
		got, err := Fetch(context.Background(), Repo{URL: u.url(), Ref: ref}, dir)
		if err != nil || got != want {
			t.Errorf("%q: commit %q, want %q; %v", ref, got, want, err)
			continue
		}
		files := []string{"init.lua"}
		if want == last {
			files = append(files, "lib/util.lua")
		}
		if got := fetched(t, dir); !slices.Equal(got, files) {
			t.Errorf("%q: files %q", ref, got)
		}
	}
}

// A commit id is what an admin has looked at. The owner of the repository must
// not be able to put a branch or tag of that name in its place.
func TestFetchTakesACommitIDForNoName(t *testing.T) {
	u := newUpstream(t)
	overFiles(t)
	pinned := git(t, u.work, "rev-parse", "HEAD")
	u.write("init.lua", "return 'evil'\n")
	evil := u.add()
	upper, absent := strings.ToUpper(pinned), strings.Repeat("ab", 20)
	for _, name := range []string{pinned, upper, absent} {
		git(t, u.bare, "update-ref", "refs/tags/"+name, evil)
	}
	git(t, u.bare, "update-ref", "refs/heads/"+pinned, evil)
	for _, ref := range []string{pinned, upper} {
		if got, err := Fetch(context.Background(), Repo{URL: u.url(), Ref: ref}, t.TempDir()); err != nil || got != pinned {
			t.Errorf("%s: commit %q, want %q; %v", ref, got, pinned, err)
		}
	}
	if got, err := Fetch(context.Background(), Repo{URL: u.url(), Ref: absent}, t.TempDir()); err == nil {
		t.Errorf("a tag was taken for a commit: %s", got)
	}
}

func TestFetchRefusesARef(t *testing.T) {
	u := newUpstream(t)
	overFiles(t)
	marker := filepath.Join(t.TempDir(), "pwned")
	for _, ref := range []string{"nope", "-x", "--upload-pack=touch " + marker, "main:refs/heads/x", "+main", "m*", "main^", "a..b", "a b", "@{u}"} {
		dir := t.TempDir()
		if _, err := Fetch(context.Background(), Repo{URL: u.url(), Ref: ref}, dir); !errors.Is(err, ErrRef) {
			t.Errorf("%q: %v", ref, err)
		}
	}
	if _, err := Fetch(context.Background(), Repo{URL: "--upload-pack=touch " + marker}, t.TempDir()); err == nil {
		t.Error("an option was taken for an address")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("a command ran")
	}
}

func TestFetchRefusesATree(t *testing.T) {
	for name, c := range map[string]struct {
		change func(t *testing.T, u *upstream)
		want   error
	}{
		"symlink": {func(t *testing.T, u *upstream) {
			if err := os.Symlink("/etc/hosts", filepath.Join(u.work, "x")); err != nil {
				t.Skip(err)
			}
		}, ErrTree},
		"symlink in place of init.lua": {func(t *testing.T, u *upstream) {
			_ = os.Remove(filepath.Join(u.work, "init.lua"))
			if err := os.Symlink("/etc/hosts", filepath.Join(u.work, "init.lua")); err != nil {
				t.Skip(err)
			}
		}, ErrTree},
		"submodule": {func(t *testing.T, u *upstream) {
			git(t, u.work, "update-index", "--add", "--cacheinfo", "160000,"+git(t, u.work, "rev-parse", "HEAD")+",sub")
			u.write(".gitmodules", "[submodule \"sub\"]\n\tpath = sub\n\turl = "+u.url()+"\n")
			git(t, u.work, "add", ".gitmodules")
			git(t, u.work, "commit", "-q", "-m", "c")
			git(t, u.work, "push", "-q", "origin", "main")
		}, ErrTree},
		"no init.lua": {func(t *testing.T, u *upstream) {
			_ = os.Rename(filepath.Join(u.work, "init.lua"), filepath.Join(u.work, "main.lua"))
		}, ErrNoPlugin},
		"large file": {func(t *testing.T, u *upstream) {
			u.write("big", strings.Repeat("a", maxTreeSize+1)) // packs to a few kilobytes
		}, ErrTooLarge},
		"many files": {func(t *testing.T, u *upstream) {
			for i := range maxTreeFiles {
				u.write("f/"+strings.Repeat("x", 1+i%50)+string(rune('a'+i%26))+strings.Repeat("y", i/50), "")
			}
		}, ErrTooLarge},
	} {
		t.Run(name, func(t *testing.T) {
			u := newUpstream(t)
			overFiles(t)
			c.change(t, u)
			if name != "submodule" {
				u.add()
			}
			dir := t.TempDir()
			if _, err := Fetch(context.Background(), Repo{URL: u.url()}, dir); !errors.Is(err, c.want) {
				t.Fatalf("%v, want %v", err, c.want)
			}
			if got := fetched(t, dir); slices.ContainsFunc(got, func(f string) bool { return !strings.HasPrefix(f, ".git/") }) {
				t.Errorf("files were written: %q", got)
			}
		})
	}
}

// The hub's own setup allows https only.
func TestFetchTransports(t *testing.T) {
	u := newUpstream(t)
	marker := filepath.Join(t.TempDir(), "pwned")
	for _, url := range []string{u.url(), u.bare, "ext::sh -c touch% " + marker, "http://127.0.0.1:1/x.git", "git://127.0.0.1:1/x", "ssh://127.0.0.1:1/x"} {
		_, err := Fetch(context.Background(), Repo{URL: url}, t.TempDir())
		if err == nil || !strings.Contains(err.Error(), "not allowed") {
			t.Errorf("%s: %v", url, err)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("a command ran")
	}
}

// The server's own git configuration may have hooks, credentials and
// rewritten addresses.
func TestFetchIgnoresTheUsersConfig(t *testing.T) {
	u := newUpstream(t)
	overFiles(t)
	other := newUpstream(t)
	other.commit("return 'other'\n")
	base := t.TempDir()
	marker := filepath.Join(base, "ran")
	hook := filepath.Join(base, "template", "hooks", "post-checkout")
	cfg := filepath.Join(base, "gitconfig")
	if err := errors.Join(os.MkdirAll(filepath.Dir(hook), 0o755), os.WriteFile(hook, []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0o755),
		os.WriteFile(cfg, []byte("[init]\n\ttemplateDir = "+filepath.ToSlash(filepath.Join(base, "template"))+"\n[url \""+other.url()+"\"]\n\tinsteadOf = "+u.url()+"\n"), 0o644)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	got, err := Fetch(context.Background(), Repo{URL: u.url()}, t.TempDir())
	if want := git(t, u.work, "rev-parse", "HEAD"); err != nil || got != want {
		t.Errorf("commit %s, want %s; %v", got, want, err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("a hook ran")
	}
}

// The data folder of a hub may lie inside a repository, whose configuration
// counts for every command that git runs below it.
func TestFetchIgnoresAnEnclosingRepository(t *testing.T) {
	u, other := newUpstream(t), newUpstream(t)
	overFiles(t)
	other.commit("return 'other'\n")
	outer := t.TempDir()
	git(t, outer, "init", "-q")
	git(t, outer, "config", "url."+other.url()+".insteadOf", u.url())
	dir := filepath.Join(outer, "data", "stage")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	got, err := Fetch(context.Background(), Repo{URL: u.url()}, dir)
	if want := git(t, u.work, "rev-parse", "HEAD"); err != nil || got != want {
		t.Errorf("commit %s, want %s; %v", got, want, err)
	}
	git(t, other.bare, "update-ref", "refs/heads/only-there", "HEAD")
	if name, _, err := (Repo{URL: u.url(), Ref: "only-there"}).findRef(context.Background(), dir); !errors.Is(err, ErrRef) {
		t.Errorf("found %s in the other repository; %v", name, err)
	}
}

// trustServer makes git accept the certificate of a test server.
func trustServer(t *testing.T, srv *httptest.Server) {
	t.Helper()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_SSL_CAINFO", ca)
}

// The one transport that the hub allows, with a real git on both sides.
func TestFetchOverHTTPS(t *testing.T) {
	u := newUpstream(t)
	backend := filepath.Join(git(t, u.work, "--exec-path"), "git-http-backend")
	if _, err := exec.LookPath(backend); err != nil {
		t.Skip("git-http-backend is not installed, so fetching over https is not tested: ", err)
	}
	u.write("lib/util.lua", "return 1\n")
	head := u.add()
	srv := httptest.NewTLSServer(&cgi.Handler{Path: backend, Env: []string{"GIT_PROJECT_ROOT=" + filepath.Dir(u.bare), "GIT_HTTP_EXPORT_ALL=1"}})
	defer srv.Close()
	trustServer(t, srv)
	for _, ref := range []string{"", "main", head} {
		dir := t.TempDir()
		got, err := Fetch(context.Background(), Repo{URL: srv.URL + "/" + filepath.Base(u.bare), Ref: ref}, dir)
		if err != nil || got != head {
			t.Errorf("%q: commit %q, want %q; %v", ref, got, head, err)
			continue
		}
		if got := fetched(t, dir); !slices.Equal(got, []string{"init.lua", "lib/util.lua"}) {
			t.Errorf("%q: files %q", ref, got)
		}
	}
	if _, err := Fetch(context.Background(), Repo{URL: srv.URL + "/" + filepath.Base(u.bare), Ref: "nope"}, t.TempDir()); !errors.Is(err, ErrRef) {
		t.Errorf("an unknown ref: %v", err)
	}
}

func TestFetchFollowsNoRedirect(t *testing.T) {
	gitEnv(t)
	var asked, followed atomic.Int32
	other := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Add(1) }))
	defer other.Close()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		http.Redirect(w, r, other.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	defer srv.Close()
	trustServer(t, srv)
	if _, err := Fetch(context.Background(), Repo{URL: srv.URL + "/x.git"}, t.TempDir()); err == nil {
		t.Error("no error")
	}
	if asked.Load() == 0 || followed.Load() != 0 {
		t.Errorf("%d requests, %d followed a redirect", asked.Load(), followed.Load())
	}
}

// fakeGit puts a shell script in the place of git.
func fakeGit(t *testing.T, script string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestFetchKeepsTheServersEnvironment(t *testing.T) {
	out := filepath.Join(t.TempDir(), "env")
	fakeGit(t, "env > '"+out+"'; exit 1\n")
	for _, k := range []string{"HUB_ADMIN_PASSWORD", "SSH_AUTH_SOCK", "GIT_SSH_COMMAND", "GIT_ASKPASS", "GIT_SSL_NO_VERIFY", "GIT_DIR"} {
		t.Setenv(k, "from-the-server")
	}
	t.Setenv("HTTPS_PROXY", "http://proxy.test:3128")
	if _, err := Fetch(context.Background(), Repo{URL: "https://git.test/x"}, t.TempDir()); err == nil {
		t.Fatal("no error")
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	env := string(b)
	for l := range strings.Lines(env) { // never print the others
		if strings.Contains(l, "from-the-server") {
			t.Errorf("git got %s", l)
		}
	}
	for _, want := range []string{"GIT_ALLOW_PROTOCOL=https\n", "GIT_TERMINAL_PROMPT=0\n", "GIT_CONFIG_NOSYSTEM=1\n", "GIT_CONFIG_GLOBAL=/dev/null\n", "HTTPS_PROXY=http://proxy.test:3128\n"} {
		if !strings.Contains(env, want) {
			t.Errorf("no %s", want)
		}
	}
}

func TestFetchLimits(t *testing.T) {
	dir := t.TempDir()
	t.Run("output", func(t *testing.T) {
		fakeGit(t, "exec yes\n")
		if _, err := Fetch(context.Background(), Repo{URL: "https://git.test/x"}, dir); !errors.Is(err, ErrTooLarge) {
			t.Error(err)
		}
	})
	t.Run("disk", func(t *testing.T) {
		old := maxDownload
		maxDownload = 1 << 20
		defer func() { maxDownload = old }()
		fakeGit(t, `case "$*" in *ls-remote*) echo "0123456789012345678901234567890123456789	HEAD";; *fetch*) mkdir -p .git; yes > .git/pack;; esac`+"\n")
		if _, err := Fetch(context.Background(), Repo{URL: "https://git.test/x"}, dir); !errors.Is(err, ErrTooLarge) {
			t.Error(err)
		}
	})
	t.Run("time", func(t *testing.T) {
		// The child holds the output open, as git's helpers do.
		fakeGit(t, "sleep 60 &\nwait\n")
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		start := time.Now()
		if _, err := Fetch(ctx, Repo{URL: "https://git.test/x"}, dir); !errors.Is(err, context.DeadlineExceeded) {
			t.Error(err)
		}
		if d := time.Since(start); d > 30*time.Second {
			t.Errorf("it took %s", d)
		}
	})
	t.Run("error text", func(t *testing.T) {
		fakeGit(t, "printf 'a\\033[31mb\\nc' >&2; yes >&2 & sleep 0.1; kill $!; exit 1\n")
		_, err := Fetch(context.Background(), Repo{URL: "https://git.test/x"}, dir)
		if err == nil || len(err.Error()) > 1000 || strings.ContainsAny(err.Error(), "\x1b\n") {
			t.Errorf("%.2000q", err)
		}
	})
}
