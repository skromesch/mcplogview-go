package hubcli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/netip"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/configure"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/settings"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
	"github.com/skromesch/mcplogview-go/internal/pluginmgr"
)

const (
	configName = "mcplogview.json"
	keyFolder  = "ssh/keys/" // as identityFile names a key of the project
	secFolder  = "secrets/"  // the same for tokenFile and caFile of a plugin

	maxConfig = 8 << 20
	maxKnown  = 4 << 20
	maxKey    = 64 << 10
	maxSecret = 1 << 20

	// stagePrefix starts the name of the folder in which an import is put
	// together. No project can have such an id.
	stagePrefix = ".import-"
	// staleStage is the age at which a stage counts as left behind where
	// folders cannot be locked.
	staleStage = 24 * time.Hour
)

// syncFile is replaced by tests.
var syncFile = (*os.File).Sync

type fileList []string

func (l *fileList) String() string     { return strings.Join(*l, ", ") }
func (l *fileList) Set(v string) error { *l = append(*l, v); return nil }

// importer makes a project from the folder of an mcplogview.json. It puts
// everything together in a hidden folder next to the projects, checks it there
// with the rules of the hub, and moves it to its place in one step.
type importer struct {
	dataDir  string
	gitHosts []string
	project  store.Project
	keys     []string
	secrets  []string
	known    string
	skip     bool
	from     string

	stage  project.Paths
	unlock func()          // ends the lock on the stage
	given  map[string]bool // names of the keys that are in the stage
	used   map[string]bool
	// tokens and cas are the secrets in the stage by name, and whether a plugin
	// uses them.
	tokens, cas map[string]bool
	entries     []project.PluginEntry

	problems, warnings, skipped []string
	sources, plugins            int
}

func (im *importer) problem(format string, a ...any) {
	im.problems = append(im.problems, fmt.Sprintf(format, a...))
}

func (im *importer) warn(format string, a ...any) {
	im.warnings = append(im.warnings, fmt.Sprintf(format, a...))
}

func runImport(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("import", flag.ContinueOnError)
	im := importer{given: map[string]bool{}, used: map[string]bool{}, tokens: map[string]bool{}, cas: map[string]bool{}}
	fs.StringVar(&im.project.GroupID, "group", "", "")
	fs.StringVar(&im.project.ID, "id", "", "")
	fs.StringVar(&im.project.Name, "name", "", "")
	fs.Var((*fileList)(&im.keys), "key", "")
	fs.Var((*fileList)(&im.secrets), "secret", "")
	fs.StringVar(&im.known, "known-hosts", "", "")
	fs.BoolVar(&im.skip, "skip-disallowed", false, "")
	if code, ok := parse(fs, args, 1, stderr); !ok {
		return code
	}
	if im.project.GroupID == "" || im.project.ID == "" {
		fmt.Fprintf(stderr, "mcplogview-hub import: --group and --id are required\n\n%s", usage)
		return 2
	}
	if im.project.Name == "" {
		im.project.Name = im.project.ID
	}
	im.from = fs.Arg(0)
	var err error
	if im.gitHosts, err = settings.PluginGitHosts(os.Getenv); err != nil {
		return fail(stderr, err)
	}
	if im.dataDir, err = filepath.Abs(settings.DataDir(os.Getenv)); err != nil {
		return fail(stderr, err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := im.run(ctx); err != nil {
		im.problem("%v", err)
	}
	if len(im.problems) > 0 {
		fmt.Fprintln(stderr, "mcplogview-hub: nothing was imported:")
		printList(stderr, "problem", im.problems)
		printList(stderr, "warning", im.warnings)
		return 1
	}
	fmt.Fprintf(stdout, "imported the project %s into the group %s: %d sources, %d plugins, %d keys\n",
		im.project.ID, im.project.GroupID, im.sources, im.plugins, len(im.given))
	printList(stdout, "left out", im.skipped)
	printList(stdout, "warning", im.warnings)
	return 0
}

func printList(w io.Writer, what string, list []string) {
	for _, l := range list {
		fmt.Fprintf(w, "  %s: %s\n", what, lang.Pick(lang.English, l))
	}
}

// run returns the error that made it stop, if any. The import has succeeded
// only if there are no problems either.
func (im *importer) run(ctx context.Context) error {
	// Opening the database would create it, hiding a wrong HUB_DATA.
	db := filepath.Join(im.dataDir, dbFile)
	switch info, err := os.Stat(db); {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("there is no %s in the data folder (HUB_DATA); start the hub once first", dbFile)
	case err != nil:
		return fmt.Errorf("the hub's database cannot be used: %w", err)
	case !ownFile(info):
		return errors.New("run the import as the user of the hub, which could not read the files otherwise")
	}
	st, err := store.Open(db, time.Now)
	if err != nil {
		return fmt.Errorf("the hub's database cannot be opened: %w", err)
	}
	defer st.Close()
	if err := im.checkPlace(st); err != nil {
		return err
	}

	removeStage, err := im.makeStage()
	if err != nil {
		return fmt.Errorf("the data folder cannot be written: %w", err)
	}
	defer removeStage()
	from, err := os.OpenRoot(im.from)
	if err != nil {
		return fmt.Errorf("the folder to import cannot be opened: %w", err)
	}
	defer from.Close()
	im.takeKeys()
	im.takeSecrets()
	im.takeKnownHosts()
	if err := im.takeConfig(ctx, from); err != nil {
		return err
	}
	if len(im.problems) > 0 {
		return nil
	}
	if ctx.Err() != nil {
		return errors.New("interrupted")
	}
	return im.putInPlace(st)
}

// checkPlace finds what is wrong with the group and the id.
func (im *importer) checkPlace(st *store.Store) error {
	p := im.project
	if !store.ValidName(p.Name) {
		im.problem("the name must have 1 to 200 bytes in one line")
	}
	if _, err := st.Group(p.GroupID); errors.Is(err, store.ErrNotFound) {
		im.problem("there is no group %q", p.GroupID)
	} else if err != nil {
		return fmt.Errorf("the group cannot be read: %w", err)
	}
	if !store.ValidID(p.ID) {
		im.problem("the id %q must have 1 to 63 of a-z, 0-9 and -, and not start with -", p.ID)
		return nil
	}
	if _, err := st.Project(p.ID); err == nil {
		im.problem("there is a project %q already", p.ID)
	} else if !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("the projects cannot be read: %w", err)
	} else if _, err := os.Lstat(im.place()); err == nil {
		im.problem("there is a folder projects/%s in the data folder already, though no project", p.ID)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (im *importer) place() string { return filepath.Join(im.dataDir, "projects", im.project.ID) }

// makeStage makes the folders of a project under another name. The function it
// returns removes them, if they are still there.
func (im *importer) makeStage() (func(), error) {
	projects := filepath.Join(im.dataDir, "projects")
	madeProjects := false
	if err := os.Mkdir(projects, 0o700); err == nil {
		madeProjects = true
	} else if !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	if st, err := os.Lstat(projects); err != nil || !st.IsDir() {
		return nil, errors.Join(err, errors.New("projects is not a folder"))
	}
	if _, err := removeStale(im.dataDir); err != nil {
		im.warn("what an import left that was killed cannot be removed; it may have ssh keys: %v", err)
	}
	if err := im.lockedStage(projects); err != nil {
		return nil, err
	}
	remove := func() {
		os.RemoveAll(im.stage.Root)
		os.Remove(im.stage.MuxDir()) // the rules make it for each folder they check
		im.unlock()
		if madeProjects {
			os.Remove(projects) // only when empty
		}
	}
	for _, dir := range []string{im.stage.Skills(), im.stage.Plugins(), filepath.Dir(im.stage.Keys()), im.stage.Keys()} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			remove()
			return nil, err
		}
	}
	return remove, nil
}

// lockedStage makes the folder of the stage and locks it. The lock tells others
// that this import is running, as the system ends it with the process.
func (im *importer) lockedStage(projects string) error {
	for range 10 {
		im.stage = project.Paths{Root: filepath.Join(projects, stagePrefix+rand.Text())}
		if err := os.Mkdir(im.stage.Root, 0o700); err != nil {
			return err
		}
		unlock, err := lockFolder(im.stage.Root)
		if errors.Is(err, errLocked) || errors.Is(err, fs.ErrNotExist) {
			continue // removeStale of another process has come first
		}
		if err != nil { // no locks on this file system: others go by the age
			unlock = func() {}
		}
		if _, err := os.Lstat(im.stage.Root); err == nil {
			im.unlock = unlock
			return nil
		}
		unlock()
	}
	return errors.New("the folder of the import disappears")
}

var errLocked = errors.New("locked by another process")

// removeStale removes what imports left that were killed, and returns how many
// there were. It has copies of keys. The stage of a running import is locked.
func removeStale(dataDir string) (removed int, err error) {
	data, err := os.OpenRoot(dataDir)
	if err != nil {
		return 0, err
	}
	defer data.Close()
	entries, err := fs.ReadDir(data.FS(), "projects")
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	var errs []error
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), stagePrefix) {
			continue
		}
		path := filepath.Join(dataDir, "projects", e.Name())
		unlock, lockErr := lockFolder(path)
		if errors.Is(lockErr, errLocked) || errors.Is(lockErr, fs.ErrNotExist) {
			continue
		}
		if lockErr != nil {
			if st, err := e.Info(); err != nil || time.Since(st.ModTime()) < staleStage {
				continue
			}
			unlock = func() {}
		}
		if rmErr := data.RemoveAll(filepath.Join("projects", e.Name())); rmErr != nil {
			errs = append(errs, rmErr)
		} else {
			removed++
		}
		os.Remove(project.Paths{Root: path}.MuxDir())
		unlock()
	}
	return removed, errors.Join(append(errs, err)...)
}

// writeFile is os.WriteFile for the owner that also writes the data to disk.
func writeFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, toDisk(f), f.Close())
}

func toDisk(f *os.File) error {
	if err := syncFile(f); err != nil && !errors.Is(err, errors.ErrUnsupported) && !errors.Is(err, syscall.EINVAL) {
		return err
	}
	return nil
}

// syncFolders writes the names in the folder and in all folders below it to
// disk. The files in them have been synced one by one.
func syncFolders(top string) error {
	return filepath.WalkDir(top, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		return syncFolder(path)
	})
}

// readFile reads a regular file that the operator named; a link is refused.
func readFile(path string, limit int64) ([]byte, error) {
	dir, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, errors.New("it cannot be read")
	}
	defer dir.Close()
	return readIn(dir, filepath.Base(path), limit)
}

// readIn reads a regular file of a folder. Its errors name no content.
func readIn(dir *os.Root, name string, limit int64) ([]byte, error) {
	st, err := dir.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, errors.New("it does not exist")
	case err != nil:
		return nil, errors.New("it cannot be read")
	case st.Mode()&fs.ModeSymlink != 0:
		return nil, errors.New("it is a symbolic link, which the import does not follow")
	case !st.Mode().IsRegular():
		return nil, errors.New("it is not a regular file")
	case st.Size() > limit:
		return nil, errors.New("it is too large")
	}
	f, err := dir.Open(name)
	if errors.Is(err, fs.ErrPermission) {
		return nil, fmt.Errorf("the user of this process (uid %d) may not read it", os.Geteuid())
	}
	if err != nil {
		return nil, errors.New("it cannot be read")
	}
	defer f.Close()
	if now, err := f.Stat(); err != nil || !os.SameFile(st, now) {
		return nil, errors.New("it was replaced while it was read")
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, errors.New("it cannot be read")
	}
	if int64(len(data)) > limit {
		return nil, errors.New("it is too large")
	}
	return data, nil
}

func (im *importer) takeKeys() {
	names := map[string]bool{}
	for _, path := range im.keys {
		name := filepath.Base(path)
		if low := strings.ToLower(name); names[low] {
			im.problem("key %q: two keys have this file name", name)
			continue
		} else {
			names[low] = true
		}
		text, err := readFile(path, maxKey)
		if err == nil {
			err = im.addKey(name, text)
		}
		if err != nil {
			im.problem("key %q: %v", name, err)
			continue
		}
		im.given[name] = true
	}
}

// addKey stores a key in the stage. Its errors never quote the key.
func (im *importer) addKey(name string, text []byte) error {
	_, err := project.AddKey(im.stage, name, text)
	if err == nil {
		return nil
	}
	if errors.Is(err, project.ErrStorage) {
		return errors.New("it cannot be written into the data folder")
	}
	if !project.ValidKeyName(name) {
		return errors.New("rename the copy of the file, and change identityFile in the copied " + configName + " to the new name: 1 to 64 letters without accents, digits, dots, hyphens and underscores, starting with a letter or digit")
	}
	_, parseErr := ssh.ParseRawPrivateKey(text)
	if missing := (*ssh.PassphraseMissingError)(nil); errors.As(parseErr, &missing) {
		return errors.New("it has a passphrase, which the hub cannot use")
	}
	return errors.New("it is not a private key that the hub can use (ed25519, ECDSA or RSA in the format of ssh-keygen)")
}

// takeSecrets stores the tokens and certificates for the http capability of
// plugins. What a file is shows in its content.
func (im *importer) takeSecrets() {
	names := map[string]bool{}
	for _, path := range im.secrets {
		name := filepath.Base(path)
		if low := strings.ToLower(name); names[low] {
			im.problem("secret %q: two secrets have this file name", name)
			continue
		} else {
			names[low] = true
		}
		text, err := readFile(path, maxSecret)
		if err == nil && !project.ValidKeyName(name) {
			err = errors.New("rename the copy of the file, and change tokenFile or caFile in the copied " + configName + " to the new name: 1 to 64 letters without accents, digits, dots, hyphens and underscores, starting with a letter or digit")
		}
		if err == nil {
			kind := im.cas
			if err = project.SetCA(im.stage, name, text); err != nil && !errors.Is(err, project.ErrStorage) {
				kind, err = im.tokens, project.SetToken(im.stage, name, text)
			}
			if errors.Is(err, project.ErrStorage) {
				err = errors.New("it cannot be written into the data folder")
			} else if err != nil {
				err = errors.New("it is neither a token (one word of at most 8 KB) nor a PEM certificate")
			} else {
				kind[name] = false
			}
		}
		if err != nil {
			im.problem("secret %q: %v", name, err)
		}
	}
}

func (im *importer) takeKnownHosts() {
	if im.known == "" {
		return
	}
	data, err := readFile(im.known, maxKnown)
	if err == nil && (bytes.Contains(data, []byte("PRIVATE KEY")) || !hasHostKey(data)) {
		err = errors.New("it has no host key")
	}
	if err == nil {
		if data[len(data)-1] != '\n' {
			data = append(data, '\n')
		}
		if writeFile(im.stage.KnownHosts(), data) != nil {
			err = errors.New("it cannot be written into the data folder")
		}
	}
	if err != nil {
		im.problem("known hosts: %v", err)
	}
}

func hasHostKey(data []byte) bool {
	for line := range bytes.Lines(data) {
		if _, _, _, _, _, err := ssh.ParseKnownHosts(line); err == nil {
			return true
		}
	}
	return false
}

// takeConfig brings the config file, the skills and the plugins into the stage.
func (im *importer) takeConfig(ctx context.Context, from *os.Root) error {
	raw, err := readIn(from, configName, maxConfig)
	if err != nil {
		im.problem("%s: %v", configName, err)
		return nil
	}
	top, err := parseObject(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")))
	if err != nil {
		im.problem("%s: %v", configName, err)
		return nil
	}
	skills := "log-skills"
	var dropped []string
	var sources, plugins []json.RawMessage
	seen := map[string]bool{}
	var keep object
	for _, m := range top {
		// The hub reads the keys whatever their case, but edits these only.
		low := strings.ToLower(m.key)
		switch low {
		case "sources", "plugins", "skillsdir", "transport", "logging", "plugindirs":
			if seen[low] {
				im.problem("%s: the key %s is there more than once", configName, low)
				return nil
			}
			seen[low] = true
		}
		var err error
		switch low {
		case "sources":
			err = json.Unmarshal(m.value, &sources)
		case "plugins":
			err = json.Unmarshal(m.value, &plugins)
		case "skillsdir":
			var dir string
			if err = json.Unmarshal(m.value, &dir); dir != "" {
				skills = dir
			}
		case "transport", "logging", "plugindirs": // of no effect here, and may have a token
			dropped = append(dropped, m.key)
		default:
			keep = append(keep, m)
		}
		if err != nil {
			im.problem("%s: the value of %s has the wrong type", configName, low)
			return nil
		}
	}
	if len(dropped) > 0 {
		im.warn("not taken over, as the hub does not use them: %s", strings.Join(dropped, ", "))
	}

	if filepath.IsAbs(skills) {
		if abs, err := filepath.Abs(im.from); err == nil {
			if rel, err := filepath.Rel(abs, skills); err == nil {
				skills = rel
			}
		}
	}
	if skills = filepath.Clean(skills); !filepath.IsLocal(skills) || skills == "." {
		im.problem("skillsDir is not a folder inside the imported one; copy the skills to log-skills and remove skillsDir")
	} else {
		im.copyTree(ctx, from, skills, im.stage.Skills(), "")
	}
	im.copyTree(ctx, from, "plugins", im.stage.Plugins(), pluginmgr.LockFile)
	im.takeEntries(keep, sources, plugins)
	im.takeLock(from)
	return nil
}

// copyTree copies the folder name of from, if there is one, into the folder
// to, except for the file not at its top. Links are never followed.
func (im *importer) copyTree(ctx context.Context, from *os.Root, name, to, not string) {
	name = filepath.ToSlash(name)
	for dir := name; dir != "."; dir = filepath.ToSlash(filepath.Dir(dir)) {
		st, err := from.Lstat(filepath.FromSlash(dir))
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		if err != nil || !st.IsDir() {
			im.problem("%q is not a folder, or it is a link", dir)
			return
		}
	}
	dst, err := os.OpenRoot(to)
	if err != nil {
		im.problem("%q cannot be copied", name)
		return
	}
	defer dst.Close()
	files, size := 0, int64(0)
	_ = fs.WalkDir(from.FS(), name, func(path string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return fs.SkipAll
		}
		if err != nil {
			im.problem("%q cannot be read", path)
			return fs.SkipDir
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(path, name), "/")
		if rel == "" {
			return nil
		}
		if project.SkipCopy(d.Name()) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if rel == not {
			return nil
		}
		if d.IsDir() {
			if dst.Mkdir(filepath.FromSlash(rel), 0o700) != nil {
				im.problem("%q cannot be written into the data folder", path)
				return fs.SkipDir
			}
			return nil
		}
		data, err := readIn(from, filepath.FromSlash(path), project.MaxTreeSize)
		if err != nil {
			im.problem("%q cannot be copied: %v", path, err)
			return nil
		}
		if files, size = files+1, size+int64(len(data)); files > project.MaxTreeFiles || size > project.MaxTreeSize {
			im.problem("%q has more than %d files or %d MB", name, project.MaxTreeFiles, project.MaxTreeSize>>20)
			return fs.SkipAll
		}
		if writeNew(dst, filepath.FromSlash(rel), data) != nil {
			im.problem("%q cannot be written into the data folder", path)
		}
		return nil
	})
}

func writeNew(dir *os.Root, name string, data []byte) error {
	f, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, toDisk(f), f.Close())
}

// takeEntries writes the config file with the sources and plugins that the hub
// allows. The others are problems, or left out with --skip-disallowed.
func (im *importer) takeEntries(rest object, sources, plugins []json.RawMessage) {
	im.checkSecretNames(plugins)
	for i := range sources {
		sources[i] = pointTo(sources[i], im.keyPlace, "identityFile")
	}
	for i := range plugins {
		plugins[i] = pointTo(plugins[i], im.keyPlace, "ssh", "identityFile")
		plugins[i] = pointTo(plugins[i], secretPlace, "http", "tokenFile")
		plugins[i] = pointTo(plugins[i], secretPlace, "http", "caFile")
		plugins[i] = im.checkGit(im.dropPath(plugins[i]))
	}
	if !im.writeConfig(rest, sources, plugins) {
		return
	}
	// Without grants, as a new project has none.
	src, err := project.ReadSources(im.stage, store.Grants{})
	plug, err2 := project.ReadPlugins(im.stage, store.Grants{})
	if err = errors.Join(err, err2); err != nil || len(src.Entries) != len(sources) || len(plug.Entries) != len(plugins) {
		im.problem("%s cannot be used: %v", configName, err)
		return
	}

	im.entries = plug.Entries

	refuse := func(kind, id string, n int, why string) {
		if id == "" {
			id = fmt.Sprintf("number %d, without a usable id", n+1)
		}
		text := fmt.Sprintf("%s %s: %s", kind, id, why)
		if im.skip {
			im.skipped = append(im.skipped, text)
		} else {
			im.problem("%s", text)
		}
	}
	aliases := configure.ListSSHAliases()
	var goodSources, goodPlugins []json.RawMessage
	var short, unknown []string
	known, knownErr := project.ReadKnownHosts(im.stage)
	ids := map[string]bool{}
	for i, e := range src.Entries {
		s := e.Source
		why := ""
		if e.Refused != "" {
			why = im.explainSource(e, ids[s.ID])
		} else if s.Remote() && !strings.Contains(s.Host, ".") && slices.Contains(aliases, s.Host) {
			why = "its host is an alias from the ssh config of a user, which the hub does not read; write the real host, port and user into the source"
		}
		ids[s.ID] = true
		if why != "" {
			refuse("source", e.ID, i, why)
			continue
		}
		goodSources = append(goodSources, sources[i])
		if s.Remote() {
			im.used[filepath.Base(s.IdentityFile)] = true
			if _, err := netip.ParseAddr(s.Host); err != nil && !strings.Contains(s.Host, ".") {
				short = append(short, e.ID)
			}
			if knownErr != nil || len(known.Keys(s.Host, s.Port)) == 0 {
				unknown = append(unknown, e.ID)
			}
		}
	}
	names := map[string]bool{}
	for i, e := range plug.Entries {
		if e.Refused != "" {
			refuse("plugin", e.Name, i, im.explainPlugin(e, names[e.Ref.Name]))
			names[e.Ref.Name] = true
			continue
		}
		names[e.Ref.Name] = true
		goodPlugins = append(goodPlugins, plugins[i])
		if e.Ref.Allows(config.CapSSH) && e.Ref.SSH != nil {
			im.used[filepath.Base(e.Ref.SSH.IdentityFile)] = true
		}
		if e.Ref.Allows(config.CapHTTP) && e.Ref.HTTP != nil {
			if ca := e.Ref.HTTP.CAFile; ca != "" {
				im.cas[baseName(ca)] = true
			}
			token, wants := e.TokenFile()
			if _, given := im.tokens[token]; given {
				im.tokens[token] = true
			} else if wants {
				im.warn("plugin %s: its token was not given, so it cannot read its API; a system administrator sets it on the page of the plugin, or import with --secret and a file named %s", e.Name, token)
			}
		}
		if !hasPlugin(im.stage, e.Ref.Name) {
			im.warn("plugin %s: its files are not in the plugins folder, so it will not run until they are installed", e.Name)
		}
	}
	if len(short) > 0 {
		im.warn("the host of these sources is a short name; if it is an alias from a user's ssh config, the hub cannot find it: %s", strings.Join(short, ", "))
	}
	if len(unknown) > 0 {
		im.warn("the host key of these sources is not known yet; an admin of the project accepts it on the page of the sources (Check): %s", strings.Join(unknown, ", "))
	}
	for name := range im.given {
		if !im.used[name] {
			im.warn("key %q: no imported source or plugin uses it", name)
		}
	}
	for _, kind := range []map[string]bool{im.tokens, im.cas} {
		for name, used := range kind {
			if !used {
				im.warn("secret %q: no imported plugin uses it", name)
			}
		}
	}
	slices.Sort(im.warnings)
	im.sources, im.plugins = len(goodSources), len(goodPlugins)
	if len(im.problems) > 0 || !im.writeConfig(rest, goodSources, goodPlugins) {
		return
	}
	if _, issues, err := project.Load(im.stage, store.Grants{}); err != nil || len(issues) > 0 {
		im.problem("%s would have errors in the hub", configName) // the entries were checked above
	}
}

func (im *importer) writeConfig(rest object, sources, plugins []json.RawMessage) bool {
	list := func(items []json.RawMessage) json.RawMessage {
		b, _ := json.Marshal(append([]json.RawMessage{}, items...)) // they were parsed before
		return b
	}
	b, err := json.MarshalIndent(append(slices.Clone(rest), member{"sources", list(sources)}, member{"plugins", list(plugins)}), "", "  ")
	if err == nil {
		err = writeFile(im.stage.Config(), append(b, '\n'))
	}
	if err != nil {
		im.problem("%s cannot be written into the data folder", configName)
	}
	return err == nil
}

// keyPlace is where a given key is in the project.
func (im *importer) keyPlace(file string) (string, bool) {
	name := baseName(file)
	return keyFolder + name, im.given[name]
}

// secretPlace is the same for a token or certificate, also for one that was not
// given: a token can be set later on the web, under this name.
func secretPlace(file string) (string, bool) {
	name := baseName(file)
	return secFolder + name, project.ValidKeyName(name)
}

// checkSecretNames refuses different files that secretPlace gives the same name:
// the token of one API would go to the other one. It is a problem also with
// --skip-disallowed, as only a person can tell which file was given.
func (im *importer) checkSecretNames(plugins []json.RawMessage) {
	type use struct{ path, plugin, field string }
	seen := map[string]use{}
	for i, raw := range plugins {
		var r config.PluginRef
		if json.Unmarshal(raw, &r) != nil || r.HTTP == nil {
			continue // the rules refuse it
		}
		name := r.Name
		if (config.PluginRef{Name: name}).Validate() != nil {
			name = fmt.Sprintf("number %d", i+1)
		}
		for _, u := range []use{{r.HTTP.TokenFile, name, "tokenFile"}, {r.HTTP.CAFile, name, "caFile"}} {
			file := baseName(u.path)
			if !project.ValidKeyName(file) {
				continue
			}
			u.path = path.Clean(strings.ReplaceAll(u.path, `\`, "/"))
			key := strings.ToLower(file)
			if first, ok := seen[key]; !ok {
				seen[key] = u
			} else if first.path != u.path {
				im.problem("the %s of plugin %s and the %s of plugin %s are different files with the same name %s (upper and lower case count as the same), and the hub keeps them in one folder; rename one of them and change it in the config", first.field, first.plugin, u.field, u.plugin, file)
			}
		}
	}
}

// pointTo changes the file at the path of keys to its place in the project.
func pointTo(raw json.RawMessage, place func(string) (string, bool), path ...string) json.RawMessage {
	obj, err := parseObject(raw)
	if err != nil {
		return raw // the rules refuse it
	}
	for i, m := range obj {
		if !strings.EqualFold(m.key, path[0]) {
			continue
		}
		if len(path) > 1 {
			obj[i].value = pointTo(m.value, place, path[1:]...)
			continue
		}
		var file string
		if json.Unmarshal(m.value, &file) != nil {
			continue
		}
		if to, ok := place(file); ok {
			obj[i].value, _ = json.Marshal(to)
		}
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return b
}

// baseName also takes a path of Windows apart.
func baseName(path string) string { return path[strings.LastIndexAny(path, `/\`)+1:] }

// dropPath leaves out the "path" of a plugin, which is a place on the machine
// of whoever wrote the config. Its files are copied anyway.
func (im *importer) dropPath(raw json.RawMessage) json.RawMessage {
	obj, err := parseObject(raw)
	if err != nil {
		return raw
	}
	var name string
	n := len(obj)
	obj = slices.DeleteFunc(obj, func(m member) bool {
		if strings.EqualFold(m.key, "name") {
			_ = json.Unmarshal(m.value, &name)
		}
		return strings.EqualFold(m.key, "path")
	})
	if len(obj) == n {
		return raw
	}
	im.warn("plugin %.64q: its path was left out, as the hub does not use it; what is in the plugins folder was copied, and new versions are installed on the page of the plugin", name)
	if b, err := json.Marshal(obj); err == nil {
		return b
	}
	return raw
}

// checkGit warns of an address that the hub cannot install the plugin from. One
// that would keep the plugin from running is left out: its files are copied
// anyway. The address itself may have a password, so it is not shown.
func (im *importer) checkGit(raw json.RawMessage) json.RawMessage {
	var r config.PluginRef
	obj, err := parseObject(raw)
	if err != nil || json.Unmarshal(raw, &r) != nil || r.Git == "" {
		return raw
	}
	name := fmt.Sprintf("%.64q", r.Name)
	if _, err := project.CheckPlugin(im.stage, store.Grants{}, config.PluginRef{Name: "x", Git: r.Git}); err != nil {
		im.warn("plugin %s: its git address was left out, as the hub takes only https:// without a password; its files were copied, and new versions have to be copied by hand", name)
		obj = slices.DeleteFunc(obj, func(m member) bool {
			return strings.EqualFold(m.key, "git") || strings.EqualFold(m.key, "ref") || strings.EqualFold(m.key, "subdir")
		})
		if b, err := json.Marshal(obj); err == nil {
			return b
		}
		return raw
	}
	if _, err := project.PluginGitHost(r.Git, im.gitHosts); err != nil {
		im.warn("plugin %s: it cannot be synced from its git address; its files were copied: %v", name, err)
	}
	return raw
}

const (
	whyGrant = "which a system administrator has to allow for the project on the web first; import without it (--skip-disallowed) and add it there"
	whyAlias = "if its host is an alias from the ssh config of a user, write the real host, port, user and key into it, as the hub does not read that file"
)

// explainSource says why the rules refuse a source. The rules have their own
// reasons, for people on the web; the common ones need other words here.
func (im *importer) explainSource(e project.SourceEntry, taken bool) string {
	s := e.Source
	switch {
	case taken && s.ID != "":
		return "an earlier source has the same id"
	case e.ID == "" || s.Label == "":
	case s.Type == config.SourceDocker && !s.Remote() && s.User == "" && s.IdentityFile == "" && s.Port == 0:
		return "it reads a container of this server, " + whyGrant
	case s.Type == config.SourceLocal || s.Type == "":
		return "it reads a file of this server, " + whyGrant
	case !s.Remote():
	case s.User == "":
		return "it has no user; " + whyAlias
	case config.ValidSSHTarget(s.Host, s.User) != nil:
		return "its host or user is not a plain name or address"
	case s.IdentityFile == "":
		return "it has no identityFile; " + whyAlias
	case !im.given[baseName(s.IdentityFile)]:
		return im.explainKey(s.IdentityFile)
	}
	return e.Refused
}

func (im *importer) explainKey(file string) string {
	name := baseName(file)
	why := fmt.Sprintf("its key was not given; add --key with the file %s", name)
	if !project.ValidKeyName(name) {
		why = "its key was not given; its identityFile is no file name that the hub accepts: rename the copy of the file, change identityFile to match, and add --key with the new name"
	}
	if strings.HasPrefix(file, "~") {
		why += " (the hub does not know the home folder that ~ stands for)"
	}
	return why
}

func (im *importer) explainPlugin(e project.PluginEntry, taken bool) string {
	r := e.Ref
	switch {
	case taken && r.Name != "":
		return "an earlier plugin has the same name"
	case r.Allows(config.CapSSH) && r.SSH != nil && r.SSH.IdentityFile == "":
		return "its ssh block has no identityFile"
	case r.Allows(config.CapSSH) && r.SSH != nil && !im.given[baseName(r.SSH.IdentityFile)]:
		return im.explainKey(r.SSH.IdentityFile)
	case r.Allows(config.CapHTTP) && r.HTTP != nil && !validSecret(r.HTTP.TokenFile), r.Allows(config.CapHTTP) && r.HTTP != nil && !validSecret(r.HTTP.CAFile):
		return "its tokenFile or caFile is no file name that the hub accepts: rename the copy of the file, change the name in the config to match, and add --secret with the new name"
	case r.Allows(config.CapHTTP) && r.HTTP != nil && r.HTTP.TokenFile != "" && im.namedAsCA(r.HTTP.TokenFile):
		return "its tokenFile is also a caFile; the token and the certificate must be two files"
	case r.Allows(config.CapHTTP) && r.HTTP != nil && r.HTTP.CAFile != "" && !im.hasCA(r.HTTP.CAFile):
		return fmt.Sprintf("its caFile was not given; add --secret with the PEM file %s", baseName(r.HTTP.CAFile))
	case r.Allows(config.CapFS) && r.FS != nil && len(r.FS.Roots) > 0:
		return "it reads folders of this server (fs.roots), " + whyGrant
	}
	return e.Refused
}

func validSecret(file string) bool { return file == "" || project.ValidKeyName(baseName(file)) }

func (im *importer) namedAsCA(file string) bool {
	return slices.ContainsFunc(im.entries, func(e project.PluginEntry) bool {
		return e.Ref.HTTP != nil && strings.EqualFold(e.Ref.HTTP.CAFile, file)
	})
}

func (im *importer) hasCA(file string) bool {
	_, given := im.cas[baseName(file)]
	return given
}

func hasPlugin(p project.Paths, name string) bool {
	for _, f := range []string{name + ".lua", filepath.Join(name, "init.lua")} {
		if st, err := os.Lstat(filepath.Join(p.Plugins(), f)); err == nil && st.Mode().IsRegular() {
			return true
		}
	}
	return false
}

// takeLock takes over which commits the plugins are from. A sync replaces the
// files of these plugins without asking, as mcplogview does.
func (im *importer) takeLock(from *os.Root) {
	if len(im.problems) > 0 {
		return
	}
	for _, path := range []string{pluginmgr.LockFile, filepath.Join("plugins", pluginmgr.LockFile)} {
		if _, err := from.Lstat(path); err != nil {
			continue
		}
		data, err := readIn(from, path, maxConfig)
		var lock pluginmgr.Lock
		if err != nil || json.Unmarshal(data, &lock) != nil {
			im.warn("%s cannot be read, so it was not taken over", pluginmgr.LockFile)
			return
		}
		plug, err := project.ReadPlugins(im.stage, store.Grants{})
		if err != nil {
			return
		}
		keep := pluginmgr.Lock{}
		for _, e := range plug.Entries {
			l, ok := lock[e.Ref.Name]
			if st, err := os.Lstat(filepath.Join(im.stage.Plugins(), e.Ref.Name)); ok && e.Ref.Git != "" && l.Git == e.Ref.Git && err == nil && st.IsDir() {
				keep[e.Ref.Name] = l
			}
		}
		if len(keep) == 0 {
			return
		}
		b, err := json.MarshalIndent(keep, "", "  ")
		if err == nil {
			err = writeFile(filepath.Join(im.stage.Plugins(), pluginmgr.LockFile), append(b, '\n'))
		}
		if err != nil {
			im.problem("%s cannot be written into the data folder", pluginmgr.LockFile)
		}
		return
	}
}

// putInPlace makes the project. The database comes first: it lets only one win
// who wants the id, and a running hub serves a project without a folder as an
// empty one, while a folder without a project could be taken for another one.
func (im *importer) putInPlace(st *store.Store) error {
	p := im.project
	// After a power cut a project that is there must be complete.
	if err := syncFolders(im.stage.Root); err != nil {
		return fmt.Errorf("the files cannot be written to disk: %w", err)
	}
	if err := st.CreateProject(p); errors.Is(err, store.ErrExists) {
		return fmt.Errorf("there is a project %q already", p.ID)
	} else if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("there is no group %q", p.GroupID)
	} else if err != nil {
		return fmt.Errorf("the project cannot be saved: %w", err)
	}
	undo := func(why error) error {
		if err := st.DeleteProject(p.ID); err != nil {
			return fmt.Errorf("%w; the project %s could not be removed again, delete it on the web: %v", why, p.ID, err)
		}
		return why
	}
	// Not os.Rename onto something that came there meanwhile: only an empty
	// folder would be replaced, and that has nothing to lose.
	if err := os.Rename(im.stage.Root, im.place()); err != nil {
		return undo(fmt.Errorf("the files cannot be put into place: %w", err))
	}
	// As the pages do: a second row without a project for what only system
	// administrators may know. Both are written or none, so that no row tells
	// of an import that is taken back.
	err := syncFolder(filepath.Dir(im.place()))
	if err != nil {
		err = fmt.Errorf("the files cannot be written to disk: %w", err)
	} else if err = st.Audit(
		store.AuditRow{User: "import", Project: p.ID, Action: store.ActionProjectCreate, Args: fmt.Sprintf("imported name=%q", p.Name), Result: "ok"},
		store.AuditRow{User: "import", Action: store.ActionProjectCreate, Args: "project=" + p.ID + " imported group=" + p.GroupID, Result: "ok"},
	); err != nil {
		err = fmt.Errorf("the audit row cannot be written: %w", err)
	}
	if err == nil {
		return nil
	}
	// Out of the way first, so that the hub does not serve it any more.
	if back := os.Rename(im.place(), im.stage.Root); back != nil {
		err = fmt.Errorf("%w; the folder projects/%s, which has the keys, could not be removed: %v", err, p.ID, back)
	}
	return undo(err)
}

// member is a key of a JSON object with its value as it was written.
type member struct {
	key   string
	value json.RawMessage
}

// object keeps the order and the values of a JSON object, also those that
// nobody here knows.
type object []member

func parseObject(raw []byte) (object, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	bad := func(err error) (object, error) {
		var syn *json.SyntaxError
		if errors.As(err, &syn) {
			return nil, fmt.Errorf("it is not valid JSON (line %d)", 1+bytes.Count(raw[:min(int(syn.Offset), len(raw))], []byte{'\n'}))
		}
		return nil, errors.New("it is not one JSON object")
	}
	if !json.Valid(raw) {
		var v any
		return bad(json.Unmarshal(raw, &v))
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return bad(err)
	}
	var out object
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return bad(err)
		}
		m := member{}
		m.key, _ = t.(string)
		if err := dec.Decode(&m.value); err != nil {
			return bad(err)
		}
		out = append(out, m)
	}
	return out, nil
}

func (o object) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, m := range o {
		if i > 0 {
			b.WriteByte(',')
		}
		key, err := json.Marshal(m.key)
		if err != nil {
			return nil, err
		}
		b.Write(key)
		b.WriteByte(':')
		b.Write(m.value)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}
