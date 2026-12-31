package pluginmgr

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSyncSubdir(t *testing.T) {
	u := newUpstream(t)
	u.write("tools/logs/init.lua", "return 'one'\n")
	u.write("tools/logs/lib/a.lua", "return 1\n")
	u.write("other/x.txt", "x")
	first := u.add()
	m, out := setup(t, u, "")
	p := &m.Config.Plugins[0]
	dest := filepath.Join(m.Dir(), "demo")
	sync := func(update bool, want string) {
		t.Helper()
		out.Reset()
		if err := m.Sync(context.Background(), nil, update); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "demo  "+want) {
			t.Errorf("%q, want %q", out, want)
		}
		if row := m.row(t); row.State != StateOK {
			t.Errorf("%+v", row)
		}
		entries, _ := os.ReadDir(m.Dir())
		if len(entries) != 1 {
			t.Errorf("left behind: %v", entries)
		}
	}
	files := func(want ...string) {
		t.Helper()
		got := slices.DeleteFunc(fetched(t, dest), func(f string) bool { return f == MarkerFile || strings.HasPrefix(f, ".git/") })
		if !slices.Equal(got, want) {
			t.Errorf("%q", got)
		}
	}
	fails := func(want string) {
		t.Helper()
		err := m.Sync(context.Background(), nil, false)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v, want %q", err, want)
		}
	}
	// From a whole clone to a folder of it, and back.
	sync(false, "cloned")
	p.Subdir = "tools/logs"
	if row := m.row(t); row.State != StateMismatch {
		t.Errorf("%+v", row)
	}
	sync(false, "updated  "+first[:7])
	files("init.lua", "lib/a.lua")
	if lock, _ := ReadLock(m.LockPath); lock["demo"] != (LockEntry{Git: u.bare, Subdir: "tools/logs", Commit: first}) {
		t.Errorf("%+v", lock)
	}
	u.write("tools/logs/init.lua", "return 'two'\n")
	second := u.add()
	sync(false, "unchanged  "+first[:7])
	sync(true, "updated  "+second[:7])
	p.Subdir = ""
	if row := m.row(t); row.State != StateMismatch {
		t.Errorf("%+v", row)
	}
	sync(false, "cloned  "+second[:7])
	files("init.lua", "other/x.txt", "tools/logs/init.lua", "tools/logs/lib/a.lua")
	p.Subdir = "tools/logs"
	sync(false, "updated  "+second[:7])

	p.Subdir = "tools/none"
	fails(`no folder "tools/none"`)
	p.Subdir = "tools"
	fails(`the folder "tools" of the repository has no init.lua`)
	p.Subdir = "tools/logs"
	files("init.lua", "lib/a.lua")

	// A clone that fails brings the old files back.
	git := p.Git
	p.Subdir = ""
	if err := os.Rename(u.bare, u.bare+".gone"); err != nil {
		t.Fatal(err)
	}
	fails("git clone")
	files("init.lua", "lib/a.lua")
	if err := os.Rename(u.bare+".gone", git); err != nil {
		t.Fatal(err)
	}
	p.Subdir = "tools/logs"

	if err := os.WriteFile(filepath.Join(dest, "init.lua"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if row := m.row(t); row.State != StateDirty {
		t.Errorf("%+v", row)
	}
	fails("were changed")
	if err := m.Remove("demo"); err != nil {
		t.Fatal(err)
	}
	if exists(dest) {
		t.Error("it is still there")
	}
	sync(false, "cloned  "+second[:7])
}

func (m *Manager) row(t *testing.T) Row {
	t.Helper()
	rows, err := m.List()
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	return rows[0]
}

func TestSyncSubdirThroughALink(t *testing.T) {
	u := newUpstream(t)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "init.lua"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	u.write("p/init.lua", "x")
	for name, to := range map[string]string{"out": outside, "p/hosts": filepath.Join(outside, "init.lua")} {
		if err := os.Symlink(to, filepath.Join(u.work, name)); err != nil {
			t.Skip(err)
		}
	}
	u.add()
	m, _ := setup(t, u, "")
	for sub, want := range map[string]string{"out": "no folder", "p": "link"} {
		m.Config.Plugins[0].Subdir = sub
		if err := m.Sync(context.Background(), nil, false); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", sub, err)
		}
		if exists(filepath.Join(m.Dir(), "demo")) {
			t.Errorf("%s was installed", sub)
		}
	}
}
