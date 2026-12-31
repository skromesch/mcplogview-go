//go:build unix

package confine

import (
	"errors"
	"io/fs"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// nonblock keeps the opening of a FIFO from waiting for a writer.
const nonblock = unix.O_NONBLOCK

const nofollow = unix.O_NOFOLLOW

// asDir makes opening the path fail, and not wait, when it is no folder.
func asDir(path string) string { return path + "/." }

// inside reports whether the open folder dir is top or lies in it. It goes up
// from the open folder itself, so no path and no link has a say in it.
func inside(dir *os.File, top fs.FileInfo) (bool, error) {
	want, ok := top.Sys().(*syscall.Stat_t)
	if !ok {
		return false, errors.New("no file id")
	}
	var last, now unix.Stat_t
	for up := "."; len(up) < unix.PathMax; up += "/.." {
		if err := unix.Fstatat(int(dir.Fd()), up, &now, 0); err != nil {
			return false, err
		}
		if uint64(now.Dev) == uint64(want.Dev) && uint64(now.Ino) == uint64(want.Ino) {
			return true, nil
		}
		if up != "." && now.Dev == last.Dev && now.Ino == last.Ino { // the top of the file system
			return false, nil
		}
		last = now
	}
	return false, errors.New("the folder lies too deep")
}
