package pluginmgr

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/gittest"
)

const testToken = "MARK-tok/en+1=%"

// private serves the repositories in root to whoever has testToken.
func private(t *testing.T, root string) *httptest.Server {
	t.Helper()
	gitEnv(t)
	h, err := gittest.Handler(root, "oauth2", testToken)
	if err != nil {
		t.Skip("git-http-backend is not installed: ", err)
	}
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	trustServer(t, srv)
	return srv
}

func commit(t *testing.T, root string, files map[string]string) string {
	t.Helper()
	id, err := gittest.Commit(root, "tools.git", files)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestFetchFromAPrivateRepository(t *testing.T) {
	root := t.TempDir()
	srv := private(t, root)
	first := commit(t, root, map[string]string{"init.lua": "root", "tools/logs/init.lua": "one", "tools/logs/lib/a.lua": "a", "link": "-> /etc/hosts"})
	if _, err := gittest.Git(filepath.Join(root, "tools.git"), "tag", "-a", "-m", "x", "v1"); err != nil {
		t.Fatal(err)
	}
	last := commit(t, root, map[string]string{"tools/logs/init.lua": "two"})
	repo := Repo{URL: srv.URL + "/tools.git", Subdir: "tools/logs", User: "oauth2", Token: testToken}
	for ref, want := range map[string]string{"": last, "main": last, "v1": first, first: first} {
		repo.Ref = ref
		dir := t.TempDir()
		got, err := Fetch(context.Background(), repo, dir)
		if err != nil || got != want {
			t.Errorf("%q: %q, want %q; %v", ref, got, want, err)
			continue
		}
		if files := fetched(t, dir); !slices.Equal(files, []string{"init.lua", "lib/a.lua"}) {
			t.Errorf("%q: %q", ref, files)
		}
		if b, _ := os.ReadFile(filepath.Join(dir, "init.lua")); string(b) != map[string]string{first: "one", last: "two"}[want] {
			t.Errorf("%q: %s", ref, b)
		}
	}
	for name, c := range map[string]struct {
		change func(r *Repo)
		want   error
	}{
		"no token":       {func(r *Repo) { r.Token = "" }, ErrSignIn},
		"wrong token":    {func(r *Repo) { r.Token = "MARK-other" }, ErrSignIn},
		"wrong user":     {func(r *Repo) { r.User = "x" }, ErrSignIn},
		"no repository":  {func(r *Repo) { r.URL = srv.URL + "/none.git" }, ErrSignIn},
		"no branch":      {func(r *Repo) { r.Ref = "none" }, ErrRef},
		"no commit":      {func(r *Repo) { r.Ref = strings.Repeat("ab", 20) }, ErrRef},
		"no folder":      {func(r *Repo) { r.Subdir = "tools/none" }, ErrSubdir},
		"a file":         {func(r *Repo) { r.Subdir = "tools/logs/init.lua" }, ErrSubdir},
		"a link":         {func(r *Repo) { r.Subdir = "link" }, ErrSubdir},
		"out of it":      {func(r *Repo) { r.Subdir = "../x" }, ErrSubdir},
		"no init.lua":    {func(r *Repo) { r.Subdir = "tools" }, ErrNoPlugin},
		"links are kept": {func(r *Repo) { r.Subdir = "" }, ErrTree},
	} {
		r := repo
		r.Ref = ""
		c.change(&r)
		dir := t.TempDir()
		_, err := Fetch(context.Background(), r, dir)
		if !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
		if err != nil && strings.Contains(err.Error(), "MARK") {
			t.Errorf("%s: the error has the token: %v", name, err)
		}
		noTokenIn(t, dir)
	}
}

// noTokenIn fails when a file below dir has the token in any form.
func noTokenIn(t *testing.T, dir string) {
	t.Helper()
	for _, f := range fetched(t, dir) {
		b, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range []string{"MARK", base64.StdEncoding.EncodeToString([]byte("oauth2:" + testToken))} {
			if strings.Contains(string(b), x) {
				t.Errorf("%s has the token", f)
			}
		}
	}
}

func TestFetchFromALinkedFolder(t *testing.T) {
	root := t.TempDir()
	srv := private(t, root)
	commit(t, root, map[string]string{"real/a/init.lua": "x", "link": "-> real", "p/init.lua": "x", "p/hosts": "-> /etc/hosts", "p/x/y": "-> ../../real"})
	for sub, want := range map[string]error{"link/a": ErrSubdir, "link": ErrSubdir, "p": ErrTree, "real/a": nil} {
		if _, err := Fetch(context.Background(), Repo{URL: srv.URL + "/tools.git", Subdir: sub, User: "oauth2", Token: testToken}, t.TempDir()); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", sub, err, want)
		}
	}
}

// The token goes to the host it is for, and no further.
func TestFetchKeepsTheTokenFromOtherHosts(t *testing.T) {
	gitEnv(t)
	var asked atomic.Int32
	other := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked.Add(1) }))
	defer other.Close()
	var mu sync.Mutex
	sent := map[string]bool{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		sent[r.Header.Get("Authorization")] = true
		mu.Unlock()
		http.Redirect(w, r, other.URL+r.URL.RequestURI(), http.StatusMovedPermanently)
	}))
	defer srv.Close()
	trustServer(t, srv)
	for _, path := range []string{"/x.git", "/x", "/x/"} {
		if _, err := Fetch(context.Background(), Repo{URL: srv.URL + path, User: "oauth2", Token: testToken}, t.TempDir()); !errors.Is(err, ErrRedirect) {
			t.Error(err)
		}
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("oauth2:"+testToken))
	if asked.Load() != 0 || len(sent) != 1 || !sent[want] {
		t.Errorf("%d requests at the other host; sent %d kinds", asked.Load(), len(sent))
	}
}

func TestFetchTellsWhatIsWrong(t *testing.T) {
	gitEnv(t)
	page := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<html>\n<title>SECRET-PAGE</title>\n" + strings.Repeat("SECRET line\n", 50)))
	}))
	defer page.Close()
	if _, err := Fetch(context.Background(), Repo{URL: page.URL + "/x"}, t.TempDir()); !errors.Is(err, ErrCertificate) {
		t.Error(err)
	}
	trustServer(t, page)
	if _, err := Fetch(context.Background(), Repo{URL: page.URL + "/x"}, t.TempDir()); !errors.Is(err, ErrNotGit) || strings.Contains(err.Error(), "SECRET") {
		t.Error(err)
	}
	gone := httptest.NewTLSServer(http.NotFoundHandler())
	gone.Close()
	for _, url := range []string{gone.URL + "/x", "https://no-such-host.invalid/certificate"} {
		if _, err := Fetch(context.Background(), Repo{URL: url}, t.TempDir()); !errors.Is(err, ErrUnreachable) {
			t.Errorf("%s: %v", url, err)
		}
	}
}

// SSL_CERT_FILE is what the rest of the hub goes by.
func TestFetchTrustsWhatTheHubTrusts(t *testing.T) {
	root := t.TempDir()
	srv := private(t, root)
	commit(t, root, map[string]string{"init.lua": "x"})
	t.Setenv("SSL_CERT_FILE", os.Getenv("GIT_SSL_CAINFO"))
	t.Setenv("GIT_SSL_CAINFO", "")
	if _, err := Fetch(context.Background(), Repo{URL: srv.URL + "/tools.git", User: "oauth2", Token: testToken}, t.TempDir()); err != nil {
		t.Error(err)
	}
}

// Neither the arguments nor the environment of a git that needs no token have it.
func TestFetchHidesTheToken(t *testing.T) {
	out := t.TempDir()
	fakeGit(t, `echo "$*" >> '`+out+`/args'
case "$1" in
ls-remote) env > '`+out+`/env'; echo "0123456789012345678901234567890123456789	HEAD";;
fetch) printf 'remote: you sent %s\nremote: or %s\nfatal: %s broke\n' "$GIT_CONFIG_VALUE_17" 'MARK-tok%2fen%2B1%3D%25' '`+testToken+`' >&2; exit 1;;
*) env >> '`+out+`/others';;
esac
`)
	_, err := Fetch(context.Background(), Repo{URL: "https://git.test/x", User: "oauth2", Token: testToken}, t.TempDir())
	if err == nil || strings.Contains(err.Error(), "MARK") || strings.Contains(err.Error(), "b2F1dGgyO") || strings.Count(err.Error(), "***") < 3 {
		t.Errorf("%v", err)
	}
	basic := base64.StdEncoding.EncodeToString([]byte("oauth2:" + testToken))
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(out, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if !strings.Contains(read("env"), "=http.https://git.test/.extraHeader\n") || !strings.Contains(read("env"), basic) {
		t.Error("git did not get the token")
	}
	for _, f := range []string{"args", "others"} {
		if s := read(f); strings.Contains(s, "MARK") || strings.Contains(s, basic) {
			t.Errorf("%s have the token", f)
		}
	}
	for _, v := range os.Environ() {
		if strings.Contains(v, basic) || strings.Contains(v, testToken) {
			t.Error("the hub's own environment has it")
		}
	}
}
