package project

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/logs"
)

// Everything here goes through an os.Root on the data folder, so no link can
// lead a change or a removal out of it.

var errFolder = errors.New(lang.T("the project folder cannot be created or set up", "a projekt mappája nem hozható létre vagy nem állítható be"))

// prepareFolder makes the project's folder with its subfolders. What exists
// is kept, but folders are restricted to the owner and so are the files in
// ssh/keys, because ssh refuses keys that others can read, and in secrets. The function
// returned removes the folders made here. Unless adopt is set, an existing
// folder of the project gives ErrFolderExists. The caller has checked id.
func prepareFolder(dataDir, id string, adopt bool) (_ func(), err error) {
	data, err := os.OpenRoot(dataDir)
	if err != nil {
		return nil, &loadError{errFolder.Error(), err}
	}
	defer data.Close()
	var made []string
	undo := func() {
		if data, err := os.OpenRoot(dataDir); err == nil {
			defer data.Close()
			for _, dir := range slices.Backward(made) {
				_ = data.Remove(dir) // only when empty
			}
		}
	}
	defer func() {
		if err != nil {
			undo()
		}
	}()

	if err := data.MkdirAll("projects", 0o700); err != nil {
		return nil, &loadError{errFolder.Error(), err}
	}
	root := filepath.Join("projects", id)
	keys, secrets := filepath.Join(root, "ssh", "keys"), filepath.Join(root, "secrets")
	for _, dir := range []string{root, filepath.Join(root, "log-skills"), filepath.Join(root, "plugins"), filepath.Dir(keys), keys, secrets} {
		err := data.Mkdir(dir, 0o700)
		if err == nil {
			made = append(made, dir)
		} else if errors.Is(err, fs.ErrExist) && dir == root && !adopt {
			return nil, ErrFolderExists
		} else if !errors.Is(err, fs.ErrExist) {
			return nil, &loadError{errFolder.Error(), err}
		}
		if st, err := data.Lstat(dir); err != nil || !st.IsDir() {
			return nil, &loadError{lang.T("something in the project folder, or in its place, is not a folder, so it cannot be adopted", "a projekt mappájában vagy helyén nem mappa van, ezért nem vehető fel"), err}
		}
		if err := restrict(data, dir, 0o700); err != nil {
			return nil, err
		}
	}

	for _, name := range []string{keys, secrets} {
		if err := restrictFiles(data, name); err != nil {
			return nil, err
		}
	}
	return undo, nil
}

// restrictFiles restricts what is in the folder to the owner.
func restrictFiles(data *os.Root, name string) error {
	dir, err := data.OpenRoot(name)
	if err != nil {
		return &loadError{errFolder.Error(), err}
	}
	defer dir.Close()
	return fs.WalkDir(dir.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return &loadError{errFolder.Error(), err}
		case d.IsDir():
			return restrict(dir, path, 0o700)
		case d.Type().IsRegular():
			return restrict(dir, path, 0o600)
		}
		return nil
	})
}

func restrict(dir *os.Root, path string, mode fs.FileMode) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	if err := dir.Chmod(path, mode); err != nil {
		return &loadError{errFolder.Error(), err}
	}
	return nil
}

// removeFolder removes the project's folder and its ssh control sockets, so
// that a later project of the same id cannot use a connection of this one.
func removeFolder(dataDir string, p Paths) error {
	if _, unlock, err := p.lock(); err == nil {
		defer unlock()
	}
	if dir := p.MuxDir(); logs.PrepareMuxDir(dir) == dir {
		_ = os.RemoveAll(dir)
	}
	data, err := os.OpenRoot(dataDir)
	if err == nil {
		defer data.Close()
		err = data.RemoveAll(filepath.Join("projects", filepath.Base(p.Root)))
	}
	if err != nil {
		return &loadError{lang.T("the project was deleted, but its folder could not be removed completely", "a projekt törölve lett, de a mappája nem távolítható el teljesen"), err}
	}
	return nil
}
