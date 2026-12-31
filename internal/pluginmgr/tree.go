package pluginmgr

import (
	"archive/zip"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Kinds of errors of a Source, besides ErrNoPlugin and ErrTooLarge (errors.Is).
// Their texts name the entry at fault, which whoever made the source chose.
var (
	ErrName      = errors.New("a file name is not allowed")
	ErrLink      = errors.New("there is a link or a special file")
	ErrDuplicate = errors.New("two names are the same")
	ErrEncrypted = errors.New("there is an encrypted entry")
	ErrZip       = errors.New("not a readable zip file")
	ErrChanged   = errors.New("the files changed while they were read")
)

// MaxZip is the largest zip file, in bytes, that a plugin is read from.
const MaxZip = 32 << 20

const (
	maxZipDirectory = 4 << 20 // bytes of the list of entries of a zip file
	maxEntries      = 10_000  // that are looked at, with those left out
	maxPath         = 1000    // bytes of a relative name
	maxSegment      = 255
	maxDepth        = 32
)

// MarkerFile is in each folder that Sync made from a "path".
const MarkerFile = ".mcplogview-sync.json"

// EntryFile is in a folder that the hub puts into place, until its lock file
// has the entry.
const EntryFile = ".mcplogview-entry.json"

type treeError struct {
	kind  error
	entry string // at fault; "" if it is not about one
	msg   string
}

func (e treeError) Error() string { return e.msg }
func (e treeError) Unwrap() error { return e.kind }

// refuse makes an error. The first text among args is the entry at fault.
func refuse(kind error, format string, args ...any) error {
	e := treeError{kind: kind, msg: fmt.Sprintf(format, args...)}
	for _, a := range args {
		if s, ok := a.(string); ok {
			e.entry = s
			break
		}
	}
	return e
}

// EntryOf returns the name of the entry that an error of a Source is about, as
// the source has it, or "".
func EntryOf(err error) string {
	var e treeError
	errors.As(err, &e)
	return e.entry
}

// Source is a folder or a zip file that holds the files of one plugin, with
// init.lua at its top or in the only folder there. It is not trusted. Files of
// git and macOS are left out of it.
type Source struct {
	list  func(ctx context.Context) ([]entry, error)
	stamp func(ctx context.Context) (string, error)
	close func() error
}

type entry struct {
	name string // with slashes; as the source has it
	dir  bool
	bad  error  // why it cannot be taken
	note string // size and time, to notice a change
	open func() (io.ReadCloser, error)
}

// OpenSource opens the folder or zip file with this name in root. A link is
// refused. The caller closes the Source.
func OpenSource(root *os.Root, name string) (*Source, error) {
	st, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	switch {
	case st.IsDir():
		dir, err := root.OpenRoot(name)
		if err != nil {
			return nil, err
		}
		return folderSource(dir), nil
	case st.Mode().IsRegular():
		f, err := OpenPlain(root, name)
		if err != nil {
			return nil, err
		}
		s, err := zipSource(f)
		if err != nil {
			f.Close()
			return nil, err
		}
		return s, nil
	}
	return nil, refuse(ErrLink, "%q is neither a folder nor a file", name)
}

// OpenPlain opens a regular file, also when its name has just become something
// else, on which the opening could wait.
func OpenPlain(root *os.Root, name string) (*os.File, error) {
	flag := os.O_RDONLY
	if runtime.GOOS != "windows" {
		flag |= syscall.O_NONBLOCK
	}
	before, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	f, err := root.OpenFile(name, flag, 0)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err == nil && (!before.Mode().IsRegular() || !st.Mode().IsRegular() || !os.SameFile(before, st)) {
		err = refuse(ErrLink, "%q is a link or a special file", name)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func fileNote(st fs.FileInfo) string {
	return fmt.Sprintf("%d %d", st.Size(), st.ModTime().UnixNano())
}

func folderSource(dir *os.Root) *Source {
	list := func(ctx context.Context) (out []entry, err error) {
		for open := []string{"."}; len(open) > 0; {
			at := open[len(open)-1]
			open = open[:len(open)-1]
			f, err := dir.Open(at)
			if err != nil {
				return nil, err
			}
			for {
				if err := ctx.Err(); err != nil {
					f.Close()
					return nil, err
				}
				items, err := f.ReadDir(256)
				for _, d := range items {
					name := d.Name()
					if at != "." {
						name = at + "/" + name
					}
					e := entry{name: name, dir: d.IsDir()}
					switch {
					case leftOut(name):
					case d.IsDir():
						if len(name) <= maxPath {
							open = append(open, name)
						}
					case !d.Type().IsRegular():
						e.bad = refuse(ErrLink, "%q is a link or a special file", name)
					default:
						st, err := d.Info()
						if err != nil {
							f.Close()
							return nil, changed(err)
						}
						e.note = fileNote(st)
						e.open = func() (io.ReadCloser, error) { return OpenPlain(dir, name) }
					}
					if out = append(out, e); len(out) > maxEntries {
						f.Close()
						return nil, refuse(ErrTooLarge, "more than %d files and folders", maxEntries)
					}
				}
				if err == io.EOF {
					break
				}
				if err != nil {
					f.Close()
					return nil, err
				}
			}
			f.Close()
		}
		return out, nil
	}
	return &Source{list: list, close: dir.Close, stamp: func(ctx context.Context) (string, error) {
		items, err := list(ctx)
		if err != nil {
			return "", err
		}
		slices.SortFunc(items, func(a, b entry) int { return cmp.Compare(a.name, b.name) })
		sum := sha256.New()
		for _, e := range items {
			if !leftOut(e.name) {
				fmt.Fprintf(sum, "%q %t %s\n", e.name, e.dir, e.note)
			}
		}
		return "folder " + hex.EncodeToString(sum.Sum(nil)), nil
	}}
}

// changed is the error for a file that was there a moment ago.
func changed(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return refuse(ErrChanged, "%s", ErrChanged)
	}
	return err
}

// zipSource takes over f unless it fails.
func zipSource(f *os.File) (*Source, error) {
	stamp := func(context.Context) (string, error) {
		st, err := f.Stat()
		if err != nil {
			return "", err
		}
		return "zip " + fileNote(st), nil
	}
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	s, err := ZipSource(f, st.Size())
	if err != nil {
		return nil, err
	}
	s.stamp, s.close = stamp, f.Close
	return s, nil
}

// ZipSource reads a zip file of the given size. It does not close r.
func ZipSource(r io.ReaderAt, size int64) (*Source, error) {
	if size > MaxZip {
		return nil, refuse(ErrTooLarge, "the zip file is larger than %d MiB", MaxZip>>20)
	}
	// The reader keeps all entries in memory, whatever the file says about
	// their number.
	head := &boundedReaderAt{r: r, left: maxZipDirectory}
	z, err := zip.NewReader(head, size)
	if head.left < 0 {
		return nil, refuse(ErrTooLarge, "the zip file has too many entries")
	}
	if err != nil && !errors.Is(err, zip.ErrInsecurePath) { // the names are checked later
		return nil, refuse(ErrZip, "%s", ErrZip)
	}
	head.free = true
	list := func(context.Context) (out []entry, err error) {
		if len(z.File) > maxEntries {
			return nil, refuse(ErrTooLarge, "more than %d files and folders", maxEntries)
		}
		for _, f := range z.File {
			// The mode has the type of what was packed; without one the name does.
			e := entry{name: f.Name, dir: strings.HasSuffix(f.Name, "/"), open: f.Open}
			mode := f.Mode()
			switch {
			case mode.Type()&^fs.ModeDir != 0 || mode.IsDir() != e.dir:
				e.bad = refuse(ErrLink, "%q is a link or a special file", f.Name)
			case f.Flags&(1<<0|1<<6|1<<13) != 0:
				e.bad = refuse(ErrEncrypted, "%q is encrypted", f.Name)
			case !e.dir && f.Method != zip.Store && f.Method != zip.Deflate:
				e.bad = refuse(ErrZip, "%q is packed in a way that is not supported", f.Name)
			}
			out = append(out, e)
		}
		return out, nil
	}
	none := func(context.Context) (string, error) { return "", nil }
	return &Source{list: list, stamp: none, close: func() error { return nil }}, nil
}

// boundedReaderAt fails after left bytes until it is free.
type boundedReaderAt struct {
	r    io.ReaderAt
	left int64
	free bool
}

func (b *boundedReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if !b.free {
		if b.left -= int64(len(p)); b.left < 0 {
			return 0, ErrTooLarge
		}
	}
	return b.r.ReadAt(p, off)
}

// Close closes what OpenSource opened.
func (s *Source) Close() error { return s.close() }

// Stamp changes when a file changes its size or time. It reads no file.
func (s *Source) Stamp(ctx context.Context) (string, error) { return s.stamp(ctx) }

// Digest returns the SHA-256 that Install would. It is the same for a folder
// and a zip file with the same files.
func (s *Source) Digest(ctx context.Context) (string, error) {
	return s.read(ctx, false, discard)
}

// InstalledDigest is Digest for a folder that is a plugin's own: init.lua has to
// be at its top.
func (s *Source) InstalledDigest(ctx context.Context) (string, error) {
	return s.read(ctx, true, discard)
}

func discard(string) (io.WriteCloser, error) { return nopCloser{io.Discard}, nil }

type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }

// Install writes the files into the empty folder dest and returns their digest:
// that of what was written, whatever happened to the source meanwhile. After an
// error dest may have some of the files.
func (s *Source) Install(ctx context.Context, dest *os.Root) (string, error) {
	return s.read(ctx, false, func(name string) (io.WriteCloser, error) {
		name = filepath.FromSlash(name)
		if err := dest.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			return nil, err
		}
		f, err := dest.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, fs.ErrExist) { // names that only this file system takes for the same
			err = refuse(ErrDuplicate, "%q has the same name as another file", name)
		}
		return f, err
	})
}

func (s *Source) read(ctx context.Context, installed bool, create func(name string) (io.WriteCloser, error)) (string, error) {
	before, err := s.stamp(ctx)
	if err != nil {
		return "", err
	}
	items, err := s.list(ctx)
	if err != nil {
		return "", err
	}
	files, err := pluginFiles(items, installed)
	if err != nil {
		return "", err
	}
	left := int64(maxTreeSize)
	all := sha256.New()
	number := func(n int64) { all.Write(binary.BigEndian.AppendUint64(nil, uint64(n))) }
	for _, f := range files {
		sum, n, err := copyFile(ctx, f, left, create)
		if err != nil {
			return "", err
		}
		left -= n
		number(int64(len(f.name)))
		io.WriteString(all, f.name)
		number(n)
		all.Write(sum)
	}
	if after, err := s.stamp(ctx); err != nil {
		return "", changed(err)
	} else if after != before {
		return "", refuse(ErrChanged, "%s", ErrChanged)
	}
	return hex.EncodeToString(all.Sum(nil)), nil
}

// copyFile copies at most left bytes, whatever size the source claims.
func copyFile(ctx context.Context, f entry, left int64, create func(name string) (io.WriteCloser, error)) (sum []byte, n int64, err error) {
	in, err := f.open()
	if errors.Is(err, zip.ErrFormat) || errors.Is(err, zip.ErrAlgorithm) {
		return nil, 0, refuse(ErrZip, "%q cannot be unpacked", f.name)
	}
	if err != nil {
		return nil, 0, changed(err)
	}
	defer in.Close()
	out, err := create(f.name)
	if err != nil {
		return nil, 0, err
	}
	hash := sha256.New()
	from := &source{ctx: ctx, r: io.LimitReader(in, left+1)}
	n, err = io.Copy(io.MultiWriter(out, hash), from)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	switch {
	case ctx.Err() != nil:
		return nil, 0, ctx.Err()
	case n > left:
		return nil, 0, refuse(ErrTooLarge, "the files are larger than %d MiB together", maxTreeSize>>20)
	case from.err != nil && f.note == "": // of a zip
		return nil, 0, refuse(ErrZip, "%q cannot be unpacked", f.name)
	}
	return hash.Sum(nil), n, err
}

// source remembers errors of reading, to tell them from those of writing.
type source struct {
	ctx context.Context
	r   io.Reader
	err error
}

func (s *source) Read(p []byte) (int, error) {
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := s.r.Read(p)
	if err != nil && err != io.EOF {
		s.err = err
	}
	return n, err
}

// leftOut reports whether name is, or lies in, something of git, macOS, Sync or the hub.
func leftOut(name string) bool {
	for s := range strings.SplitSeq(name, "/") {
		if strings.EqualFold(s, ".git") || s == "__MACOSX" || s == ".DS_Store" || strings.HasPrefix(s, "._") || s == MarkerFile || s == EntryFile {
			return true
		}
	}
	return false
}

// checkName accepts relative names that mean the same everywhere.
func checkName(name string) error {
	bad := func(why string) error { return refuse(ErrName, "the name %q is not allowed: %s", clip(name), why) }
	switch {
	case !utf8.ValidString(name):
		return bad("it is not valid UTF-8")
	case strings.ContainsFunc(name, unicode.IsControl):
		return bad("it has a control character")
	case strings.Contains(name, `\`):
		return bad("it has a backslash")
	case strings.Contains(name, ":"):
		return bad("it has a colon, as after a drive letter")
	case strings.ContainsAny(name, `<>"|?*`):
		return bad("it has a character that Windows does not allow")
	case strings.HasPrefix(name, "/"):
		return bad("it is absolute")
	case len(name) > maxPath || strings.Count(name, "/") >= maxDepth:
		return bad("it is too long")
	}
	for s := range strings.SplitSeq(name, "/") {
		switch {
		case s == "" || s == "." || s == "..":
			return bad(`a part of it is empty, "." or ".."`)
		case len(s) > maxSegment:
			return bad("a part of it is too long")
		case strings.HasSuffix(s, ".") || strings.HasSuffix(s, " "):
			return bad("a part of it ends with a dot or a space")
		case isDevice(s):
			return bad("a part of it is the name of a device on Windows")
		}
	}
	if !filepath.IsLocal(filepath.FromSlash(name)) {
		return bad("it is reserved")
	}
	return nil
}

// isDevice reports whether Windows takes the name, whatever its extension, for
// a device.
func isDevice(name string) bool {
	name, _, _ = strings.Cut(name, ".")
	name = strings.ToUpper(strings.TrimRight(name, " "))
	switch name {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	port, ok := strings.CutPrefix(name, "COM")
	if !ok {
		port, ok = strings.CutPrefix(name, "LPT")
	}
	return ok && utf8.RuneCountInString(port) == 1 && strings.Contains("0123456789¹²³", port)
}

func clip(s string) string {
	if len(s) > 100 {
		return s[:100] + "…"
	}
	return s
}

// foldName maps names to the same text that differ only in case or in how
// Unicode writes an accent, as some file systems take them for the same.
func foldName(name string) string {
	return strings.Map(func(r rune) rune {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}
		return least
	}, norm.NFD.String(name))
}

// pluginFiles checks the entries of a source and returns its files, named as
// in the plugin's folder and sorted. Empty folders do not count. With installed
// the source is such a folder.
func pluginFiles(items []entry, installed bool) ([]entry, error) {
	type place struct {
		name string
		dir  bool
	}
	seen := map[string]place{}
	dirs := 0
	add := func(name string, dir bool) error {
		key := foldName(name)
		was, ok := seen[key]
		switch {
		case !ok:
			seen[key] = place{name, dir}
			if dir {
				if dirs++; dirs > maxTreeFiles {
					return refuse(ErrTooLarge, "more than %d folders", maxTreeFiles)
				}
			}
			return nil
		case was.dir != dir:
			return refuse(ErrDuplicate, "%q is the name of a file and of a folder", clip(name))
		case was.name != name:
			return refuse(ErrDuplicate, "%q and %q are the same name on some systems", clip(was.name), clip(name))
		case !dir:
			return refuse(ErrDuplicate, "%q is there twice", clip(name))
		}
		return nil
	}

	var files []entry
	for _, e := range items {
		e.name = strings.TrimSuffix(e.name, "/")
		for strings.HasPrefix(e.name, "./") {
			e.name = e.name[2:]
		}
		if e.dir && (e.name == "." || e.name == "") { // the top itself
			continue
		}
		if err := checkName(e.name); err != nil {
			return nil, err
		}
		if leftOut(e.name) {
			continue
		}
		if e.bad != nil {
			return nil, e.bad
		}
		for i, c := range e.name {
			if c == '/' {
				if err := add(e.name[:i], true); err != nil {
					return nil, err
				}
			}
		}
		if err := add(e.name, e.dir); err != nil {
			return nil, err
		}
		if e.dir {
			continue
		}
		if files = append(files, e); len(files) > maxTreeFiles {
			return nil, refuse(ErrTooLarge, "more than %d files", maxTreeFiles)
		}
	}
	has := func(name string) bool {
		return slices.ContainsFunc(files, func(e entry) bool { return e.name == name })
	}
	if !has("init.lua") {
		top := ""
		if len(files) > 0 {
			top, _, _ = strings.Cut(files[0].name, "/")
		}
		if installed || !has(top+"/init.lua") || slices.ContainsFunc(files, func(e entry) bool { return !strings.HasPrefix(e.name, top+"/") }) {
			return nil, refuse(ErrNoPlugin, "there is no init.lua, neither at the top nor in a single folder there")
		}
		for i := range files {
			files[i].name = files[i].name[len(top)+1:]
		}
	}
	slices.SortFunc(files, func(a, b entry) int { return cmp.Compare(a.name, b.name) })
	return files, nil
}
