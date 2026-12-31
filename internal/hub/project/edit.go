package project

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"sync"

	"github.com/skromesch/mcplogview-go/internal/configure"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
)

// ErrConflict means that the config file is not the one the caller has seen.
var ErrConflict = errors.New(lang.T("mcplogview.json has changed in the meantime", "a mcplogview.json időközben megváltozott"))

var errProject = &loadError{lang.T("the project folder is not available", "a projekt mappája nem érhető el"), ErrStorage}

// rootMutexes has one *sync.Mutex per resolved project root.
var rootMutexes sync.Map

func rootMutex(realRoot string) *sync.Mutex {
	mu, _ := rootMutexes.LoadOrStore(realRoot, new(sync.Mutex))
	return mu.(*sync.Mutex)
}

// lock serializes everything that writes into the project folder, whichever
// way Paths spells it. It returns the same folder with a resolved Root.
func (p Paths) lock() (real Paths, unlock func(), err error) {
	root, err := p.realRoot()
	if err != nil {
		return Paths{}, nil, &loadError{errProject.Error(), errors.Join(ErrStorage, err)}
	}
	mu := rootMutex(root)
	mu.Lock()
	// The project may have been deleted meanwhile; saving would bring its
	// folder back.
	if _, err := os.Lstat(root); err != nil {
		mu.Unlock()
		return Paths{}, nil, &loadError{errProject.Error(), errors.Join(ErrStorage, err)}
	}
	return Paths{Root: root}, mu.Unlock, nil
}

// Edit opens the project's config file, lets fn change it and saves it. digest
// is the File.Digest the caller's change is based on ("" for no file yet); when
// the file differs, the error is ErrConflict and nothing is written, just as
// when fn fails. The saved file is for the owner only (0600). For a further edit open the file again to get its new digest.
//
// Edits through the hub exclude each other. A change made on disk by hand is
// noticed until right before the write; one that lands between that last check
// and the rename, a moment later, is overwritten.
//
// fn runs under the project's lock: it must not call Edit or the functions for
// keys and host keys. Its error is returned as it is. The other errors are
// safe to show.
func Edit(p Paths, digest string, fn func(*configure.File) error) error {
	p, unlock, err := p.lock()
	if err != nil {
		return err
	}
	defer unlock()

	path := p.Config()
	// Saving would replace a link; reading through one could show a file from
	// outside the project.
	st, err := os.Lstat(path)
	if err == nil && !st.Mode().IsRegular() {
		return errors.New(lang.T("mcplogview.json is not a regular file, so it cannot be edited", "a mcplogview.json nem közönséges fájl, ezért nem szerkeszthető"))
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return &loadError{lang.T("mcplogview.json cannot be read", "a mcplogview.json nem olvasható"), err}
	}
	// Compare first: a broken file that changed is a conflict, too.
	data, err := readUnchanged(path, digest)
	if err != nil {
		return err
	}
	// configure takes an empty file for an empty config. It is more likely a
	// damaged one, whose sources would be gone for good after a save.
	if digest != "" && len(bytes.TrimSpace(data)) == 0 {
		return errors.New(lang.T("mcplogview.json is empty, probably damaged, so it cannot be edited; a system administrator has to restore it from a backup or delete the file", "a mcplogview.json üres, valószínűleg megsérült, ezért nem szerkeszthető; egy rendszeradmin állítsa vissza mentésből, vagy törölje a fájlt"))
	}
	// configure takes null for an object and fails when saving it.
	if len(data) > 0 && !isObject(data) {
		return errors.New(lang.T("mcplogview.json is not a JSON object, so it cannot be edited", "a mcplogview.json nem JSON objektum, ezért nem szerkeszthető"))
	}
	f, err := configure.Open(path)
	if err != nil {
		return &loadError{lang.T("mcplogview.json is invalid, so it cannot be edited", "a mcplogview.json hibás, ezért nem szerkeszthető"), err}
	}
	if f.Digest() != digest {
		return ErrConflict
	}
	if err := fn(f); err != nil {
		return err
	}
	if _, err := readUnchanged(path, digest); err != nil {
		return err
	}
	f.Path = path
	f.FileMode = 0o600
	f.ReplaceLink = true // never write outside the project
	beforeSave()
	if err := f.Save(); errors.Is(err, configure.ErrChanged) {
		return ErrConflict
	} else if err != nil {
		return &loadError{lang.T("mcplogview.json cannot be saved", "a mcplogview.json nem menthető"), err}
	}
	return nil
}

// beforeSave lets tests change the file after the last look at it.
var beforeSave = func() {}

// readUnchanged reads the file, or nothing when it is missing. The error is
// ErrConflict unless the file has the digest.
func readUnchanged(path, digest string) ([]byte, error) {
	now := ""
	data, err := os.ReadFile(path)
	if err == nil {
		sum := sha256.Sum256(data)
		now = hex.EncodeToString(sum[:])
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, &loadError{lang.T("mcplogview.json cannot be read", "a mcplogview.json nem olvasható"), err}
	}
	if now != digest {
		return nil, ErrConflict
	}
	return data, nil
}
