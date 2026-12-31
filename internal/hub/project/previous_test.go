package project

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/pluginmgr"
)

func try(context.Context, string) error { return nil }

// put installs one file as an upload.
func (e *env) put(lua string, replace bool) {
	e.t.Helper()
	e.must(e.install(lua, replace))
}

func (e *env) tryPut(lua string) error { return e.install(lua, false) }

func (e *env) install(lua string, replace bool) error {
	_, err := InstallPlugin(context.Background(), e.p, PluginInstall{Name: "demo", Replace: replace, Try: try, Allowed: yes,
		Get: func(_ context.Context, dir string) (pluginmgr.LockEntry, error) {
			return pluginmgr.LockEntry{SHA256: "sum-" + lua, From: "upload"}, os.WriteFile(filepath.Join(dir, "init.lua"), []byte(lua), 0o600)
		}})
	return err
}

func (e *env) files() PluginFiles {
	e.t.Helper()
	f, err := FilesOfPlugin(e.p, "demo")
	e.must(err)
	return f
}

func TestRestorePlugin(t *testing.T) {
	e := newEnv(t)
	live := filepath.Join(e.p.Plugins(), "demo", "init.lua")
	restore := func(id string) error {
		_, err := RestorePlugin(context.Background(), e.p, PluginRestore{Name: "demo", ID: id, Try: try, Allowed: yes})
		return err
	}
	if f := e.files(); f.Any || f.ByHand || f.Previous != nil {
		t.Fatalf("%+v", f)
	}
	if err := restore(""); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	e.write(live, "mine")
	if f := e.files(); !f.Any || !f.ByHand {
		t.Fatalf("%+v", f)
	}
	e.put("one", true)
	f := e.files()
	if f.ByHand || f.Entry.SHA256 != "sum-one" || f.Previous == nil || f.Previous.Entry != (pluginmgr.LockEntry{}) {
		t.Fatalf("%+v", f)
	}

	// Back to the files that were copied by hand, and forth again.
	e.must(restore(f.Previous.ID))
	eq(t, e.read(live), "mine")
	g := e.files()
	if !g.ByHand || g.Previous == nil || g.Previous.Entry.SHA256 != "sum-one" || g.Previous.ID == f.Previous.ID {
		t.Fatalf("%+v", g)
	}
	if err := restore(f.Previous.ID); !errors.Is(err, ErrConflict) {
		t.Errorf("a second click: %v", err)
	}
	eq(t, e.read(live), "mine")
	e.must(restore(g.Previous.ID))
	eq(t, e.read(live), "one")
	if f := e.files(); f.ByHand || f.Entry.From != "upload" {
		t.Errorf("%+v", f)
	}

	// The same files again are no new version.
	e.put("two", false)
	e.put("two", false)
	f = e.files()
	eq(t, f.Previous.Entry.SHA256, "sum-one")

	failed := errors.New("failed")
	for name, in := range map[string]PluginRestore{
		"trial":       {Try: func(context.Context, string) error { return failed }, Allowed: yes},
		"not allowed": {Try: try, Allowed: func() error { return failed }},
	} {
		in.Name, in.ID = "demo", f.Previous.ID
		if _, err := RestorePlugin(context.Background(), e.p, in); !errors.Is(err, failed) || e.read(live) != "two" || len(e.hidden()) != 0 {
			t.Errorf("%s: %v %q %q", name, err, e.read(live), e.hidden())
		}
	}
	if g := e.files(); g.Previous == nil || g.Previous.ID != f.Previous.ID {
		t.Errorf("%+v", g)
	}
	entries, _ := os.ReadDir(filepath.Join(e.p.Root, previousDir))
	if len(entries) != 1 {
		t.Errorf("left %v", entries)
	}
}

// What cannot be kept is not replaced: everything stays as it was.
func TestInstallKeepsWhatItCannotMove(t *testing.T) {
	setup := func(t *testing.T) (e *env, live string) {
		e = newEnv(t)
		e.put("one", false)
		return e, filepath.Join(e.p.Plugins(), "demo")
	}
	unchanged := func(e *env, live string, err error) {
		t.Helper()
		if !errors.Is(err, ErrStorage) || Detail(err) == nil {
			t.Errorf("error %v", err)
		}
		if f := e.files(); e.read(filepath.Join(live, "init.lua")) != "one" || f.Entry.SHA256 != "sum-one" || len(e.hidden()) != 0 {
			t.Errorf("%q %+v, left %q", e.read(filepath.Join(live, "init.lua")), f, e.hidden())
		}
	}
	t.Run("a file is in the way", func(t *testing.T) {
		e, live := setup(t)
		e.write(filepath.Join(e.p.Root, previousDir), "")
		unchanged(e, live, e.tryPut("two"))
	})
	t.Run("a folder that cannot be moved", func(t *testing.T) {
		if os.Geteuid() <= 0 {
			t.Skip("root and Windows can")
		}
		e, live := setup(t)
		e.must(os.Chmod(live, 0o555))
		t.Cleanup(func() { _ = os.Chmod(live, 0o755) })
		unchanged(e, live, e.tryPut("two"))
		e.must(os.Chmod(live, 0o755))
		e.put("two", false)
	})
	t.Run("an older version that cannot be deleted", func(t *testing.T) {
		if os.Geteuid() <= 0 {
			t.Skip("root and Windows can")
		}
		e, _ := setup(t)
		e.put("two", false)
		stuck := filepath.Join(e.p.Root, previousDir, "demo", previousFiles, "stuck")
		e.write(filepath.Join(stuck, "x"), "")
		e.must(os.Chmod(stuck, 0o555))
		t.Cleanup(func() {
			_ = filepath.WalkDir(e.p.Root, func(p string, d fs.DirEntry, _ error) error { _ = os.Chmod(p, 0o700); return nil })
		})
		e.put("three", false)
		if f := e.files(); f.Entry.SHA256 != "sum-three" || f.Previous == nil || f.Previous.Entry.SHA256 != "sum-two" {
			t.Errorf("%+v", f)
		}
	})
}

// A crash after the new files got into place, but before anything recorded it.
func TestCrashAfterTheExchange(t *testing.T) {
	for _, kept := range []bool{false, true} {
		e := newEnv(t)
		e.put("one", false)
		live, old := filepath.Join(e.p.Plugins(), "demo"), filepath.Join(e.p.Plugins(), ".old-demo.X")
		e.must(os.Rename(live, old))
		if !kept {
			e.must(os.RemoveAll(old))
		}
		e.write(filepath.Join(live, "init.lua"), "two")
		e.write(filepath.Join(live, pluginEntryFile), `{"sha256":"sum-two","from":"folder"}`)
		restorePlugins(e.p, nil)
		f := e.files()
		if f.Entry.SHA256 != "sum-two" || f.Entry.From != "folder" || len(e.hidden()) != 0 {
			t.Errorf("%+v, left %q", f, e.hidden())
		}
		if _, err := os.Lstat(filepath.Join(live, pluginEntryFile)); err == nil {
			t.Error("the note is still there")
		}
		if kept != (f.Previous != nil) || kept && f.Previous.Entry.SHA256 != "sum-one" {
			t.Errorf("%+v", f.Previous)
		}
	}
}

func TestPreviousFollowsNoLink(t *testing.T) {
	e := newEnv(t)
	e.put("one", false)
	e.link(e.secret, filepath.Join(e.p.Root, previousDir))
	if err := e.tryPut("two"); !errors.Is(err, ErrStorage) || e.read(filepath.Join(e.p.Plugins(), "demo", "init.lua")) != "one" {
		t.Error(err)
	}
	if f := e.files(); f.Previous != nil {
		t.Errorf("%+v", f)
	}
	entries, _ := os.ReadDir(e.secret)
	if len(entries) != 1 || len(e.hidden()) != 0 {
		t.Errorf("%v %q", entries, e.hidden())
	}
}

func TestTryPlugin(t *testing.T) {
	h := newHub(t)
	h.add(acme)
	h.config(acme, `{"plugins":[{"name":"demo","path":"/srv/x.zip","opts":{"id":"demo"}},{"name":"other"},{"name":"off","enabled":false}]}`)
	lua := func(id string) string {
		return `return { api_version = 1, setup = function(o) mcp.source.register{ id = ` + id + `, label = "L", children = function() return {} end, read = function() return { lines = {} } end } end }`
	}
	h.write(filepath.Join(h.root(acme), "plugins", "demo", "init.lua"), lua("o.id"))
	h.write(filepath.Join(h.root(acme), "plugins", "other", "init.lua"), lua(`"orders"`))
	h.must(h.m.Refresh(acme))
	srv, _ := h.m.Server(acme)

	run := func(name, code string) error {
		dir := t.TempDir()
		h.write(filepath.Join(dir, "init.lua"), code)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, err := h.m.TryPlugin(ctx, acme, name, dir)
		return err
	}
	h.must(run("demo", lua("o.id")))
	h.must(run("off", lua(`"x"`)))
	for code, want := range map[string]string{
		lua(`"orders"`):                "már egy másik plugin használja: other",
		`error("SECRET /srv/x")`:       "hibával leállt",
		`return { api_version = 7 }`:   "api_version",
		`while true do end`:            "időkorlátot",
		`return { api_version = 1, x `: "hibával leállt",
	} {
		if err := run("demo", code); !errors.Is(err, ErrPluginTrial) || !strings.Contains(lang.Pick(lang.Hungarian, err.Error()), want) || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: %v", code, err)
		}
	}
	if err := run("gone", lua(`"x"`)); !errors.Is(err, ErrConflict) {
		t.Error(err)
	}
	if now, _ := h.m.Server(acme); now != srv {
		t.Error("the server was replaced")
	}
	if r, _ := h.m.Plugins(acme); len(r.Roots) != 2 {
		t.Errorf("%+v", r)
	}
}

func TestPathHasNoEffectInTheHub(t *testing.T) {
	e := newEnv(t)
	cfg := obj{"plugins": []any{obj{"name": "demo", "path": "~/x.zip", "git": "https://git.example/x"}}}
	c, issues := e.load(cfg)
	e.config(cfg)
	if len(issues) != 0 || len(c.Plugins) != 1 || c.Plugins[0].Path != "" {
		t.Errorf("%+v %v", c.Plugins, issues)
	}
	_, files := e.export(true)
	holds(t, files["mcplogview.json"], "git.example", "!path", "!x.zip")
	holds(t, files["OLVASSEL.md"], "demo: path", "!x.zip")
}

// restarted repairs what a crash left and returns what was logged.
func (e *env) restarted() string {
	var log memLog
	restorePlugins(e.p, log.Error)
	return log.text()
}

// A crash while the old files were on their way to plugin-previous.
func TestCrashWhileKeeping(t *testing.T) {
	for name, crash := range map[string]func(e *env, prev string){
		"the files are in the stage": func(e *env, prev string) {
			e.must(os.Rename(filepath.Join(prev, "demo"), filepath.Join(prev, ".new-X")))
			e.write(filepath.Join(prev, "demo", previousFiles, "init.lua"), "zero")
			e.write(filepath.Join(prev, "demo", previousEntry), `{"id":"Z","entry":{"sha256":"sum-zero"},"name":"demo"}`)
		},
		"the earlier one is out of the way": func(e *env, prev string) {
			e.must(os.Rename(filepath.Join(prev, "demo"), filepath.Join(prev, ".new-X")))
			e.write(filepath.Join(prev, ".was-demo.X", previousFiles, "init.lua"), "zero")
			e.write(filepath.Join(prev, ".was-demo.X", previousEntry), `{"id":"Z","entry":{"sha256":"sum-zero"},"name":"demo"}`)
		},
		"only the earlier one is left": func(e *env, prev string) {
			e.must(os.Rename(filepath.Join(prev, "demo"), filepath.Join(prev, ".was-demo.X")))
			e.must(os.Mkdir(filepath.Join(prev, ".new-X"), 0o700))
		},
		"the earlier one is not deleted": func(e *env, prev string) {
			e.write(filepath.Join(prev, ".was-demo.X", previousFiles, "init.lua"), "zero")
			e.write(filepath.Join(prev, ".gone-X", "x"), "")
		},
	} {
		e := newEnv(t)
		e.put("one", false)
		e.put("two", false)
		prev := filepath.Join(e.p.Root, previousDir)
		crash(e, prev)
		if log := e.restarted(); log != "" {
			t.Errorf("%s: logged %s", name, log)
		}
		f := e.files()
		if f.Entry.SHA256 != "sum-two" || f.Previous == nil || f.Previous.Entry.SHA256 != "sum-one" || e.read(filepath.Join(prev, "demo", previousFiles, "init.lua")) != "one" {
			t.Errorf("%s: %+v", name, f)
		}
		if left, _ := os.ReadDir(prev); len(left) != 1 {
			t.Errorf("%s: left %v", name, left)
		}
		e.put("three", false)
	}
}

// A crash in a restore, right after the previous files were taken from their place
// and once the running ones were moved, too.
func TestCrashInARestore(t *testing.T) {
	for _, exchanging := range []bool{false, true} {
		e := newEnv(t)
		e.put("one", false)
		e.put("two", false)
		files := filepath.Join(e.p.Plugins(), ".sync-X", previousFiles)
		e.must(os.Mkdir(filepath.Dir(files), 0o700))
		e.must(os.Rename(filepath.Join(e.p.Root, previousDir, "demo", previousFiles), files))
		if exchanging {
			e.write(filepath.Join(files, pluginEntryFile), `{"sha256":"sum-one"}`)
			e.must(os.Rename(filepath.Join(e.p.Plugins(), "demo"), filepath.Join(e.p.Plugins(), ".old-demo.X")))
		}
		if log := e.restarted(); log != "" {
			t.Error(log)
		}
		f := e.files()
		if !f.Any || f.Entry.SHA256 != "sum-two" || f.Previous == nil || f.Previous.Entry.SHA256 != "sum-one" || len(e.hidden()) != 0 {
			t.Errorf("%+v, left %q", f, e.hidden())
		}
		if _, err := RestorePlugin(context.Background(), e.p, PluginRestore{Name: "demo", ID: f.Previous.ID, Try: try, Allowed: yes}); err != nil {
			t.Error(err)
		}
		eq(t, e.read(filepath.Join(e.p.Plugins(), "demo", "init.lua")), "one")
	}
}

// Old files that cannot be kept now wait for the next repair.
func TestRepairDiscardsNothingItCannotKeep(t *testing.T) {
	e := newEnv(t)
	e.put("one", false)
	live, old := filepath.Join(e.p.Plugins(), "demo"), filepath.Join(e.p.Plugins(), ".old-demo.X")
	e.must(os.Rename(live, old))
	e.write(filepath.Join(live, "init.lua"), "two")
	e.write(filepath.Join(live, pluginEntryFile), `{"sha256":"sum-two","from":"folder"}`)
	blocked := filepath.Join(e.p.Root, previousDir)
	e.write(blocked, "")
	for range 2 {
		if log := e.restarted(); !strings.Contains(log, "plugins/.old-demo.X") {
			t.Errorf("logged %q", log)
		}
		if f := e.files(); e.read(filepath.Join(old, "init.lua")) != "one" || f.Entry.SHA256 != "sum-two" {
			t.Fatalf("%+v", f)
		}
	}
	e.must(os.Remove(blocked))
	if log := e.restarted(); log != "" {
		t.Error(log)
	}
	if f := e.files(); f.Previous == nil || f.Previous.Entry.SHA256 != "sum-one" || len(e.hidden()) != 0 {
		t.Errorf("%+v %q", f, e.hidden())
	}
}

// Two folders are left when an exchange is interrupted while older files wait.
// The newest is the version that ran, whatever the names are.
func TestCrashWhileOldFilesWait(t *testing.T) {
	for _, names := range [][2]string{{"A", "B"}, {"B", "A"}} {
		e := newEnv(t)
		e.put("one", false)
		live := filepath.Join(e.p.Plugins(), "demo")
		waits, ran := filepath.Join(e.p.Plugins(), ".old-demo."+names[0]), filepath.Join(e.p.Plugins(), ".old-demo."+names[1])
		e.must(os.Rename(live, waits))
		e.write(filepath.Join(ran, "init.lua"), "two")
		e.write(filepath.Join(ran, pluginEntryFile), `{"sha256":"sum-two","from":"folder"}`)
		e.restarted()
		if got := e.read(filepath.Join(live, "init.lua")); got != "two" || e.read(filepath.Join(waits, "init.lua")) != "one" {
			t.Fatalf("%v: %q runs", names, got)
		}
		e.restarted()
		if f := e.files(); f.Entry.SHA256 != "sum-two" || f.Previous == nil || f.Previous.Entry.SHA256 != "sum-one" || len(e.hidden()) != 0 {
			t.Errorf("%v: %+v %q", names, f, e.hidden())
		}
	}
}

// No exchange begins while older files of the plugin wait.
func TestInstallWhileOldFilesWait(t *testing.T) {
	e := newEnv(t)
	e.put("one", false)
	live, old := filepath.Join(e.p.Plugins(), "demo"), filepath.Join(e.p.Plugins(), ".old-demo.X")
	e.must(os.Rename(live, old))
	e.write(filepath.Join(live, "init.lua"), "two")
	e.write(filepath.Join(live, pluginEntryFile), `{"sha256":"sum-two","from":"folder"}`)
	blocked := filepath.Join(e.p.Root, previousDir)
	e.write(blocked, "")
	got := false
	_, err := InstallPlugin(context.Background(), e.p, PluginInstall{Name: "demo", Replace: true, Try: try, Allowed: yes,
		Get: func(context.Context, string) (pluginmgr.LockEntry, error) {
			got = true
			return pluginmgr.LockEntry{}, nil
		}})
	if !errors.Is(err, ErrStorage) || got || e.read(filepath.Join(old, "init.lua")) != "one" {
		t.Errorf("%v, asked for files: %t", err, got)
	}
	e.must(os.Remove(blocked))
	e.put("three", false)
	if f := e.files(); f.Entry.SHA256 != "sum-three" || f.Previous == nil || f.Previous.Entry.SHA256 != "sum-two" || len(e.hidden()) != 0 {
		t.Errorf("%+v %q", f, e.hidden())
	}
}

// When the way back is blocked, the stage has the only copy of the old files.
func TestTheOnlyCopyIsNotRemoved(t *testing.T) {
	e := newEnv(t)
	e.put("one", false)
	real, unlock, err := e.p.lock()
	e.must(err)
	var log memLog
	k, err := real.previousPlace("demo", pluginmgr.LockEntry{SHA256: "sum-one"}, log.Error)
	e.must(err)
	undo, err := k.take("demo")
	e.must(err)
	e.write(filepath.Join(e.p.Plugins(), "demo", "init.lua"), "in the way")
	undo()
	k.close()
	unlock()
	if !strings.Contains(log.text(), previousDir+"/"+previousStage) {
		t.Errorf("logged %q", log.text())
	}
	if log := e.restarted(); log != "" {
		t.Error(log)
	}
	if f := e.files(); f.Previous == nil || f.Previous.Entry.SHA256 != "sum-one" {
		t.Errorf("%+v", f)
	}
}
