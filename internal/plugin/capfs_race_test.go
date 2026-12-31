//go:build unix

package plugin

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/skromesch/mcplogview-go/internal/config"
)

const fsBody = `
		if a.list then
			local names = {}
			for _, e in ipairs(mcp.fs.list(a.p)) do names[#names+1] = e.name .. ":" .. tostring(e.dir) end
			return { out = table.concat(names, ",") }
		end
		return { out = mcp.fs.read(a.p).data }`

// racyFS is fsTool with a hook that runs once, between resolving a path and
// opening it.
func racyFS(t *testing.T, fs config.PluginFS, swap func()) fakeTool {
	t.Helper()
	dir := t.TempDir()
	writePlugin(t, dir, "p", sshPlugin(fsBody))
	h, s := hostWithSink(t, Options{}, plugins(dir, config.PluginRef{Name: "p", Allow: []string{config.CapFS}, FS: &fs}))
	if st := statusOf(t, h, "p"); !st.OK {
		t.Fatalf("load: %+v", st)
	}
	h.plugins[0].all[0].fs.beforeOpen = func() {
		if swap != nil {
			swap()
			swap = nil
		}
	}
	return s.get(t, "x")
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Whoever can write into a granted folder must not lead the plugin out of it
// by changing the tree after the path was checked.
func TestFSSwapAfterTheCheck(t *testing.T) {
	for _, c := range []struct {
		name, path string
		list       bool
	}{
		{"file below a folder", "/sub/secret", false},
		{"folder", "/sub", true},
		{"folder below a folder", "/sub/deep", true},
	} {
		for _, link := range []string{"absolute", "relative"} {
			t.Run(c.name+", "+link, func(t *testing.T) {
				root, outside := fsFixture(t)
				must(t, os.MkdirAll(filepath.Join(root, "sub", "deep"), 0o755))
				must(t, os.MkdirAll(filepath.Join(outside, "deep", "hidden"), 0o755))
				must(t, os.WriteFile(filepath.Join(root, "sub", "secret"), []byte("mine"), 0o644))
				target := outside
				if link == "relative" {
					target = "../root-evil"
				}
				tl := racyFS(t, config.PluginFS{Roots: []string{root}}, func() {
					must(t, os.Rename(filepath.Join(root, "sub"), filepath.Join(root, "old")))
					must(t, os.Symlink(target, filepath.Join(root, "sub")))
				})
				m, err := callX(t, tl, map[string]any{"p": root + c.path, "list": c.list})
				if err == nil {
					t.Fatalf("read outside the root: %v", m)
				}
				if !strings.Contains(err.Error(), root+c.path) || strings.Contains(err.Error(), outside) || strings.Contains(err.Error(), "escapes") {
					t.Errorf("error %v", err)
				}
			})
		}
	}
}

func TestFSSwapForAFifoDoesNotHang(t *testing.T) {
	for _, list := range []bool{false, true} {
		root, _ := fsFixture(t)
		path := filepath.Join(root, map[bool]string{false: "a.log", true: "sub"}[list])
		tl := racyFS(t, config.PluginFS{Roots: []string{root}}, func() {
			must(t, os.RemoveAll(path))
			must(t, syscall.Mkfifo(path, 0o644))
		})
		done := make(chan error, 1)
		go func() {
			_, err := callX(t, tl, map[string]any{"p": path, "list": list})
			done <- err
		}()
		if err := wait(t, "opening a FIFO", done); err == nil {
			t.Error("a FIFO was opened")
		}
	}
}

// Roots of one plugin may link to each other.
func TestFSLinkIntoAnotherRoot(t *testing.T) {
	root, _ := fsFixture(t)
	other := filepath.Join(filepath.Dir(root), "other")
	must(t, os.MkdirAll(filepath.Join(other, "dir"), 0o755))
	must(t, os.WriteFile(filepath.Join(other, "dir", "o.log"), []byte("other"), 0o644))
	must(t, os.Symlink(filepath.Join(other, "dir"), filepath.Join(root, "abs")))
	must(t, os.Symlink("../other/dir", filepath.Join(root, "rel")))
	tl := racyFS(t, config.PluginFS{Roots: []string{root, other}}, nil)
	for _, l := range []string{"/abs", "/rel"} {
		if m, err := callX(t, tl, map[string]any{"p": root + l + "/o.log"}); err != nil || m["out"] != "other" {
			t.Errorf("%s: %v %v", l, m, err)
		}
		if m, err := callX(t, tl, map[string]any{"p": root + l, "list": true}); err != nil || m["out"] != "o.log:false" {
			t.Errorf("%s: %v %v", l, m, err)
		}
	}
	m, err := callX(t, tl, map[string]any{"p": root, "list": true})
	if want := "a.log:false,abs:true,b.log:false,link-dir:false,link-file:false,link-ok:false,rel:true,sub:true"; err != nil || m["out"] != want {
		t.Errorf("%v %v", m, err)
	}
}

// Through a link, the error must not tell what exists outside either.
func TestFSNoExistenceOracleThroughLinks(t *testing.T) {
	root, outside := fsFixture(t)
	must(t, os.Symlink(filepath.Join(outside, "missing"), filepath.Join(root, "to-missing")))
	must(t, os.Symlink("../root-evil/missing", filepath.Join(root, "to-missing-rel")))
	must(t, os.Symlink("gone", filepath.Join(root, "dangling")))
	tl := racyFS(t, config.PluginFS{Roots: []string{root}}, nil)
	for path, want := range map[string]string{
		"/link-dir/secret": "outside the allowed roots", "/link-dir/missing": "outside the allowed roots",
		"/link-file": "outside the allowed roots", "/to-missing": "outside the allowed roots", "/to-missing-rel": "outside the allowed roots",
		"/link-dir/secret/x": "outside the allowed roots", "/dangling": "no such file", "/sub/missing/x": "no such file", "/a.log/x": "cannot access",
	} {
		for _, list := range []bool{false, true} {
			if _, err := callX(t, tl, map[string]any{"p": root + path, "list": list}); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s list=%v: %v, want %q", path, list, err, want)
			}
		}
	}
}

func TestFSManyRootsStayClosed(t *testing.T) {
	root, _ := fsFixture(t)
	fds := func() int {
		n := 0
		for fd := range 256 {
			var st syscall.Stat_t
			if syscall.Fstat(fd, &st) == nil {
				n++
			}
		}
		return n
	}
	tl := racyFS(t, config.PluginFS{Roots: []string{root, filepath.Join(root, "sub"), root + "/missing"}}, nil)
	call := func() {
		for _, a := range []map[string]any{{"p": root + "/a.log"}, {"p": root, "list": true}, {"p": root + "/none"}, {"p": "/etc"}} {
			_, _ = callX(t, tl, a)
		}
	}
	call()
	before := fds()
	for range 20 {
		call()
	}
	if after := fds(); after > before+5 {
		t.Errorf("%d open files, before %d", after, before)
	}
}
