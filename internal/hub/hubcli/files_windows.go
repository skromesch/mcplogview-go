package hubcli

import (
	"errors"
	"io/fs"
)

func restrictNewFiles() {}

func ownFile(fs.FileInfo) bool { return true }

func lockFolder(string) (func(), error) { return nil, errors.ErrUnsupported }

func syncFolder(string) error { return nil }
