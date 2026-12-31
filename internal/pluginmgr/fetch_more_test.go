package pluginmgr

import (
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/gittest"
)

// The address of the page of a repository, as it is in the browser.
func TestFetchFromTheAddressOfThePage(t *testing.T) {
	gitEnv(t)
	root := t.TempDir()
	h, err := gittest.Handler(root, "oauth2", testToken)
	if err != nil {
		t.Skip(err)
	}
	want := commit(t, root, map[string]string{"init.lua": "x"})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rest, ok := strings.CutPrefix(r.URL.Path, "/tools.git/"); ok && !strings.HasPrefix(rest, "/") {
			h.ServeHTTP(w, r)
			return
		}
		http.Redirect(w, r, "/tools.git/info/refs?"+r.URL.RawQuery, http.StatusMovedPermanently)
	}))
	defer srv.Close()
	trustServer(t, srv)
	for _, path := range []string{"/tools", "/tools/", "/tools//", "/tools.git", "/tools.git/"} {
		for _, ref := range []string{"", "main", want} {
			got, err := Fetch(context.Background(), Repo{URL: srv.URL + path, Ref: ref, User: "oauth2", Token: testToken}, t.TempDir())
			if err != nil || got != want {
				t.Errorf("%s %q: %q %v", path, ref, got, err)
			}
		}
	}
	if _, err := Fetch(context.Background(), Repo{URL: srv.URL + "/tools"}, t.TempDir()); !errors.Is(err, ErrSignIn) {
		t.Errorf("without a token: %v", err)
	}
}

// One small answer must not fill the memory of the server.
func TestFetchLimitsTheMemoryOfGit(t *testing.T) {
	root := t.TempDir()
	srv := private(t, root)
	commit(t, root, map[string]string{"init.lua": "x"})
	old := allocLimit
	allocLimit = "2m"
	defer func() { allocLimit = old }()
	repo := Repo{URL: srv.URL + "/tools.git", User: "oauth2", Token: testToken}
	if _, err := Fetch(context.Background(), repo, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	// A pack with an object that git has to hold as a whole.
	big := strings.Repeat("a", 4<<20)
	message := filepath.Join(t.TempDir(), "message")
	if err := os.WriteFile(message, []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := gittest.Git(filepath.Join(root, "tools.git"), "tag", "-a", "-F", message, "big", "main"); err != nil {
		t.Fatal(err)
	}
	repo.Ref = "big"
	if _, err := Fetch(context.Background(), repo, t.TempDir()); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a pack: %v", err)
	}
	refs := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		w.Header().Set("Content-Encoding", "gzip")
		z := gzip.NewWriter(w)
		_, _ = z.Write([]byte("001e# service=git-upload-pack\n0000"))
		_, _ = z.Write([]byte(strings.Repeat("0", 8<<20)))
		_ = z.Close()
	}))
	defer refs.Close()
	trustServer(t, refs)
	if _, err := Fetch(context.Background(), Repo{URL: refs.URL + "/x.git"}, t.TempDir()); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a list of refs: %v", err)
	}
}

func TestHideWithoutPadding(t *testing.T) {
	r := Repo{User: "oauth2", Token: "MARK-1"}
	for _, s := range []string{"oauth2:MARK-1", "MARK-1"} {
		for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
			if got := r.hide("a " + enc.EncodeToString([]byte(s)) + " b"); got != "a *** b" {
				t.Errorf("%q", got)
			}
		}
	}
}

// An address without a path has nothing that .git could be added to but its host.
func TestFetchTriesNoOtherHost(t *testing.T) {
	gitEnv(t)
	var asked atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		http.Redirect(w, r, "/x.git/info/refs", http.StatusMovedPermanently)
	}))
	defer srv.Close()
	trustServer(t, srv)
	id := strings.Repeat("ab", 20)
	for _, path := range []string{"", "/", "//"} {
		for _, ref := range []string{"", id} {
			asked.Store(0)
			_, err := Fetch(context.Background(), Repo{URL: srv.URL + path, Ref: ref, User: "oauth2", Token: testToken}, t.TempDir())
			if !errors.Is(err, ErrRedirect) || asked.Load() != 1 {
				t.Errorf("%q %q: %d requests, %v", path, ref, asked.Load(), err)
			}
		}
	}

	// What git is told to ask, and where it may send the token.
	out := filepath.Join(t.TempDir(), "asked")
	fakeGit(t, `case "$1" in ls-remote|fetch) echo "$*" >> '`+out+`'; env | grep extraHeader >> '`+out+`'; echo "fatal: The requested URL returned error: 301" >&2; exit 1;; esac
`)
	for _, address := range []string{"https://git.test", "https://git.test/", "https://git.test//", "https://git.test:8443/", "https://git.test/?x", "https://git.test/#x"} {
		for _, ref := range []string{"", id} {
			_ = os.Remove(out)
			_, err := Fetch(context.Background(), Repo{URL: address, Ref: ref, User: "oauth2", Token: testToken}, t.TempDir())
			b, _ := os.ReadFile(out)
			lines := strings.Split(strings.TrimSpace(string(b)), "\n")
			origin := strings.TrimRight(strings.TrimRight(address, "?#x"), "/")
			if !errors.Is(err, ErrRedirect) || len(lines) != 2 || !strings.Contains(lines[0], " -- "+address+" ") || !strings.HasSuffix(lines[1], "=http."+origin+"/.extraHeader") {
				t.Errorf("%s: %q %v", address, lines, err)
			}
		}
	}
}
