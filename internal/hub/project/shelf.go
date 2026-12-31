package project

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/pluginmgr"
)

const (
	shelfRead  = time.Minute // for reading one plugin in the background
	shelfReads = 2           // at the same time
	maxShelf   = 1000        // plugins that are remembered
)

// Shelf is the folder of the server that plugins can be installed from
// (HUB_PLUGIN_DIR). It holds <name>.zip or <name>/ for the plugin <name>.
type Shelf struct {
	dir   string
	slots chan struct{}

	read func(ctx context.Context, name, dir string) (pluginmgr.LockEntry, error)

	mu      sync.Mutex
	getting map[string]bool // projects that a Get reads for, also after it gave up
	known   map[string]shelved
	busy    map[string]chan struct{} // closed when the look at the plugin ends
	names   []string                 // see Names
	listing chan struct{}            // closed when the reading of the names ends; nil: none runs
}

type shelved struct {
	stamp string
	state ShelfPlugin
}

// ShelfPlugin is what the folder has for one plugin.
type ShelfPlugin struct {
	There  bool
	Digest string // of the files, if they can be installed
	Error  string // why not; without paths of the server
	// Pending means that nothing is known yet.
	Pending bool
}

// NewShelf returns the shelf in dir. With "" it is empty and off.
func NewShelf(dir string) *Shelf {
	s := &Shelf{dir: dir, getting: map[string]bool{}, slots: make(chan struct{}, shelfReads), known: map[string]shelved{}, busy: map[string]chan struct{}{}}
	s.read = s.get
	return s
}

// On reports whether there is such a folder.
func (s *Shelf) On() bool { return s.dir != "" }

// Look tells what the folder has for each of the plugins. Files are read only
// after their size or time changed, and in the background: when that takes
// longer than wait, the answer is what was known before, or Pending.
func (s *Shelf) Look(names []string, wait time.Duration) map[string]ShelfPlugin {
	out := map[string]ShelfPlugin{}
	if !s.On() {
		return out
	}
	var ends []chan struct{}
	s.mu.Lock()
	for _, name := range names {
		if (config.PluginRef{Name: name}).Validate() != nil {
			continue
		}
		out[name] = ShelfPlugin{Pending: true}
		end := s.busy[name]
		if end == nil {
			end = make(chan struct{})
			s.busy[name] = end
			go s.refresh(name, end)
		}
		ends = append(ends, end)
	}
	s.mu.Unlock()

	late := time.NewTimer(wait)
	defer late.Stop()
wait:
	for _, end := range ends {
		select {
		case <-end:
		case <-late.C:
			break wait
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for name := range out {
		if k, ok := s.known[name]; ok {
			out[name] = k.state
		}
	}
	return out
}

// Names returns the plugins that the folder has something for, sorted. As Look it
// answers with what was known before when the folder takes longer than wait.
func (s *Shelf) Names(wait time.Duration) []string {
	if !s.On() {
		return nil
	}
	s.mu.Lock()
	end := s.listing
	if end == nil {
		end = make(chan struct{})
		s.listing = end
		go func() {
			names := s.list()
			s.mu.Lock()
			defer s.mu.Unlock()
			s.names, s.listing = names, nil
			close(end)
		}()
	}
	s.mu.Unlock()
	late := time.NewTimer(wait)
	defer late.Stop()
	select {
	case <-end:
	case <-late.C:
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.names
}

func (s *Shelf) list() (names []string) {
	dir, err := os.Open(s.dir)
	if err != nil {
		return nil
	}
	defer dir.Close()
	entries, _ := dir.ReadDir(maxShelf)
	for _, e := range entries {
		name, zipped := strings.CutSuffix(e.Name(), ".zip")
		if zipped != e.IsDir() && (config.PluginRef{Name: name}).Validate() == nil {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

func (s *Shelf) refresh(name string, end chan struct{}) {
	s.slots <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), shelfRead)
	defer func() {
		cancel()
		<-s.slots
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.busy, name)
		close(end)
	}()
	s.mu.Lock()
	was := s.known[name]
	s.mu.Unlock()

	now := shelved{}
	src, stamp, err := s.open(ctx, name)
	if err == nil {
		defer src.Close()
		if stamp == was.stamp {
			return
		}
		now.stamp, now.state.There = stamp, true
		now.state.Digest, err = src.Digest(ctx)
	}
	switch {
	case errors.Is(err, errNotOnShelf):
	case err != nil:
		now.state = ShelfPlugin{There: true, Error: ExplainPluginFiles(err).Error()}
		if errors.Is(err, pluginmgr.ErrChanged) || ctx.Err() != nil {
			now.stamp = "" // look again next time
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.known) >= maxShelf {
		clear(s.known)
	}
	s.known[name] = now
}

var (
	errNotOnShelf = errors.New(lang.T("the server's plugin folder has no plugin with this name", "a szerver pluginmappájában nincs ilyen nevű plugin"))
	errShelf      = &loadError{lang.T("the server's plugin folder cannot be read", "a szerver pluginmappája nem olvasható"), ErrStorage}
	errShelfBusy  = errors.New(lang.T("the hub is still reading the server's plugin folder for the previous installation, and the folder does not answer; try again later", "a hub még az előző telepítéshez olvassa a szerver pluginmappáját, amely nem válaszol; próbáld újra később"))
	errTwice      = errors.New(lang.T("the server's plugin folder has both a zip and a folder with this name; one of them has to be removed from there", "a szerver pluginmappájában ugyanazzal a névvel zip és mappa is van; az egyiket el kell onnan venni"))
)

// open opens what there is for the plugin. The caller has checked the name.
func (s *Shelf) open(ctx context.Context, name string) (src *pluginmgr.Source, stamp string, err error) {
	if !s.On() {
		return nil, "", errNotOnShelf
	}
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return nil, "", storageError(errShelf, err)
	}
	defer root.Close()
	found := ""
	for _, file := range []string{name + ".zip", name} {
		if _, err := root.Lstat(file); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, "", storageError(errShelf, err)
		}
		if found != "" {
			return nil, "", errTwice
		}
		found = file
	}
	if found == "" {
		return nil, "", errNotOnShelf
	}
	if src, err = pluginmgr.OpenSource(root, found); err != nil {
		return nil, "", err
	}
	if stamp, err = src.Stamp(ctx); err != nil {
		src.Close()
		return nil, "", err
	}
	return src, stamp, nil
}

// Get puts the files for the plugin that are there now into an empty folder. It
// gives up when ctx ends, also while the server's folder does not answer; the
// next one for the project then has to wait for that. The error is for
// ExplainPluginFiles.
func (s *Shelf) Get(ctx context.Context, project, name, dir string) (pluginmgr.LockEntry, error) {
	s.mu.Lock()
	if s.getting[project] {
		s.mu.Unlock()
		return pluginmgr.LockEntry{}, errShelfBusy
	}
	s.getting[project] = true
	s.mu.Unlock()
	type result struct {
		entry pluginmgr.LockEntry
		err   error
	}
	end := make(chan result, 1)
	go func() {
		entry, err := s.read(ctx, name, dir)
		s.mu.Lock()
		delete(s.getting, project)
		s.mu.Unlock()
		end <- result{entry, err}
	}()
	select {
	case r := <-end:
		return r.entry, r.err
	case <-ctx.Done():
		return pluginmgr.LockEntry{}, ctx.Err()
	}
}

func (s *Shelf) get(ctx context.Context, name, dir string) (pluginmgr.LockEntry, error) {
	if (config.PluginRef{Name: name}).Validate() != nil {
		return pluginmgr.LockEntry{}, errNotOnShelf
	}
	src, _, err := s.open(ctx, name)
	if err != nil {
		return pluginmgr.LockEntry{}, err
	}
	defer src.Close()
	return installFrom(ctx, src, dir, "folder")
}

// CheckPluginZip reads an uploaded zip file and reports whether UnpackPlugin could
// take it. The error is safe to show.
func CheckPluginZip(ctx context.Context, zip io.ReaderAt, size int64) error {
	src, err := pluginmgr.ZipSource(zip, size)
	if err == nil {
		_, err = src.Digest(ctx)
	}
	if err != nil {
		return ExplainPluginFiles(err)
	}
	return nil
}

// UnpackPlugin puts the files of an uploaded zip file into an empty folder. The
// error is for ExplainPluginFiles.
func UnpackPlugin(ctx context.Context, zip io.ReaderAt, size int64, dir string) (pluginmgr.LockEntry, error) {
	src, err := pluginmgr.ZipSource(zip, size)
	if err != nil {
		return pluginmgr.LockEntry{}, err
	}
	return installFrom(ctx, src, dir, "upload")
}

func installFrom(ctx context.Context, src *pluginmgr.Source, dir, from string) (pluginmgr.LockEntry, error) {
	dest, err := os.OpenRoot(dir)
	if err != nil {
		return pluginmgr.LockEntry{}, storageError(errPluginStore, err)
	}
	defer dest.Close()
	digest, err := src.Install(ctx, dest)
	if err != nil {
		return pluginmgr.LockEntry{}, err
	}
	return pluginmgr.LockEntry{SHA256: digest, From: from}, nil
}

// ExplainPluginFiles turns an error about the files of a folder or zip file
// into one that is safe to show. It names the entry at fault.
func ExplainPluginFiles(err error) error {
	var own *loadError
	if errors.As(err, &own) || errors.Is(err, errNotOnShelf) || errors.Is(err, errShelfBusy) || errors.Is(err, errTwice) {
		return err
	}
	at := ""
	if name := showID(pluginmgr.EntryOf(err)); name != "" {
		at = lang.T(": “", ": „") + name + lang.T("”", "”")
	}
	for _, k := range []struct {
		kind error
		msg  string
		more bool
	}{
		{pluginmgr.ErrNoPlugin, lang.T("There is no init.lua at the top level or in the only folder there, so this is not a plugin.", "Nincs init.lua sem a legfelső szinten, sem az ott lévő egyetlen mappában, ezért ez nem plugin."), false},
		{pluginmgr.ErrTooLarge, lang.T("The plugin is too large or has too many files.", "A plugin túl nagy, vagy túl sok fájl van benne."), false},
		{pluginmgr.ErrName, lang.T("It has a file name that is not allowed", "Nem megengedett fájlnév van benne"), true},
		{pluginmgr.ErrLink, lang.T("It has a link or a special file, so it cannot be installed", "Link vagy különleges fájl van benne, ezért nem telepíthető"), true},
		{pluginmgr.ErrDuplicate, lang.T("The names of two files or folders clash (upper and lower case and the encoding of accents do not count as a difference)", "Két fájl vagy mappa neve ütközik (a kis- és nagybetű, valamint az ékezetek kódolása nem számít különbségnek)"), true},
		{pluginmgr.ErrEncrypted, lang.T("It has a password-protected file, so it cannot be installed", "Jelszóval védett fájl van benne, ezért nem telepíthető"), true},
		{pluginmgr.ErrZip, lang.T("This is not a readable zip file, or it is damaged.", "Ez nem olvasható zip fájl, vagy sérült."), false},
		{pluginmgr.ErrChanged, lang.T("The files changed while they were read. Try again.", "A fájlok olvasás közben megváltoztak. Próbáld újra."), false},
	} {
		if errors.Is(err, k.kind) {
			msg := k.msg
			if k.more {
				msg += at + "."
			}
			return &loadError{msg, k.kind}
		}
	}
	return &loadError{lang.T("the plugin's files cannot be read", "a plugin fájljai nem olvashatók"), errors.Join(ErrStorage, err)}
}
