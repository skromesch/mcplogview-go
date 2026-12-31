// Package confine opens folders and the files below them for callers that must
// not be led elsewhere by somebody who changes the tree meanwhile. What counts
// is where the open handle is, never what a path said a moment ago.
package confine

import (
	"errors"
	"io/fs"
	"os"
)

var (
	// ErrOutside is returned for a folder that is not where Limits wants it, or
	// when that cannot be found out. It names no path.
	ErrOutside = errors.New("the folder is outside the allowed ones")
	// ErrType is returned for a file that is not a regular one, or for a
	// folder that is none.
	ErrType = errors.New("not of the expected type")
)

// Limits says where a folder may really be, after following all links.
type Limits struct {
	Within    string // it must be this folder or lie in it; empty: anywhere
	Forbidden string // it must not be this folder, lie in it or contain it; empty: none
}

// OpenRoot opens the folder dir, following links in its path, and then checks
// the limits on the open folder. A FIFO in its place does not block it.
func OpenRoot(dir string, l Limits) (*os.Root, error) {
	r, err := os.OpenRoot(asDir(dir))
	if err != nil {
		if pe := (*fs.PathError)(nil); errors.As(err, &pe) {
			pe.Path = dir
		}
		return nil, err
	}
	if err := l.check(r); err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

func (l Limits) check(r *os.Root) error {
	if l == (Limits{}) {
		return nil
	}
	dir, err := r.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	if l.Within != "" {
		top, err := os.Stat(l.Within)
		if err != nil {
			return ErrOutside
		}
		if in, err := inside(dir, top); err != nil || !in {
			return ErrOutside
		}
	}
	if l.Forbidden == "" {
		return nil
	}
	no, err := os.Open(asDir(l.Forbidden))
	if err != nil {
		return ErrOutside
	}
	defer no.Close()
	for _, p := range [][2]*os.File{{dir, no}, {no, dir}} {
		top, err := p[1].Stat()
		if err != nil {
			return ErrOutside
		}
		if in, err := inside(p[0], top); err != nil || in {
			return ErrOutside
		}
	}
	return nil
}

// beforeOpen lets tests change the tree between the look at a file and its
// opening.
var beforeOpen = func() {}

// OpenFile opens a regular file of r for reading. Anything else gives ErrType
// and is not waited for.
func OpenFile(r *os.Root, name string) (*os.File, fs.FileInfo, error) {
	return open(r, name, fs.FileMode.IsRegular)
}

// OpenDir is OpenFile for a folder.
func OpenDir(r *os.Root, name string) (*os.File, error) {
	f, _, err := open(r, name, fs.FileMode.IsDir)
	return f, err
}

// OpenPath opens a path for reading when want accepts its type, and does not
// follow a link in its last element. It confines nothing: the folders on the
// way may have been changed since the caller looked at them.
func OpenPath(path string, want func(fs.FileMode) bool) (*os.File, fs.FileInfo, error) {
	seen, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	f, st, err := openWith(func() (fs.FileInfo, error) { return seen, nil },
		func() (*os.File, error) { return os.OpenFile(path, os.O_RDONLY|nonblock|nofollow, 0) }, want)
	if err == nil && !os.SameFile(seen, st) {
		f.Close()
		return nil, nil, ErrType
	}
	return f, st, err
}

func open(r *os.Root, name string, want func(fs.FileMode) bool) (*os.File, fs.FileInfo, error) {
	return openWith(func() (fs.FileInfo, error) { return r.Stat(name) },
		func() (*os.File, error) { return r.OpenFile(name, os.O_RDONLY|nonblock, 0) }, want)
}

func openWith(stat func() (fs.FileInfo, error), open func() (*os.File, error), want func(fs.FileMode) bool) (*os.File, fs.FileInfo, error) {
	// Opening a device can have side effects, so look first.
	st, err := stat()
	if err != nil {
		return nil, nil, err
	}
	if !want(st.Mode()) {
		return nil, nil, ErrType
	}
	beforeOpen()
	f, err := open()
	if err != nil {
		return nil, nil, err
	}
	if st, err = f.Stat(); err == nil && !want(st.Mode()) {
		err = ErrType
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, st, nil
}
