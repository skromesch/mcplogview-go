package configure

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/config"
)

func put(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o640); err != nil {
		t.Fatal(err)
	}
}

func add(t *testing.T, path string, set func(*File)) error {
	t.Helper()
	f, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if set != nil {
		set(f)
	}
	if err := f.Add(config.Source{ID: "new", Label: "New", Path: "/x"}); err != nil {
		t.Fatal(err)
	}
	return f.Save()
}

func TestSaveKeepsLinks(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "dotfiles", "real.json")
	put(t, real, `{"sources":[]}`)
	link := filepath.Join(base, "conf", "config.json")
	put(t, filepath.Join(base, "conf", "other"), "")
	second := filepath.Join(base, "dotfiles", "second.json")
	if err := os.Symlink("real.json", second); err != nil {
		t.Skip("no symlinks:", err)
	}
	if err := os.Symlink("../dotfiles/second.json", link); err != nil {
		t.Fatal(err)
	}
	check := func(target string) {
		t.Helper()
		for _, l := range []string{link, second} {
			if st, err := os.Lstat(l); err != nil || st.Mode()&os.ModeSymlink == 0 {
				t.Errorf("%s is no link any more", l)
			}
		}
		if b, err := os.ReadFile(target); err != nil || !strings.Contains(string(b), `"new"`) {
			t.Errorf("%s: %s %v", target, b, err)
		}
	}
	if err := add(t, link, nil); err != nil {
		t.Fatal(err)
	}
	check(real)
	if st, _ := os.Stat(real); st.Mode().Perm() != 0o640 && os.PathSeparator == '/' {
		t.Errorf("mode %v", st.Mode())
	}

	// a dangling link: the file appears where it points
	if err := os.Remove(real); err != nil {
		t.Fatal(err)
	}
	if err := add(t, link, nil); err != nil {
		t.Fatal(err)
	}
	check(real)

	// ... or nothing happens when its folder is missing, too
	if err := os.Rename(filepath.Join(base, "dotfiles"), filepath.Join(base, "away")); err != nil {
		t.Fatal(err)
	}
	if err := add(t, link, nil); err == nil {
		t.Error("saved into a missing folder")
	}
	if st, err := os.Lstat(link); err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Error("the link is gone")
	}

	// for the hub: never through a link
	if err := add(t, link, func(f *File) { f.ReplaceLink = true }); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Lstat(link); err != nil || !st.Mode().IsRegular() {
		t.Errorf("still a link: %v %v", st, err)
	}
}

func TestSaveRefusesAChangedFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.json")
	put(t, p, `{"sources":[]}`)
	other := `{"sources":[{"id":"other","label":"O","path":"/o"}]}`
	f, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // its own saves are no change
		if err := f.Save(); err != nil {
			t.Fatal(err)
		}
	}
	put(t, p, other)
	if err := f.Save(); !errors.Is(err, ErrChanged) {
		t.Errorf("changed: %v", err)
	}
	if b, _ := os.ReadFile(p); string(b) != other {
		t.Errorf("overwritten: %s", b)
	}
	// a file that appears meanwhile
	p2 := filepath.Join(t.TempDir(), "c.json")
	if err := add(t, p2, func(*File) { put(t, p2, other) }); !errors.Is(err, ErrChanged) {
		t.Errorf("new file: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(p), ".mcplogview-*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestNullInTheFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.json")
	for _, text := range []string{`null`, `{"transport": null, "sources": []}`, `{"sources": null, "plugins": null}`} {
		put(t, p, text)
		if err := add(t, p, func(f *File) {
			if err := f.UpdateTransport(map[string]any{"mode": "http"}); err != nil {
				t.Fatal(err)
			}
		}); err != nil {
			t.Errorf("%s: %v", text, err)
		}
		if c, err := config.Load(p); err != nil || c.Transport.Mode != "http" {
			t.Errorf("%s: %+v %v", text, c.Transport, err)
		}
	}
}

func TestSSHAliasesFromIncludes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	put(t, filepath.Join(home, ".ssh", "config"), "Include ~/.ssh/config.d/*\nInclude \"~/my hosts/*.conf\" rel.conf\nHost \"quoted\" main\n")
	put(t, filepath.Join(home, ".ssh", "config.d", "a"), "Host tilde *.x\n")
	put(t, filepath.Join(home, "my hosts", "b.conf"), "Host spaces\n")
	put(t, filepath.Join(home, ".ssh", "rel.conf"), "Host relative\n")
	want := []string{"main", "quoted", "relative", "spaces", "tilde"}
	if got := ListSSHAliases(); !reflect.DeepEqual(got, want) {
		t.Errorf("%q", got)
	}
}
