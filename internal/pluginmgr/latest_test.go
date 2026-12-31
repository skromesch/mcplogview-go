package pluginmgr

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/gittest"
)

// Latest names the commit that Fetch would install.
func TestLatest(t *testing.T) {
	root := t.TempDir()
	srv := private(t, root)
	first := commit(t, root, map[string]string{"init.lua": "one"})
	bare := filepath.Join(root, "tools.git")
	for _, args := range [][]string{{"tag", "-a", "-m", "x", "v1"}, {"tag", "-a", "-m", "x", "outer", "v1"}, {"tag", "light"}, {"branch", "both"}, {"tag", "-a", "-m", "x", "both"}} {
		if _, err := gittest.Git(bare, args...); err != nil {
			t.Fatal(err)
		}
	}
	last := commit(t, root, map[string]string{"init.lua": "two"})
	if _, err := gittest.Git(bare, "branch", "-f", "both", "main"); err != nil {
		t.Fatal(err)
	}
	repo := Repo{URL: srv.URL + "/tools.git", User: "oauth2", Token: testToken}
	for ref, want := range map[string]string{"": last, "main": last, "refs/heads/main": last, "v1": first, "refs/tags/v1": first, "outer": first, "light": first, "both": last} {
		repo.Ref = ref
		if got, err := Latest(context.Background(), repo); err != nil || got != want {
			t.Errorf("%q: %q, want %q; %v", ref, got, want, err)
		}
		if got, err := Fetch(context.Background(), repo, t.TempDir()); err != nil || got != want {
			t.Errorf("%q: Fetch has %q, want %q; %v", ref, got, want, err)
		}
	}
	for name, c := range map[string]struct {
		change func(r *Repo)
		want   error
	}{
		"no token":      {func(r *Repo) { r.Token = "" }, ErrSignIn},
		"wrong token":   {func(r *Repo) { r.Token = "MARK-other" }, ErrSignIn},
		"no repository": {func(r *Repo) { r.URL = srv.URL + "/none.git" }, ErrSignIn},
		"no branch":     {func(r *Repo) { r.Ref = "none" }, ErrRef},
		"a pattern":     {func(r *Repo) { r.Ref = "m*" }, ErrRef},
		"a commit":      {func(r *Repo) { r.Ref = first }, ErrRef},
	} {
		r := repo
		r.Ref = ""
		c.change(&r)
		if got, err := Latest(context.Background(), r); !errors.Is(err, c.want) || got != "" || strings.Contains(err.Error(), "MARK") {
			t.Errorf("%s: %q %v, want %v", name, got, err, c.want)
		}
	}
}

// It asks for the refs only, follows no redirect but tries .git, and leaves
// nothing behind.
func TestLatestOnlyListsTheRefs(t *testing.T) {
	gitEnv(t)
	root := t.TempDir()
	h, err := gittest.Handler(root, "oauth2", testToken)
	if err != nil {
		t.Skip(err)
	}
	want := commit(t, root, map[string]string{"init.lua": "x"})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/tools.git/") {
			h.ServeHTTP(w, r)
			return
		}
		http.Redirect(w, r, "/tools.git/info/refs?"+r.URL.RawQuery, http.StatusMovedPermanently)
	}))
	defer srv.Close()
	trustServer(t, srv)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	if got, err := Latest(context.Background(), Repo{URL: srv.URL + "/tools", User: "oauth2", Token: testToken}); err != nil || got != want {
		t.Errorf("%q %v", got, err)
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Errorf("left %v", left)
	}
	out := filepath.Join(t.TempDir(), "args")
	fakeGit(t, `echo "$1" >> '`+out+`'; echo "0123456789012345678901234567890123456789	HEAD"`)
	if _, err := Latest(context.Background(), Repo{URL: "https://git.test/x"}); err != nil {
		t.Error(err)
	}
	if b, _ := os.ReadFile(out); string(b) != "ls-remote\n" {
		t.Errorf("git was run with %q", b)
	}
	fakeGit(t, `echo "not-a-commit	HEAD"`)
	if got, err := Latest(context.Background(), Repo{URL: "https://git.test/x"}); err == nil || got != "" {
		t.Errorf("%q %v", got, err)
	}
}

func TestLatestEndsWithItsContext(t *testing.T) {
	gitEnv(t)
	quiet := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-quiet:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(quiet)
	trustServer(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := Latest(ctx, Repo{URL: srv.URL + "/x.git"}); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
		t.Errorf("%v after %v", err, time.Since(start))
	}
}

func TestIsCommit(t *testing.T) {
	id := strings.Repeat("aB", 20)
	for ref, want := range map[string]bool{"": false, "main": false, id: true, id[:39]: false, id + "a": false, strings.Repeat("ab", 32): true, strings.Repeat("xy", 20): false} {
		if IsCommit(ref) != want {
			t.Errorf("%q", ref)
		}
	}
}
