//go:build !windows

package hubcli

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

// restrictNewFiles makes everything that this process and its children create
// readable for its user only.
func restrictNewFiles() { syscall.Umask(0o077) }

// ownFile reports whether the file belongs to the user of this process.
func ownFile(st fs.FileInfo) bool {
	s, ok := st.Sys().(*syscall.Stat_t)
	return !ok || int(s.Uid) == os.Geteuid()
}

// lockFolder locks a folder for others that ask for it here, until unlock or
// the end of this process. The error is errLocked when one of them has it.
func lockFolder(path string) (unlock func(), err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errLocked
		}
		return nil, err
	}
	return func() { f.Close() }, nil
}

// syncFolder writes the names in a folder to disk.
func syncFolder(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return toDisk(f)
}
