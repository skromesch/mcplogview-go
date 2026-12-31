package project

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGitToken(t *testing.T) {
	e := newEnv(t)
	const token, home = "MARK-0123456789", "https://git.example/acme/tools.git"
	file := filepath.Join(e.p.Secrets(), ".git-demo")
	if i, err := GitTokenOf(e.p, "demo", home); err != nil || !i.Since.IsZero() {
		t.Errorf("%+v %v", i, err)
	}
	if err := DeleteGitToken(e.p, "demo"); !errors.Is(err, ErrNoToken) {
		t.Error(err)
	}
	e.must(SetGitToken(e.p, "demo", home, "", " "+token+"\n"))
	if st, err := os.Stat(file); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("%v %v", st, err)
	}
	for address, fits := range map[string]bool{
		home: true, "https://GIT.example:443/other.git": true,
		"https://git.example:8443/acme/tools.git": false, "https://git.example.evil.test/acme/tools.git": false, "https://evil.test/acme/tools.git": false,
		"http://git.example/acme/tools.git": false, "": false,
	} {
		i, err := GitTokenOf(e.p, "demo", address)
		if err != nil || i.Fits != fits || i.Host != "git.example" || i.User != GitUser || i.Since.IsZero() {
			t.Errorf("%q: %+v %v", address, i, err)
		}
		user, got, err := GitLogin(e.p, "demo", address)
		if err != nil || (got == token && user == GitUser) != fits || !fits && got+user != "" {
			t.Errorf("%q: signs in: %t, %v", address, got != "", err)
		}
	}
	if _, got, _ := GitLogin(e.p, "other", home); got != "" {
		t.Error("another plugin has it")
	}
	// No block can name it.
	for _, name := range []string{".git-demo", "secrets/.git-demo"} {
		if _, ok := secretName(name); ok || ValidKeyName(name) {
			t.Errorf("%s is a name for a block", name)
		}
	}
	for _, c := range [][3]string{{home, "a b", token}, {home, "a:b", token}, {home, "x", ""}, {home, "x", "MARK two"}, {home, "x", "MARK\nx"}, {"http://git.example/x", "x", token}, {"", "x", token}} {
		if err := SetGitToken(e.p, "demo", c[0], c[1], c[2]); err == nil || strings.Contains(err.Error(), "MARK") {
			t.Errorf("%q: %v", c[:2], err)
		}
	}
	e.must(SetGitToken(e.p, "demo", home, "deploy", "MARK-new"))
	if u, got, _ := GitLogin(e.p, "demo", home); u != "deploy" || got != "MARK-new" {
		t.Error("not replaced")
	}
	e.must(os.WriteFile(file, []byte(`{"token":"MARK"`), 0o600))
	if _, _, err := GitLogin(e.p, "demo", home); err == nil || strings.Contains(err.Error(), "MARK") || strings.Contains(Detail(err).Error(), "MARK") {
		t.Errorf("a damaged file: %v", err)
	}
	e.must(DeleteGitToken(e.p, "demo"))
	if _, err := os.Lstat(file); !os.IsNotExist(err) {
		t.Error(err)
	}
}

// The plugins never get the access tokens, so these take no place of what is
// masked in their logs.
func TestGitTokensLeaveTheAPITokensMasked(t *testing.T) {
	e := newEnv(t)
	e.must(SetToken(e.p, "demo.token", []byte("MARK-api-token")))
	for i := range 4*maxHidden + 1 {
		e.must(SetGitToken(e.p, fmt.Sprintf("p%d", i), "https://git.example/a.git", "", fmt.Sprintf("other-token-%d", i)))
	}
	if got := newHider(e.p).clean("a MARK-api-token"); got != "a ***" {
		t.Error(got)
	}
}

func TestGitTokenIsNotExported(t *testing.T) {
	e := newEnv(t)
	e.config(obj{"plugins": []any{obj{"name": "a", "git": "https://git.example/a.git", "subdir": "tools/logs"}, obj{"name": "b", "git": "https://git.example/b.git"}}})
	e.must(SetGitToken(e.p, "a", "https://git.example/a.git", "MARK-user", "MARK-token"))
	_, files := e.export(true)
	for name, text := range files {
		if strings.Contains(name+text, "MARK") || strings.Contains(name, ".git-") {
			t.Errorf("%s has the token", name)
		}
	}
	holds(t, files["mcplogview.json"], "tools/logs")
	holds(t, files["OLVASSEL.md"], "privát repóból", "\n- a\n", "a plugin oldalán add meg a tokent")
	_, files = e.export(false)
	for _, text := range files {
		holds(t, text, "!MARK", "!privát repó")
	}
}
