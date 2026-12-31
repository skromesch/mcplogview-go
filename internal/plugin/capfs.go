package plugin

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	lua "github.com/yuin/gopher-lua"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/confine"
)

// maxFSRead caps one mcp.fs.read call (also its default size).
const maxFSRead = 1 << 20

// maxFSEntries caps how many entries mcp.fs.list returns.
const maxFSEntries = 10000

// fsCap is a plugin's read-only filesystem capability. Containment is decided
// here, in Go: a path is resolved to find the configured root it leads into,
// and then opened through an open handle of that root (os.Root), which nobody
// can lead out of the root by changing the tree meanwhile.
//
// That needs the right to read every folder on the way. Where a path only may
// be passed through (mode 0711), a plugin whose roots have no limits falls back
// to opening the resolved path. Then a change of the tree between resolving and
// opening can lead out, as only somebody with write access to it could do.
//
// Local filesystem calls are fast and cannot be cancelled mid-syscall, so
// this capability does no logging and takes no call context.
type fsCap struct {
	cfg config.PluginFS

	beforeOpen func() // tests change the tree here, between resolving and opening
}

// byPath reports whether a path may be opened as such when its root cannot.
func (c *fsCap) byPath() bool { return len(c.cfg.Within) == 0 && c.cfg.Forbidden == "" }

func newFSCap(cfg config.PluginFS) *fsCap { return &fsCap{cfg: cfg} }

// fsRoot is a configured root during one call.
type fsRoot struct {
	name string   // as configured, cleaned
	real string   // without links; empty when it cannot be resolved
	dir  *os.Root // nil when it cannot be opened
	base string   // the folder of dir, without links: real or, for a root that is a file, the one it is in
}

type fsRoots []fsRoot

// open resolves and opens the roots. That is done for each call, so a root
// created after load works. A root that is not where the limits of the config
// want it does not count at all.
func (c *fsCap) open() fsRoots {
	var out fsRoots
	for i, name := range c.cfg.Roots {
		l := confine.Limits{Forbidden: c.cfg.Forbidden}
		if i < len(c.cfg.Within) {
			l.Within = c.cfg.Within[i]
		}
		r := fsRoot{name: filepath.Clean(name)}
		dir, err := confine.OpenRoot(name, l)
		if errors.Is(err, confine.ErrOutside) {
			continue
		}
		if real, err := filepath.EvalSymlinks(name); err == nil {
			r.real, r.base = real, real
		}
		if err == nil {
			r.dir = dir
		} else if st, serr := os.Lstat(r.real); serr == nil && st.Mode().IsRegular() {
			r.base = filepath.Dir(r.real)
			r.dir, _ = confine.OpenRoot(r.base, l)
		}
		out = append(out, r)
	}
	return out
}

func (rs fsRoots) close() {
	for _, r := range rs {
		if r.dir != nil {
			r.dir.Close()
		}
	}
}

// find returns the first open root that holds the resolved path p, and p
// relative to it. in is also true when that root cannot be opened.
func (rs fsRoots) find(p string) (dir *os.Root, rel string, in bool) {
	for _, r := range rs {
		if r.real == "" || !under(p, r.real) {
			continue
		}
		in = true
		if r.dir == nil {
			continue
		}
		if rel, err := filepath.Rel(r.base, p); err == nil {
			return r.dir, rel, true
		}
	}
	return nil, "", in
}

func (rs fsRoots) holds(p string) bool {
	_, _, in := rs.find(p)
	return in
}

// lexicallyInside reports whether the cleaned, unresolved path lies under a
// root as configured or as resolved.
func (rs fsRoots) lexicallyInside(clean string) bool {
	for _, r := range rs {
		if under(clean, r.name) || r.real != "" && under(clean, r.real) {
			return true
		}
	}
	return false
}

// mayTell reports whether a plugin may learn why the path cannot be resolved:
// only when it is written as a path under a root and no link leads it out of
// there, so that existence elsewhere on disk is not observable.
func (rs fsRoots) mayTell(clean string) bool {
	if !rs.lexicallyInside(clean) {
		return false
	}
	real, ok := leadsTo(clean, 40)
	return !ok || rs.holds(real) || rs.missing(clean)
}

// missing reports whether the path is under a root that does not exist.
func (rs fsRoots) missing(clean string) bool {
	for _, r := range rs {
		if r.real == "" && under(clean, r.name) {
			return true
		}
	}
	return false
}

// leadsTo returns where path would be if what is missing of it existed. ok is
// false when there are more than the given number of links, as in a loop.
func leadsTo(path string, links int) (real string, ok bool) {
	rest := ""
	for cur := path; ; cur = filepath.Dir(cur) {
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(real, rest), true
		}
		if to, err := os.Readlink(cur); err == nil {
			if links == 0 {
				return "", false
			}
			if !filepath.IsAbs(to) {
				dir, err := filepath.EvalSymlinks(filepath.Dir(cur))
				if err != nil {
					return "", false
				}
				to = filepath.Join(dir, to)
			}
			return leadsTo(filepath.Join(to, rest), links-1)
		}
		if cur == filepath.Dir(cur) {
			return path, true
		}
		rest = filepath.Join(filepath.Base(cur), rest)
	}
}

// under reports whether p equals root or is inside it (separator-aware).
func under(p, root string) bool {
	return p == root || strings.HasPrefix(p, strings.TrimSuffix(root, string(filepath.Separator))+string(filepath.Separator))
}

// place is a resolved path in a root.
type place struct {
	real string   // without links
	dir  *os.Root // the root, nil when it cannot be opened
	rel  string   // the path below dir
}

// openFile is confine.OpenFile, and openDir confine.OpenDir, for a place.
func (c *fsCap) openFile(p place) (*os.File, fs.FileInfo, error) {
	return c.openPlace(p, confine.OpenFile, fs.FileMode.IsRegular)
}

func (c *fsCap) openDir(p place) (*os.File, error) {
	f, _, err := c.openPlace(p, func(r *os.Root, name string) (*os.File, fs.FileInfo, error) {
		f, err := confine.OpenDir(r, name)
		return f, nil, err
	}, fs.FileMode.IsDir)
	return f, err
}

func (c *fsCap) openPlace(p place, open func(*os.Root, string) (*os.File, fs.FileInfo, error), want func(fs.FileMode) bool) (*os.File, fs.FileInfo, error) {
	err := fs.ErrPermission
	if p.dir != nil {
		var f *os.File
		var fi fs.FileInfo
		if f, fi, err = open(p.dir, p.rel); err == nil {
			return f, fi, nil
		}
	}
	if !c.byPath() || !errors.Is(err, fs.ErrPermission) {
		return nil, nil, err
	}
	return confine.OpenPath(p.real, want)
}

// resolve finds the root that the plugin-supplied path leads into and the path
// below it, without links. Errors name the argument, never a symlink's target.
func (c *fsCap) resolve(rs fsRoots, fn, arg string) (place, error) {
	fail := func(why string) (place, error) {
		return place{}, errors.New("mcp.fs." + fn + ": " + why)
	}
	if strings.IndexByte(arg, 0) >= 0 {
		return fail("path contains a NUL byte")
	}
	if !filepath.IsAbs(arg) {
		return fail("path must be absolute: " + quoteArg(arg))
	}
	clean := filepath.Clean(arg)
	p, err := filepath.EvalSymlinks(clean)
	if err != nil {
		if !rs.mayTell(clean) {
			return fail("path outside the allowed roots: " + quoteArg(arg))
		}
		if errors.Is(err, fs.ErrNotExist) {
			return fail("no such file or directory: " + quoteArg(arg))
		}
		return fail("cannot access " + quoteArg(arg))
	}
	dir, rel, in := rs.find(p)
	if !in {
		return fail("path outside the allowed roots: " + quoteArg(arg))
	}
	if dir == nil && !c.byPath() {
		return fail("cannot access " + quoteArg(arg))
	}
	if c.beforeOpen != nil {
		c.beforeOpen()
	}
	return place{real: p, dir: dir, rel: rel}, nil
}

func quoteArg(s string) string { return strconv.Quote(s) }

// luaList implements mcp.fs.list(dir) -> array of {name, dir}, sorted by name.
func (c *fsCap) luaList(L *lua.LState) int {
	arg := L.CheckString(1)
	roots := c.open()
	defer roots.close()
	at, err := c.resolve(roots, "list", arg)
	if err != nil {
		L.RaiseError("%s", err.Error())
		return 0
	}
	d, err := c.openDir(at)
	if errors.Is(err, fs.ErrPermission) {
		L.RaiseError("mcp.fs.list: cannot read %s", quoteArg(arg))
		return 0
	}
	if err != nil {
		L.RaiseError("mcp.fs.list: not a directory: %s", quoteArg(arg))
		return 0
	}
	defer d.Close()
	var entries []fs.DirEntry
	for {
		batch, err := d.ReadDir(1000)
		entries = append(entries, batch...)
		if len(entries) > maxFSEntries {
			L.RaiseError("mcp.fs.list: directory too large (limit %d entries)", maxFSEntries)
			return 0
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			L.RaiseError("mcp.fs.list: cannot read %s", quoteArg(arg))
			return 0
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	out := L.CreateTable(len(entries), 0)
	for _, e := range entries {
		isDir := e.IsDir()
		if e.Type()&fs.ModeSymlink != 0 {
			// Follow a link only if its target is inside a root.
			isDir = false
			if t, err := filepath.EvalSymlinks(filepath.Join(arg, e.Name())); err == nil {
				isDir = c.isDir(roots, t)
			}
		}
		row := L.NewTable()
		row.RawSetString("name", lua.LString(e.Name()))
		row.RawSetString("dir", lua.LBool(isDir))
		out.Append(row)
	}
	L.Push(out)
	return 1
}

// isDir reports whether the resolved path is a folder in a root.
func (c *fsCap) isDir(rs fsRoots, path string) bool {
	dir, rel, in := rs.find(path)
	if !in {
		return false
	}
	err := fs.ErrPermission
	var fi fs.FileInfo
	if dir != nil {
		fi, err = dir.Stat(rel)
	}
	if errors.Is(err, fs.ErrPermission) && c.byPath() {
		fi, err = os.Lstat(path)
	}
	return err == nil && fi.IsDir()
}

// luaRead implements mcp.fs.read(path, offset, max_bytes) -> {data, size}.
func (c *fsCap) luaRead(L *lua.LState) int {
	arg := L.CheckString(1)
	off := float64(L.OptNumber(2, 0))
	if off < 0 || off > 1<<53 || off != float64(int64(off)) {
		L.RaiseError("mcp.fs.read: offset must be a non-negative integer")
		return 0
	}
	n := float64(L.OptNumber(3, maxFSRead))
	if n < 1 || n > maxFSRead || n != float64(int64(n)) {
		L.RaiseError("mcp.fs.read: max_bytes must be between 1 and %d", maxFSRead)
		return 0
	}
	roots := c.open()
	defer roots.close()
	at, err := c.resolve(roots, "read", arg)
	if err != nil {
		L.RaiseError("%s", err.Error())
		return 0
	}
	f, fi, err := c.openFile(at)
	if errors.Is(err, fs.ErrPermission) {
		L.RaiseError("mcp.fs.read: cannot open %s", quoteArg(arg))
		return 0
	}
	if err != nil {
		L.RaiseError("mcp.fs.read: not a regular file: %s", quoteArg(arg))
		return 0
	}
	defer f.Close()
	size := fi.Size()
	var data []byte
	if int64(off) < size {
		want := min(int64(n), size-int64(off))
		data = make([]byte, want)
		got, err := io.ReadFull(io.NewSectionReader(f, int64(off), want), data)
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
			L.RaiseError("mcp.fs.read: cannot read %s", quoteArg(arg))
			return 0
		}
		data = data[:got]
	}
	t := L.NewTable()
	t.RawSetString("data", lua.LString(data))
	t.RawSetString("size", lua.LNumber(size))
	L.Push(t)
	return 1
}

// install adds mcp.fs.
func (c *fsCap) install(L *lua.LState, mcp *lua.LTable) {
	t := L.NewTable()
	t.RawSetString("list", L.NewFunction(c.luaList))
	t.RawSetString("read", L.NewFunction(c.luaRead))
	mcp.RawSetString("fs", t)
}
