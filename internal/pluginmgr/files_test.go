package pluginmgr

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/config"
)

// place is a config folder with one plugin, demo, that has a "path".
type place struct {
	*testing.T
	base string
	m    *Manager
	out  *bytes.Buffer
}

func newFilesPlace(t *testing.T, path string) *place {
	t.Helper()
	base := t.TempDir()
	cfg := config.Defaults()
	cfg.Plugins = []config.PluginRef{{Name: "demo", Path: path}}
	if err := cfg.Finalize(base); err != nil {
		t.Fatal(err)
	}
	out := &bytes.Buffer{}
	return &place{t, base, &Manager{Config: cfg, LockPath: filepath.Join(base, LockFile), Out: out}, out}
}

func (p *place) source(text string) {
	p.Helper()
	writeTree(p.T, filepath.Join(p.base, "src"), map[string]string{"init.lua": text, "lib/a.txt": "a"})
}

// sync returns what it printed.
func (p *place) sync(update bool) (string, error) {
	p.out.Reset()
	err := p.m.Sync(context.Background(), nil, update)
	return p.out.String(), err
}

func (p *place) synced(update bool, want string) {
	p.Helper()
	if out, err := p.sync(update); err != nil || !strings.Contains(out, want) {
		p.Fatalf("%q, %v; want %q", out, err, want)
	}
}

func (p *place) refused(update bool, want string) {
	p.Helper()
	if _, err := p.sync(update); err == nil || !strings.Contains(err.Error(), want) {
		p.Fatalf("%v; want %q", err, want)
	}
}

func (p *place) state(want string) Row {
	p.Helper()
	rows, err := p.m.List()
	if err != nil || len(rows) != 1 || rows[0].State != want {
		p.Fatalf("%+v %v; want %s", rows, err, want)
	}
	return rows[0]
}

func (p *place) live() string {
	b, _ := os.ReadFile(filepath.Join(p.base, "plugins", "demo", "init.lua"))
	return string(b)
}

func (p *place) hasLive(want string) {
	p.Helper()
	if got := p.live(); got != want {
		p.Fatalf("installed: %q, want %q", got, want)
	}
	entries, _ := os.ReadDir(filepath.Join(p.base, "plugins"))
	for _, e := range entries {
		if e.Name() != "demo" {
			p.Fatalf("%s was left in the plugin directory", e.Name())
		}
	}
}

func TestSyncFromAFolder(t *testing.T) {
	p := newFilesPlace(t, "src")
	p.source("one")
	p.state(StateMissing)
	p.synced(false, "review a plugin")
	p.hasLive("one")
	row := p.state(StateOK)
	lock, err := ReadLock(p.m.LockPath)
	if err != nil || lock["demo"] != (LockEntry{Path: "src", SHA256: row.Installed}) {
		t.Fatalf("%+v %v", lock, err)
	}
	if raw, _ := os.ReadFile(p.m.LockPath); strings.Contains(string(raw), "commit") || strings.Contains(string(raw), "git") {
		t.Fatalf("%s", raw)
	}
	p.synced(false, "demo  unchanged  "+row.Installed[:7])

	// Newer files stay out until they are asked for.
	p.source("two")
	p.synced(false, "--update")
	p.hasLive("one")
	p.synced(true, "demo  updated")
	p.hasLive("two")
	p.state(StateOK)

	// Without the locked files there is nothing that may be installed.
	p.source("three")
	if err := os.RemoveAll(filepath.Join(p.base, "plugins", "demo")); err != nil {
		t.Fatal(err)
	}
	p.refused(false, "--update")
	p.state(StateMissing)
	p.source("two")
	p.synced(false, "demo  installed")
	p.hasLive("two")

	// A lock that came with the config from somebody else.
	p.source("three")
	src, _ := p.m.openPath(p.m.Config.Plugins[0])
	three, _ := src.Digest(context.Background())
	src.Close()
	if err := WriteLock(p.m.LockPath, Lock{"demo": {Path: "src", SHA256: three}}); err != nil {
		t.Fatal(err)
	}
	p.state(StateMismatch)
	p.synced(false, "demo  updated")
	p.hasLive("three")

	// The source may be away as long as nothing is wanted from it.
	if err := os.RemoveAll(filepath.Join(p.base, "src")); err != nil {
		t.Fatal(err)
	}
	p.synced(false, "cannot be read")
	p.refused(true, "no such file")
	p.hasLive("three")

	if err := p.m.Remove("demo"); err != nil {
		t.Fatal(err)
	}
	p.state(StateMissing)
}

func TestSyncFromAZip(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	home, _ := os.UserHomeDir()
	p := newFilesPlace(t, "~/shop.zip")
	zipFile := filepath.Join(home, "shop.zip")
	write := func(items ...packed) {
		if err := os.WriteFile(zipFile, makeZip(t, items...), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(packed{name: "shop-1/init.lua", data: "one"})
	p.synced(false, "demo  installed")
	p.hasLive("one")
	p.state(StateOK)

	// A failure leaves the old files.
	write(packed{name: "shop-2/init.lua", data: "two"}, packed{name: "../evil"})
	p.refused(true, "not allowed")
	p.hasLive("one")
	if err := os.WriteFile(filepath.Join(home, "shop.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	p.m.Config.Plugins[0].Path = "~/shop.txt"
	p.refused(true, "neither a folder nor a .zip")
	p.state(StateOK)
}

func TestSyncFilesKeepsWhatIsNotItsOwn(t *testing.T) {
	p := newFilesPlace(t, "src")
	p.source("one")
	mine := filepath.Join(p.base, "plugins", "demo")
	writeTree(t, mine, map[string]string{"init.lua": "mine"})
	p.state(StateForeign)
	p.refused(false, "move it away")
	p.refused(true, "move it away")
	p.hasLive("mine")
	// Also with a lock file from somebody who has installed it.
	if err := WriteLock(p.m.LockPath, Lock{"demo": {Path: "src", SHA256: "x"}}); err != nil {
		t.Fatal(err)
	}
	p.refused(true, "move it away")
	if err := p.m.Remove("demo"); err == nil {
		t.Fatal("removed a folder that sync did not make")
	}
	p.hasLive("mine")

	if err := os.RemoveAll(mine); err != nil {
		t.Fatal(err)
	}
	p.synced(true, "installed")
	writeTree(t, mine, map[string]string{".DS_Store": "x"})
	p.state(StateOK)
	writeTree(t, mine, map[string]string{"init.lua": "changed"})
	p.state(StateDirty)
	p.source("two")
	p.refused(true, "were changed")
	p.hasLive("changed")

	// The same files one folder deeper are no plugin any more.
	writeTree(t, filepath.Join(mine, "inner"), map[string]string{"init.lua": "one", "lib/a.txt": "a"})
	if err := os.RemoveAll(filepath.Join(mine, "lib")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(mine, "init.lua")); err != nil {
		t.Fatal(err)
	}
	p.state(StateDirty)

	p.out.Reset()
	if err := p.m.Remove("demo"); err != nil || !strings.Contains(p.out.String(), "had been changed") {
		t.Errorf("%v %q", err, p.out)
	}
}

func TestNoNoteForUnchangedFiles(t *testing.T) {
	p := newFilesPlace(t, "src")
	p.source("one")
	p.synced(false, "installed")
	p.out.Reset()
	if err := p.m.Remove("demo"); err != nil || strings.Contains(p.out.String(), "had been changed") {
		t.Errorf("%v %q", err, p.out)
	}
}

func TestSyncRefusesItsOwnFolderAsPath(t *testing.T) {
	for _, path := range []string{"plugins/demo", "plugins", ".", "plugins/demo/inner"} {
		p := newFilesPlace(t, path)
		writeTree(t, filepath.Join(p.base, "plugins", "demo", "inner"), map[string]string{"init.lua": "x"})
		writeTree(t, filepath.Join(p.base, "plugins", "demo"), map[string]string{"init.lua": "x"})
		p.refused(true, "")
		if _, err := p.m.openPath(p.m.Config.Plugins[0]); err == nil || !strings.Contains(err.Error(), "needs no") {
			t.Errorf("%s: %v", path, err)
		}
	}
}

// A sync that was killed between the two renames.
func TestSyncFilesRestoresTheOldVersion(t *testing.T) {
	p := newFilesPlace(t, "src")
	p.source("one")
	p.synced(false, "installed")
	dir := filepath.Join(p.base, "plugins")
	if err := os.Rename(filepath.Join(dir, "demo"), filepath.Join(dir, ".old-demo.ABC")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(p.base, "src")); err != nil {
		t.Fatal(err)
	}
	p.synced(false, "unchanged")
	p.hasLive("one")
}
