package project

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

// Create adds a project to the store and makes its folder. An existing folder
// is adopted with its files. The project is served when Create returns, unless
// Status tells otherwise.
func (m *Manager) Create(p store.Project) error { return m.create(p, true) }

// ErrFolderExists is returned by CreateNew when the project's folder, or
// something else in its place, is there already.
var ErrFolderExists = errors.New(lang.T("there is already a folder for this ID on the server", "ehhez az azonosítóhoz már van mappa a szerveren"))

// CreateNew is Create for a project that must not get the files, and keys, of
// an earlier one.
func (m *Manager) CreateNew(p store.Project) error { return m.create(p, false) }

func (m *Manager) create(p store.Project, adopt bool) error {
	if !store.ValidID(p.ID) {
		return errProjectID
	}
	e, end, err := m.begin(p.ID)
	if err != nil {
		return err
	}
	defer end()
	e.work.Lock()
	defer e.work.Unlock()
	if m.ctx.Err() != nil {
		return errClosed
	}
	if _, err := m.st.Project(p.ID); err == nil {
		return store.ErrExists
	} else if !errors.Is(err, store.ErrNotFound) {
		return storeError(err)
	}
	undo, err := prepareFolder(m.dataDir, p.ID, adopt)
	if err != nil {
		return err
	}
	if err := m.st.CreateProject(p); err != nil {
		undo()
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrExists) {
			return err
		}
		return &loadError{lang.T("the project cannot be created", "a projekt nem hozható létre"), err}
	}
	// The project exists now. What goes wrong here is up to the next poll.
	if err := m.sync(e, byRefresh); err != nil {
		m.logger(p.ID).Error("created, but not served yet", err)
	}
	return nil
}

// Delete stops the project and removes it from the store and, with everything
// in it, from the disk. When the store fails, the project stays stopped until
// the store can be read again. When the folder cannot be removed, the project
// is gone and the rest of the folder is unlisted.
func (m *Manager) Delete(id string) error {
	e, end, err := m.begin(id)
	if err != nil {
		return err
	}
	defer end()
	m.mu.Lock()
	m.halt(e)
	m.mu.Unlock()

	e.work.Lock()
	defer e.work.Unlock()
	defer m.unhalt(e)
	m.drain(e)
	if m.ctx.Err() != nil {
		return errClosed
	}
	if err := m.st.DeleteProject(id); errors.Is(err, store.ErrNotFound) {
		return store.ErrNotFound
	} else if err != nil {
		return storeError(err)
	}
	e.good = nil
	m.logs.drop(id)
	m.logger(id).Info("deleted")
	return removeFolder(m.dataDir, m.paths(id))
}

// Unlisted returns the ids of the project folders that are not in the store.
// Create adopts them.
func (m *Manager) Unlisted() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(m.dataDir, "projects")) // sorted
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, &loadError{lang.T("the folder of the projects cannot be read", "a projektek mappája nem olvasható"), err}
	}
	projects, err := m.st.Projects()
	if err != nil {
		return nil, storeError(err)
	}
	var out []string
	for _, ent := range entries {
		id := ent.Name()
		if ent.IsDir() && store.ValidID(id) && !slices.ContainsFunc(projects, func(p store.Project) bool { return p.ID == id }) {
			out = append(out, id)
		}
	}
	return out, nil
}
