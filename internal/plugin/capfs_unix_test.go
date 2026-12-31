//go:build unix

package plugin

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
)

func TestFSFifoDoesNotHang(t *testing.T) {
	root, _ := fsFixture(t)
	if err := syscall.Mkfifo(filepath.Join(root, "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	tl := fsTool(t, true, []string{root}, `
		if a.list then
			local n = 0
			for _ in ipairs(mcp.fs.list(a.p)) do n = n + 1 end
			return { n = n }
		end
		return mcp.fs.read(a.p)`)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, err := callX(t, tl, map[string]any{"p": root + "/pipe"})
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("fifo read: %v", err)
		}
		m, err := callX(t, tl, map[string]any{"p": root, "list": true})
		if err != nil || m["n"] != float64(7) {
			t.Errorf("list: %v %v", m, err)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("fs.read on a FIFO hung")
	}
}

// Folders that may be entered but not read, such as /var/log/nginx on some
// systems, do not hide the readable files below them.
func TestFSFolderThatCanOnlyBeEntered(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root may read everything")
	}
	root, outside := fsFixture(t)
	closed := filepath.Join(root, "sub")
	if err := os.Mkdir(filepath.Join(closed, "open"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, to := range map[string]string{"dir": filepath.Join(closed, "open"), "out": outside} {
		if err := os.Symlink(to, filepath.Join(closed, "open", name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{filepath.Join(closed, "x.log"), filepath.Join(closed, "open", "y.log")} {
		if err := os.WriteFile(f, []byte("hello"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	enterOnly := func(dir string) {
		if err := os.Chmod(dir, 0o311); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	}
	enterOnly(closed)
	const body = `
		if a.list then
			local names = {}
			for _, e in ipairs(mcp.fs.list(a.p)) do names[#names+1] = e.name .. ":" .. tostring(e.dir) end
			return { got = table.concat(names, ",") }
		end
		return { got = mcp.fs.read(a.p).data }`
	check := func(tl fakeTool, list bool, path, want string) {
		t.Helper()
		m, err := callX(t, tl, map[string]any{"p": path, "list": list})
		if strings.HasPrefix(want, "error: ") {
			if err == nil || !strings.Contains(err.Error(), want[7:]) {
				t.Errorf("%s: %v %v", path, m, err)
			}
		} else if err != nil || m["got"] != want {
			t.Errorf("%s: %v %v", path, m, err)
		}
	}
	all := func(tl fakeTool) {
		t.Helper()
		check(tl, false, closed+"/x.log", "hello")
		check(tl, false, closed+"/open/y.log", "hello")
		check(tl, true, closed+"/open", "dir:true,out:false,y.log:false")
		check(tl, true, closed, "error: cannot read")
		check(tl, false, closed+"/open", "error: not a regular file")
		check(tl, false, closed+"/open/out/secret", "error: outside the allowed roots")
	}
	tl := fsTool(t, true, []string{root}, body)
	all(tl)
	enterOnly(root) // the root itself, too
	all(tl)
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}

	// With limits there is no way around the open root.
	for _, cfg := range []config.PluginFS{
		{Roots: []string{root}, Within: []string{root}},
		{Roots: []string{root}, Forbidden: outside},
	} {
		c := newFSCap(cfg)
		rs := c.open()
		at, err := c.resolve(rs, "read", closed+"/x.log")
		if err != nil {
			t.Fatal(err)
		}
		if f, _, err := c.openFile(at); err == nil {
			f.Close()
			t.Errorf("%+v: opened", cfg)
		}
		rs.close()
	}
}
