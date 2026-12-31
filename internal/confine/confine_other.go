//go:build !unix

package confine

import (
	"io/fs"
	"os"
	"path/filepath"
)

const (
	nonblock = 0
	nofollow = 0
)

func asDir(path string) string { return path }

// inside reports whether the open folder dir is top or lies in it. Here it has
// to rely on the path of the folder.
func inside(dir *os.File, top fs.FileInfo) (bool, error) {
	path, err := filepath.EvalSymlinks(dir.Name())
	if err != nil {
		return false, err
	}
	for {
		st, err := os.Stat(path)
		if err != nil {
			return false, err
		}
		if os.SameFile(st, top) {
			return true, nil
		}
		up := filepath.Dir(path)
		if up == path {
			return false, nil
		}
		path = up
	}
}
