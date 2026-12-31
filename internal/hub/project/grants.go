package project

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"unicode/utf8"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
)

// CheckRoot tells whether a folder of the server may be granted to a project
// and returns its cleaned path. missing means that nothing is there yet. The
// folder must not contain the data folder or lie inside it, because sources
// could then read the keys and tokens kept there; this is checked on the paths
// without symlinks. The errors are safe to show.
func CheckRoot(dataDir, root string) (clean string, missing bool, err error) {
	if !utf8.ValidString(root) || hasControl(root) || !filepath.IsAbs(root) {
		return "", false, errors.New(lang.T("a folder has to be given with its full path", "a mappa csak teljes útvonallal adható meg"))
	}
	clean = filepath.Clean(root)
	if filepath.Dir(clean) == clean {
		return "", false, errors.New(lang.T("the whole file system cannot be allowed", "a teljes fájlrendszer nem engedélyezhető"))
	}
	real, exists, err := resolve(clean)
	if err != nil {
		return "", false, &loadError{lang.T("the folder cannot be checked: the path has a broken link, or there is no permission for it", "a mappa nem ellenőrizhető: rossz hivatkozás van az útvonalban, vagy nincs hozzá jog"), err}
	}
	if filepath.Dir(real) == real {
		return "", false, errors.New(lang.T("the whole file system cannot be allowed", "a teljes fájlrendszer nem engedélyezhető"))
	}
	if in, err := touches(dataDir, real); err != nil {
		return "", false, &loadError{lang.T("the folder cannot be checked", "a mappa nem ellenőrizhető"), err}
	} else if in {
		return "", false, errors.New(lang.T("the hub's data folder, the folders in it and those that contain it cannot be allowed", "a hub adatmappája, a benne lévő és az azt tartalmazó mappák nem engedélyezhetők"))
	}
	if exists {
		if st, err := os.Stat(real); err != nil {
			return "", false, &loadError{lang.T("the folder cannot be checked", "a mappa nem ellenőrizhető"), err}
		} else if !st.IsDir() {
			return "", false, errors.New(lang.T("this is not a folder", "ez nem mappa"))
		}
	}
	return clean, !exists, nil
}

// touches reports whether the data folder contains the resolved path or lies
// inside it.
func touches(dataDir, real string) (bool, error) {
	data, err := filepath.Abs(dataDir)
	if err == nil {
		data, err = filepath.EvalSymlinks(data)
	}
	if err != nil {
		return false, err
	}
	in, err := below(data, real)
	if in || err != nil {
		return in, err
	}
	return below(real, data)
}

// below reports whether path is dir or lies below it. It also compares the
// folders themselves, as the file system may ignore case or show a folder at
// two places.
func below(dir, path string) (bool, error) {
	if _, in := relInside(dir, path); in {
		return true, nil
	}
	want, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for cur := path; ; cur = filepath.Dir(cur) {
		st, err := os.Stat(cur)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
		if err == nil && os.SameFile(st, want) {
			return true, nil
		}
		if cur == filepath.Dir(cur) {
			return false, nil
		}
	}
}
