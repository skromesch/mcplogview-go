package project

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/pluginmgr"
)

// The files that an installation replaced are kept once per plugin, in
// plugin-previous/<name>/files, where no plugin is loaded from. entry.json
// beside them tells where they were from.
const (
	previousDir   = "plugin-previous"
	previousFiles = "files"
	previousEntry = "entry.json"
	previousStage = ".new-"
	// earlierPrefix, the plugin's name, a dot and a random text is a version that
	// another one takes the place of, and gonePrefix one that is being deleted.
	earlierPrefix = ".was-"
	gonePrefix    = ".gone-"
)

// reporter writes to the hub's log what an operation had to leave behind. The
// zero value writes nothing.
type reporter func(msg string, err error)

func (r reporter) report(msg string, err error) {
	if r != nil {
		r(msg, err)
	}
}

var errPrevious = &loadError{lang.T("the previous version cannot be used", "az előző változat nem használható"), ErrStorage}

// PreviousPlugin is the version before the last installation.
type PreviousPlugin struct {
	// ID is another one each time a version is kept, so that nobody restores
	// what they have not seen.
	ID string `json:"id"`
	// Entry is zero for files that were copied by hand. Its Commit and SHA256
	// are safe to show.
	Entry pluginmgr.LockEntry `json:"entry"`
	// Name is the plugin's, for the repair after a crash.
	Name string `json:"name,omitempty"`
}

// PluginFiles is what is on the disk of one plugin.
type PluginFiles struct {
	Any      bool                // there is something to load
	ByHand   bool                // and no installation has put it there
	Entry    pluginmgr.LockEntry // of the installed files, as from InstalledPlugins
	Previous *PreviousPlugin     // nil without one
}

// FilesOfPlugin looks at the files of one plugin. name need not be checked.
func FilesOfPlugin(p Paths, name string) (f PluginFiles, err error) {
	if (config.PluginRef{Name: name}).Validate() != nil {
		return f, nil
	}
	installed, err := InstalledPlugins(p)
	if err != nil {
		return f, err
	}
	p, unlock, err := p.lock()
	if err != nil {
		return f, err
	}
	defer unlock()
	dir, err := p.openPlugins(false)
	if err == nil {
		defer dir.Close()
		for _, file := range []string{name + ".lua", filepath.Join(name, "init.lua")} {
			if st, err := dir.Stat(file); err == nil && st.Mode().IsRegular() {
				f.Any = true
			}
		}
		if st, err := dir.Lstat(name); err == nil && st.IsDir() {
			var ours bool
			f.Entry, ours = installed[name]
			f.ByHand = !ours
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return f, err
	}
	root, err := os.OpenRoot(p.Root)
	if err != nil {
		return f, storageError(errProject, err)
	}
	defer root.Close()
	if prev, err := readPrevious(root, name); err == nil {
		f.Previous = &prev
	}
	return f, nil
}

// readPrevious follows no link.
func readPrevious(root *os.Root, name string) (prev PreviousPlugin, err error) {
	place := path.Join(previousDir, name)
	for _, d := range []string{previousDir, place, path.Join(place, previousFiles)} {
		if st, err := root.Lstat(d); err != nil {
			return prev, err
		} else if !st.IsDir() {
			return prev, errPrevious
		}
	}
	return readPreviousEntry(root, path.Join(place, previousEntry))
}

func readPreviousEntry(root *os.Root, file string) (prev PreviousPlugin, err error) {
	if st, err := root.Lstat(file); err != nil {
		return prev, err
	} else if !st.Mode().IsRegular() || st.Size() > maxBlockFile {
		return prev, errPrevious
	}
	data, err := root.ReadFile(file)
	if err != nil {
		return prev, err
	}
	if json.Unmarshal(data, &prev) != nil || prev.ID == "" {
		return prev, errPrevious
	}
	prev.ID = showID(prev.ID)
	prev.Entry.Commit, prev.Entry.SHA256 = showID(prev.Entry.Commit), showID(prev.Entry.SHA256)
	return prev, nil
}

// previousPlace is a place that is ready to take files as the previous version
// of a plugin.
type previousPlace struct {
	root, dir   *os.Root // the project's folder, and previousDir in it
	stage, name string
	earlier     string // what take replaced; close removes it
	only        bool   // the stage has the only copy of files, so close leaves it
	log         reporter
}

// previousPlace makes the place before anything is moved. p has a resolved Root,
// and the caller holds the project's lock.
func (p Paths) previousPlace(name string, entry pluginmgr.LockEntry, log reporter) (k *previousPlace, err error) {
	k = &previousPlace{stage: previousStage + rand.Text(), name: name, log: log}
	if k.root, err = os.OpenRoot(p.Root); err != nil {
		return nil, err
	}
	if k.dir, err = openDir(k.root, previousDir, true); err != nil {
		k.root.Close()
		return nil, err
	}
	data, err := json.Marshal(PreviousPlugin{rand.Text(), entry, name})
	if err == nil {
		err = k.dir.Mkdir(k.stage, 0o700)
	}
	if err == nil {
		err = createFile(k.dir, filepath.Join(k.stage, previousEntry), data)
	}
	if err != nil {
		k.close()
		return nil, err
	}
	return k, nil
}

func (k *previousPlace) close() {
	if !k.only {
		_ = k.dir.RemoveAll(k.stage)
	}
	if k.earlier != "" {
		discardPrevious(k.dir, k.earlier)
	}
	k.dir.Close()
	k.root.Close()
}

// discardPrevious removes a folder of previousDir. What stays has a name that
// the next repair tries again and never takes for a version.
func discardPrevious(dir *os.Root, name string) {
	gone := gonePrefix + rand.Text()
	if dir.Rename(name, gone) == nil {
		_ = dir.RemoveAll(gone)
	}
}

// putBack returns files from the stage to the plugins folder.
func (k *previousPlace) putBack(stage, plugins string) {
	if err := k.root.Rename(stage, plugins); err != nil {
		k.only = true
		k.log.report("the files of the plugin "+k.name+" could not be put back and stay in "+previousDir+"/"+k.stage, err)
	}
}

// take makes the folder old of the plugins folder the previous version, in
// place of an earlier one. undo reverts that; it is only good until close. After
// an error nothing has changed.
func (k *previousPlace) take(old string) (undo func(), err error) {
	from, to := filepath.Join("plugins", old), filepath.Join(previousDir, k.stage, previousFiles)
	if err := k.root.Rename(from, to); err != nil {
		return nil, err
	}
	earlier := earlierPrefix + k.name + "." + rand.Text()
	if err = k.dir.Rename(k.name, earlier); errors.Is(err, fs.ErrNotExist) {
		earlier, err = "", nil
	}
	if err == nil {
		if err = k.dir.Rename(k.stage, k.name); err != nil && earlier != "" {
			_ = k.dir.Rename(earlier, k.name)
		}
	}
	if err != nil {
		k.putBack(to, from)
		return nil, err
	}
	k.earlier = earlier
	return func() {
		_ = k.dir.Rename(k.name, k.stage)
		if k.earlier != "" {
			_ = k.dir.Rename(k.earlier, k.name)
			k.earlier = ""
		}
		k.putBack(to, from)
	}, nil
}

// repairPrevious ends what a crash interrupted in previousDir, or in a restore,
// so that no complete version is lost. It returns the stages in dir, the plugins
// folder, that still have the only copy of one. p has a resolved Root.
func (p Paths) repairPrevious(dir *os.Root, log reporter) (held []string) {
	root, err := os.OpenRoot(p.Root)
	if err != nil {
		return nil
	}
	defer root.Close()
	kept, err := openDir(root, previousDir, false)
	if err != nil {
		return nil
	}
	defer kept.Close()
	isDir := func(dir *os.Root, name string) bool {
		st, err := dir.Lstat(name)
		return err == nil && st.IsDir()
	}
	entries, _ := fs.ReadDir(kept.FS(), ".")

	// Files that were kept, but are not in their place yet: newer than what is there.
	for _, e := range entries {
		stage := e.Name()
		if !strings.HasPrefix(stage, previousStage) {
			continue
		}
		if !isDir(kept, filepath.Join(stage, previousFiles)) {
			_ = kept.RemoveAll(stage)
			continue
		}
		prev, err := readPreviousEntry(kept, filepath.Join(stage, previousEntry))
		if err == nil {
			err = (config.PluginRef{Name: prev.Name}).Validate()
		}
		if err == nil {
			discardPrevious(kept, prev.Name)
			err = kept.Rename(stage, prev.Name)
		}
		if err != nil {
			log.report("files of a plugin stay in "+previousDir+"/"+stage, err)
		}
	}
	for _, e := range entries {
		if rest, ok := strings.CutPrefix(e.Name(), earlierPrefix); ok {
			name, _, _ := strings.Cut(rest, ".")
			if _, err := kept.Lstat(name); (config.PluginRef{Name: name}).Validate() != nil || !errors.Is(err, fs.ErrNotExist) || kept.Rename(e.Name(), name) != nil {
				discardPrevious(kept, e.Name())
			}
		} else if strings.HasPrefix(e.Name(), gonePrefix) {
			_ = kept.RemoveAll(e.Name())
		}
	}

	// A restore moves the files into a stage first. Only one runs at a time, so
	// they belong to the version that has none.
	var without []string
	entries, _ = fs.ReadDir(kept.FS(), ".")
	for _, e := range entries {
		if (config.PluginRef{Name: e.Name()}).Validate() == nil && isDir(kept, e.Name()) && !isDir(kept, filepath.Join(e.Name(), previousFiles)) {
			without = append(without, e.Name())
		}
	}
	stages, _ := fs.ReadDir(dir.FS(), ".")
	for _, e := range stages {
		if !pluginmgr.IsStage(e.Name()) || !onlyFiles(dir, e.Name()) || len(without) == 0 {
			continue
		}
		err := errors.New("more than one plugin could have had them")
		if len(without) == 1 {
			_ = dir.Remove(filepath.Join(e.Name(), previousFiles, pluginEntryFile))
			err = root.Rename(filepath.Join("plugins", e.Name(), previousFiles), filepath.Join(previousDir, without[0], previousFiles))
		}
		if err != nil {
			held = append(held, e.Name())
			log.report("the previous files of a plugin stay in plugins/"+e.Name(), err)
			continue
		}
		_ = dir.Remove(e.Name())
		without = nil
	}
	return held
}

// onlyFiles reports whether the stage is one of a restore: with nothing but the
// folder previousFiles.
func onlyFiles(dir *os.Root, stage string) bool {
	in, err := fs.ReadDir(dir.FS(), stage)
	return err == nil && len(in) == 1 && in[0].Name() == previousFiles && in[0].IsDir()
}

// PluginRestore asks for the previous version of the plugin Name. ID is that of
// the version the caller has seen. Try and Allowed are as in PluginInstall.
type PluginRestore struct {
	Name, ID string
	Try      func(ctx context.Context, dir string) error
	Allowed  func() error
	Log      func(msg string, err error) // may be nil
}

// RestorePlugin swaps the plugin's files with the previous version. It gives
// ErrConflict when that is not the one with the ID.
func RestorePlugin(ctx context.Context, p Paths, in PluginRestore) (pluginmgr.LockEntry, error) {
	none := pluginmgr.LockEntry{}
	if (config.PluginRef{Name: in.Name}).Validate() != nil {
		return none, errPluginDir
	}
	place := filepath.Join(previousDir, in.Name, previousFiles)
	// find checks that the version is there and may take the place.
	find := func(p Paths, root *os.Root) (*os.Root, PreviousPlugin, error) {
		prev, err := readPrevious(root, in.Name)
		if errors.Is(err, fs.ErrNotExist) || err == nil && prev.ID != in.ID {
			return nil, prev, ErrConflict
		}
		if err != nil {
			return nil, prev, storageError(errPrevious, err)
		}
		files, err := openDir(root, previousDir, false)
		if err != nil {
			return nil, prev, storageError(errPrevious, err)
		}
		defer files.Close()
		if err := checkPluginFiles(files, filepath.Join(in.Name, previousFiles)); err != nil {
			return nil, prev, err
		}
		dir, err := p.openPlugins(true)
		if err != nil {
			return nil, prev, err
		}
		p.repair(dir, in.Log)
		if err := pluginPlace(dir, in.Name, true); err != nil {
			dir.Close()
			return nil, prev, err
		}
		return dir, prev, nil
	}

	real, unlock, err := p.lock()
	if err != nil {
		return none, err
	}
	root, err := os.OpenRoot(real.Root)
	if err != nil {
		unlock()
		return none, storageError(errProject, err)
	}
	defer root.Close()
	dir, _, err := find(real, root)
	unlock()
	if err != nil {
		return none, err
	}
	dir.Close()
	if err := in.Try(ctx, filepath.Join(real.Root, place)); err != nil {
		return none, err
	}

	real, unlock, err = p.lock()
	if err != nil {
		return none, err
	}
	defer unlock()
	if err := in.Allowed(); err != nil {
		return none, err
	}
	if err := ctx.Err(); err != nil {
		return none, err
	}
	dir, prev, err := find(real, root)
	if err != nil {
		return none, err
	}
	defer dir.Close()
	stage, err := pluginmgr.NewStage(dir)
	if err != nil {
		return none, storageError(errPluginStore, err)
	}
	only := false // the stage has the only copy
	defer func() {
		if !only {
			_ = dir.RemoveAll(stage)
		}
	}()
	files := filepath.Join("plugins", stage, previousFiles)
	if err := root.Rename(place, files); err != nil {
		return none, storageError(errPluginStore, err)
	}
	if err := real.exchange(dir, filepath.Join(stage, previousFiles), in.Name, prev.Entry, in.Log); err != nil {
		if back := root.Rename(files, place); back != nil {
			only = true
			reporter(in.Log).report("the previous files of the plugin "+in.Name+" could not be put back and stay in plugins/"+stage, back)
		}
		return none, err
	}
	if _, err := root.Lstat(place); errors.Is(err, fs.ErrNotExist) { // there was nothing to swap with
		_ = root.RemoveAll(filepath.Join(previousDir, in.Name))
	}
	return prev.Entry, nil
}
