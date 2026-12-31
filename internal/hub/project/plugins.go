package project

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
	"github.com/skromesch/mcplogview-go/internal/pluginmgr"
)

// PluginEntry is one plugin block of the config file, in effect or not.
type PluginEntry struct {
	Ref     config.PluginRef // as written; zero when it does not decode
	Raw     json.RawMessage  // may hold secrets and paths of the server
	Name    string           // as in Issue, safe to show
	Refused string           // why the block has no effect, as in Issue.Msg
	// Key is the name by which configure.File finds this block. It is empty for
	// one that is out of its reach, such as the second one of a name.
	Key string
	// Description says what the plugin does, in the words of who wrote the
	// block. Safe to show.
	Description string

	checked config.PluginRef
}

// PluginFile is what the config file says about plugins. Digest is for Edit,
// which refuses the file unless it is Editable.
type PluginFile struct {
	Entries  []PluginEntry
	Digest   string
	Editable bool
}

// Find returns the place of the block with the Key, or -1.
func (f PluginFile) Find(key string) int {
	if key == "" {
		return -1
	}
	return slices.IndexFunc(f.Entries, func(e PluginEntry) bool { return e.Key == key })
}

// ReadPlugins reads the plugin blocks from the config file, in its order. The
// error is safe to show, as that of Load.
func ReadPlugins(p Paths, g store.Grants) (PluginFile, error) {
	raw, exists, err := readConfig(p)
	if err != nil {
		return PluginFile{}, err
	}
	var f PluginFile
	if exists {
		sum := sha256.Sum256(raw)
		f.Digest = hex.EncodeToString(sum[:])
	}
	var file struct {
		Sources []json.RawMessage `json:"sources"`
		Plugins []json.RawMessage `json:"plugins"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		return f, parseError(raw, err)
	}
	if !isObject(raw) {
		return f, errNoObject
	}
	f.Entries = checkPlugins(p, g, file.Plugins)
	f.Editable = !slices.ContainsFunc(file.Plugins, func(item json.RawMessage) bool { return !isObject(item) }) &&
		!slices.ContainsFunc(file.Sources, func(item json.RawMessage) bool { _, err := decode[config.Source](item); return err != nil })
	return f, nil
}

// checkPlugins applies the rules to all plugin blocks of a file.
func checkPlugins(p Paths, g store.Grants, items []json.RawMessage) (out []PluginEntry) {
	seen, keys := map[string]bool{}, map[string]bool{}
	for _, item := range items {
		e := PluginEntry{Raw: item, Description: showDescription(item)}
		r, err := decode[config.PluginRef](item)
		name := r.Name
		if err != nil {
			name = entryKey(item, "name")
		} else {
			e.Ref = r
			e.checked, err = CheckPlugin(p, g, r)
		}
		if name != "" && seen[name] {
			err = errors.New(lang.T("An earlier plugin already has this name.", "Ez a név már szerepel egy korábbi pluginnél."))
		}
		seen[name] = true
		e.Name = showID(name)
		if err != nil {
			e.checked, e.Refused = config.PluginRef{}, err.Error()
		}
		if key := exactName(item); key != "" && !keys[key] {
			keys[key] = true
			if key == name {
				e.Key = key
			}
		}
		out = append(out, e)
	}
	for i := range out {
		name, ok := out[i].TokenFile()
		if ok && out[i].Refused == "" && slices.ContainsFunc(out, func(e PluginEntry) bool { return namesCA(e.Ref, name) }) {
			out[i].checked, out[i].Refused = config.PluginRef{}, msgTokenCA
		}
	}
	return out
}

// exactName is the name as package configure sees it: unlike encoding/json it
// does not take "Name" for "name".
func exactName(item json.RawMessage) (name string) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(item, &obj) == nil {
		_ = json.Unmarshal(obj["name"], &name)
	}
	return name
}

// ParsePluginBlock reads a plugin block that somebody typed. What it accepts
// means the same to everyone who reads it: one JSON object without repeated
// keys or keys that differ from a known one in case only. The error is
// quotes no values.
func ParsePluginBlock(text string) (json.RawMessage, config.PluginRef, error) {
	bad := func(format string, args ...any) (json.RawMessage, config.PluginRef, error) {
		return nil, config.PluginRef{}, fmt.Errorf(format, args...)
	}
	raw := []byte(strings.TrimSpace(text))
	if !utf8.Valid(raw) {
		return bad("%s", lang.T("The block has an invalid character.", "A blokkban érvénytelen karakter van."))
	}
	if len(raw) == 0 {
		return bad("%s", lang.T("The plugin's block is missing.", "A plugin blokkja hiányzik."))
	}
	var v json.RawMessage // a large number is no syntax error
	if err := json.Unmarshal(raw, &v); err != nil {
		var syn *json.SyntaxError
		if errors.As(err, &syn) {
			return bad(lang.T("The block is not valid JSON (line %[1]d).", "A blokk hibás JSON (%[1]d. sor)."), 1+bytes.Count(raw[:max(0, min(int(syn.Offset), len(raw)))], []byte{'\n'}))
		}
		return bad("%s", lang.T("The block is not valid JSON.", "A blokk hibás JSON."))
	}
	if !isObject(raw) {
		return bad("%s", lang.T("The block must be a single JSON object.", "A blokk egyetlen JSON objektum lehet."))
	}
	if err := checkKeys(raw); err != nil {
		return nil, config.PluginRef{}, err
	}
	var r config.PluginRef
	if err := json.Unmarshal(raw, &r); err != nil {
		var typ *json.UnmarshalTypeError
		if errors.As(err, &typ) && typ.Field != "" {
			return bad(lang.T("The field “%[1]s” has a value of the wrong type.", "A(z) „%[1]s” mező értéke nem megfelelő típusú."), showID(typ.Field))
		}
		return bad("%s", lang.T("A field of the block has the wrong type.", "A blokk egyik mezője nem megfelelő típusú."))
	}
	return raw, r, nil
}

func jsonKeys(v any) (out []string) {
	t := reflect.TypeOf(v)
	for i := range t.NumField() {
		if name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ","); name != "" && name != "-" {
			out = append(out, name)
		}
	}
	return out
}

// knownKeys are the keys that the hub itself reads, by the object's place.
var knownKeys = map[string][]string{
	"":     pluginKeys,
	"ssh":  jsonKeys(config.PluginSSH{}),
	"fs":   jsonKeys(config.PluginFS{}),
	"http": jsonKeys(config.PluginHTTP{}),
}

// checkKeys refuses repeated and misspelled keys. raw is one valid JSON value.
func checkKeys(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	type level struct {
		object bool
		place  string // of an object in knownKeys, else "-"
		seen   map[string]bool
		key    string // the one whose value comes next
		value  bool
	}
	var open []*level
	for {
		t, err := dec.Token()
		if err != nil {
			return nil // the end; raw was checked before
		}
		var in *level
		if len(open) > 0 {
			in = open[len(open)-1]
		}
		if d, ok := t.(json.Delim); ok && (d == '}' || d == ']') {
			open = open[:len(open)-1]
			continue
		}
		if in != nil && in.object && !in.value {
			key, _ := t.(string)
			if in.seen[key] {
				return fmt.Errorf(lang.T("This key is in the same object more than once: “%[1]s”.", "Ez a kulcs többször szerepel ugyanabban az objektumban: „%[1]s”."), showID(key))
			}
			for _, k := range knownKeys[in.place] {
				if k != key && strings.EqualFold(k, key) {
					return fmt.Errorf(lang.T("A key has the wrong name: “%[1]s” must be “%[2]s”.", "A kulcs neve hibás: „%[1]s” helyett „%[2]s” kell."), showID(key), k)
				}
			}
			in.seen[key], in.key, in.value = true, key, true
			continue
		}
		place := "-"
		if in == nil {
			place = ""
		} else {
			if len(open) == 1 && in.key != "" && knownKeys[in.key] != nil {
				place = in.key
			}
			in.value = false
		}
		if d, ok := t.(json.Delim); ok {
			open = append(open, &level{object: d == '{', place: place, seen: map[string]bool{}})
		}
	}
}

// PluginGitHost checks the address that a plugin is to be installed from and
// returns its host. hosts are the allowed ones in lower case, with a port
// where one may be used; without any, every host is. The error does not quote
// the address.
func PluginGitHost(address string, hosts []string) (string, error) {
	u, err := url.Parse(address)
	if err != nil || !gitURLOK(address) || address == "" {
		return "", errors.New(msgGitAddress)
	}
	if strings.Trim(u.Path, "/") == "" && u.Host != "" && u.RawQuery == "" && !u.ForceQuery && !strings.Contains(address, "#") {
		return "", errors.New(lang.T("The git address of the plugin only names a host. The path of the repository is missing: it must look like https://host/path.", "A plugin git címében csak a hoszt van. Hiányzik belőle a repó útvonala: https://hoszt/útvonal alakú legyen."))
	}
	// The text itself must go on with a slash after the host, so that git can
	// read no other host from it.
	if !strings.HasPrefix(address, "https://"+u.Host+"/") || !gitHost.MatchString(u.Host) || u.RawQuery != "" || u.ForceQuery || strings.Contains(address, "#") ||
		strings.ContainsAny(address, `\`) || hasControl(address) || strings.ContainsAny(address, " ") {
		return "", errors.New(lang.T("The git address of the plugin is invalid: it must look like https://host/path, without ? and #.", "A plugin git címe hibás: https://hoszt/útvonal alakú lehet, ? és # nélkül."))
	}
	host := strings.ToLower(u.Host)
	if len(hosts) > 0 && !slices.Contains(hosts, host) {
		return "", errors.New(lang.T("The host of the plugin's git address is not on the list HUB_PLUGIN_GIT_HOSTS.", "A plugin git címének hosztja nincs a HUB_PLUGIN_GIT_HOSTS listán."))
	}
	return host, nil
}

// gitHost is a name or address that everybody reads in the same way.
var gitHost = regexp.MustCompile(`^([A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9.])?|\[[0-9A-Fa-f:.]+\])(:[1-9][0-9]{0,4})?$`)

// PluginFetch puts the files of a commit into an empty folder, as
// pluginmgr.Fetch does.
type PluginFetch func(ctx context.Context, r pluginmgr.Repo, dir string) (commit string, err error)

// ErrPluginFolder means that the plugin's folder has files that InstallPlugin
// did not put there.
var ErrPluginFolder = errors.New(lang.T("the plugin's folder has files that were copied by hand", "a plugin mappájában kézzel bemásolt fájlok vannak"))

var (
	errPluginDir   = &loadError{lang.T("the project's plugins folder cannot be used", "a projekt plugins mappája nem használható"), ErrStorage}
	errPluginStore = &loadError{lang.T("the plugin's files cannot be replaced", "a plugin fájljai nem cserélhetők le"), ErrStorage}
	errPluginWaits = &loadError{lang.T("no new files can be installed now, because older files of the plugin are not back in place since an interrupted replacement; try again, and if it stays so, the hub's log has the reason and the name of the folder, which must be settled on the server", "most nem telepíthetők új fájlok, mert a plugin régebbi fájljai egy félbeszakadt csere óta nem kerültek a helyükre; próbáld újra, és ha így marad, a hub naplójában ott van az oka és a mappa neve, a szerveren ezt kell rendezni"), ErrStorage}
	errPluginFile  = errors.New(lang.T("the plugins folder has a .lua file of this name, which takes precedence over the folder; it has to be deleted on the server first", "a plugins mappában van egy ilyen nevű .lua fájl, és az elsőbbséget élvez a mappával szemben; előbb azt kell törölni a szerveren"))
	errPluginLink  = errors.New(lang.T("there is something other than a folder in place of the plugin's folder, so it cannot be replaced", "a plugin mappájának helyén nem mappa van, ezért nem cserélhető le"))
	// ErrPluginFiles means that the new files are not fit to be a plugin here.
	ErrPluginFiles = errors.New(lang.T("the files cannot be installed: there can only be regular files and folders among them, with an init.lua at the top", "a fájlok nem telepíthetők: csak közönséges fájlok és mappák lehetnek köztük, és kell a gyökérbe egy init.lua"))
)

// pluginLock is in the plugins folder; no plugin can have such a name.
const pluginLock = pluginmgr.LockFile

func (p Paths) openPlugins(create bool) (*os.Root, error) {
	root, err := os.OpenRoot(p.Root)
	if err != nil {
		return nil, storageError(errProject, err)
	}
	defer root.Close()
	dir, err := openDir(root, "plugins", create)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, storageError(errPluginDir, err)
	}
	return dir, err
}

// readPluginLock returns nothing for a missing or damaged file.
func readPluginLock(dir *os.Root) pluginmgr.Lock {
	lock := pluginmgr.Lock{}
	if st, err := dir.Lstat(pluginLock); err != nil || !st.Mode().IsRegular() || st.Size() > maxBlockFile {
		return lock
	}
	if data, err := dir.ReadFile(pluginLock); err != nil || json.Unmarshal(data, &lock) != nil || lock == nil {
		return pluginmgr.Lock{}
	}
	return lock
}

const maxBlockFile = 1 << 20

func writePluginLock(dir *os.Root, lock pluginmgr.Lock) error {
	data, err := json.MarshalIndent(lock, "", "  ")
	if err != nil {
		return err
	}
	return replaceFile(dir, pluginLock, append(data, '\n'))
}

// replaceFile writes a file for the owner only, in one step. A link of that
// name is replaced, not followed.
func replaceFile(dir *os.Root, name string, data []byte) error {
	tmp := ".tmp-" + rand.Text()
	if err := createFile(dir, tmp, data); err != nil {
		return err
	}
	if err := dir.Rename(tmp, name); err != nil {
		_ = dir.Remove(tmp)
		return err
	}
	return nil
}

// InstalledPlugins returns, by name, where the files came from that
// InstallPlugin put into place. The Commit and SHA256 are safe to show.
func InstalledPlugins(p Paths) (map[string]pluginmgr.LockEntry, error) {
	out := map[string]pluginmgr.LockEntry{}
	p, unlock, err := p.lock()
	if err != nil {
		return out, err
	}
	defer unlock()
	dir, err := p.openPlugins(false)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	defer dir.Close()
	for name, e := range readPluginLock(dir) {
		if st, err := dir.Lstat(name); err == nil && st.IsDir() {
			if note, ok := readEntryNote(dir, name); ok { // of an exchange that a repair has to end
				e = note
			}
			e.Commit, e.SHA256 = showID(e.Commit), showID(e.SHA256)
			out[name] = e
		}
	}
	return out, nil
}

// PluginInstall is a set of new files for the plugin Name. The caller has
// checked its block, lets only one install or restore per project run and
// rebuilds the project's server afterwards.
type PluginInstall struct {
	Name string
	// Replace also takes the place of files that were copied there by hand;
	// else they give ErrPluginFolder.
	Replace bool
	// Get puts the files into an empty folder and tells where they are from.
	Get func(ctx context.Context, dir string) (pluginmgr.LockEntry, error)
	// Try loads the plugin from a folder, see Manager.TryPlugin.
	Try func(ctx context.Context, dir string) error
	// Allowed is asked right before the exchange, under the project's lock.
	Allowed func() error
	// Log writes to the hub's log what had to be left behind; it may be nil.
	Log func(msg string, err error)
}

// InstallPlugin puts new files in the place of those in plugins/<name>.
// Everything happens inside the project's folder, and the old files stay until
// the new ones are complete, checked and tried. Then they are kept as the
// previous version. The errors of Get, Try and Allowed are returned as they are.
func InstallPlugin(ctx context.Context, p Paths, in PluginInstall) (entry pluginmgr.LockEntry, err error) {
	none := pluginmgr.LockEntry{}
	if (config.PluginRef{Name: in.Name}).Validate() != nil {
		return none, errPluginDir
	}
	real, unlock, err := p.lock()
	if err != nil {
		return none, err
	}
	dir, err := real.openPlugins(true)
	if err != nil {
		unlock()
		return none, err
	}
	defer dir.Close()
	held := real.repair(dir, in.Log)
	err = pluginPlace(dir, in.Name, in.Replace)
	stage := ""
	if err == nil {
		pluginmgr.RemoveStages(dir, 0, held...)
		if stage, err = pluginmgr.NewStage(dir); err != nil {
			err = storageError(errPluginStore, err)
		}
	}
	unlock()
	if err != nil {
		return none, err
	}
	defer dir.RemoveAll(stage)

	place := filepath.Join(real.Plugins(), stage)
	if entry, err = in.Get(ctx, place); err != nil {
		return none, err
	}
	if err := checkPluginFiles(dir, stage); err != nil {
		return none, err
	}
	if entry.Commit != "" { // a commit alone does not tell whether the files stay as they are
		var err error
		if entry.SHA256, err = installedDigest(ctx, dir, stage); err != nil {
			entry.SHA256 = ""
			reporter(in.Log).report("there is no checksum of the files of the plugin "+in.Name+", so the hub will not notice when they are changed by hand", err)
		}
	}
	if err := in.Try(ctx, place); err != nil {
		return none, err
	}

	_, unlock, err = p.lock()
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
	if err := pluginPlace(dir, in.Name, in.Replace); err != nil {
		return none, err
	}
	if sameFiles(ctx, dir, stage, in.Name) {
		// Nothing to replace, and the previous version stays what it is.
		if err := setPluginLock(dir, in.Name, entry); err != nil {
			return none, storageError(errPluginStore, err)
		}
		return entry, nil
	}
	return entry, real.exchange(dir, stage, in.Name, entry, in.Log)
}

// sameFiles reports whether two folders of dir have the same files of a plugin.
func sameFiles(ctx context.Context, dir *os.Root, a, b string) bool {
	one, err := installedDigest(ctx, dir, a)
	if err != nil {
		return false
	}
	other, err := installedDigest(ctx, dir, b)
	return err == nil && one == other
}

// installedDigest fails when the files cannot be read as those of a plugin.
func installedDigest(ctx context.Context, dir *os.Root, name string) (string, error) {
	src, err := pluginmgr.OpenSource(dir, name)
	if err != nil {
		return "", err
	}
	defer src.Close()
	return src.InstalledDigest(ctx)
}

// pluginPlace checks what is where the plugin is to go, after a repair.
func pluginPlace(dir *os.Root, name string, replace bool) error {
	if _, err := dir.Lstat(name + ".lua"); !errors.Is(err, fs.ErrNotExist) {
		return errPluginFile
	}
	if old := pluginmgr.OldOf(dir, name); old != "" { // a crash now could lose one of them
		return storageError(errPluginWaits, errors.New("plugins/"+old+" is still there"))
	}
	st, err := dir.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || !st.IsDir() {
		return errPluginLink
	}
	if _, ours := readPluginLock(dir)[name]; !ours && !replace {
		return ErrPluginFolder
	}
	return nil
}

// restorePlugins repairs what a crash left, for a project that starts. The
// manager calls it before it loads the plugins.
func restorePlugins(p Paths, log reporter) {
	p, unlock, err := p.lock()
	if err != nil {
		return
	}
	defer unlock()
	if dir, err := p.openPlugins(false); err == nil {
		defer dir.Close()
		p.repair(dir, log)
	}
}

// checkPluginFiles does not rely on fetch: nothing but files and folders may go
// live, as the plugin host follows links.
func checkPluginFiles(dir *os.Root, stage string) error {
	files, err := dir.OpenRoot(stage)
	if err != nil {
		return storageError(errPluginStore, err)
	}
	defer files.Close()
	if st, err := files.Lstat("init.lua"); err != nil || !st.Mode().IsRegular() {
		return ErrPluginFiles
	}
	return fs.WalkDir(files.FS(), ".", func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return storageError(errPluginStore, err)
		}
		if !d.IsDir() && !d.Type().IsRegular() {
			return ErrPluginFiles
		}
		return nil
	})
}

// setPluginLock records where a plugin's files are from. The zero entry stands
// for files that were copied by hand, which have none.
func setPluginLock(dir *os.Root, name string, entry pluginmgr.LockEntry) error {
	lock := readPluginLock(dir)
	if lock[name] = entry; entry == (pluginmgr.LockEntry{}) {
		delete(lock, name)
	}
	return writePluginLock(dir, lock)
}

// pluginEntryFile carries the entry of new files into their place, so that it
// is known also when the hub ends before the lock file has it.
const pluginEntryFile = pluginmgr.EntryFile

// exchange makes stage the plugin's folder and the old one the previous
// version, or leaves everything as it was.
func (p Paths) exchange(dir *os.Root, stage, name string, entry pluginmgr.LockEntry, log reporter) error {
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	note := filepath.Join(stage, pluginEntryFile)
	if err := replaceFile(dir, note, data); err != nil {
		return storageError(errPluginStore, err)
	}
	// The place for the old files comes first: without one they are not replaced.
	var keep *previousPlace
	if _, err = dir.Lstat(name); err == nil {
		if keep, err = p.previousPlace(name, readPluginLock(dir)[name], log); err == nil {
			defer keep.close()
		}
	} else if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if err == nil {
		_, err = pluginmgr.Exchange(dir, stage, name, func(old string) error { return p.record(dir, keep, old, name, entry) })
	}
	if err != nil {
		_ = dir.Remove(note)
		return storageError(errPluginStore, err)
	}
	return nil
}

// record keeps old, unless it is "", and writes the entry of the files that
// took its place. After an error everything is as before.
func (p Paths) record(dir *os.Root, keep *previousPlace, old, name string, entry pluginmgr.LockEntry) error {
	undo := func() {}
	if old != "" && keep == nil { // it has just come there
		return errPluginStore
	}
	if old != "" {
		var err error
		if undo, err = keep.take(old); err != nil {
			return err
		}
	}
	if err := setPluginLock(dir, name, entry); err != nil {
		undo()
		return err
	}
	_ = dir.Remove(filepath.Join(name, pluginEntryFile)) // the next repair tries again
	return nil
}

// readEntryNote reads the entry that new files carry until the lock file has it.
func readEntryNote(dir *os.Root, name string) (entry pluginmgr.LockEntry, ok bool) {
	note := filepath.Join(name, pluginEntryFile)
	if st, err := dir.Lstat(note); err != nil || !st.Mode().IsRegular() || st.Size() > maxBlockFile {
		return entry, false
	}
	data, err := dir.ReadFile(note)
	return entry, err == nil && json.Unmarshal(data, &entry) == nil
}

// repair ends the exchanges that a crash interrupted. What cannot be ended now
// stays for the next repair; the stages among that are returned. The caller
// holds the project's lock, and p has a resolved Root.
func (p Paths) repair(dir *os.Root, log reporter) (held []string) {
	held = p.repairPrevious(dir, log)
	var waiting []string // plugins whose old files are not kept yet
	entries, _ := fs.ReadDir(dir.FS(), ".")
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || (config.PluginRef{Name: name}).Validate() != nil {
			continue
		}
		entry, ok := readEntryNote(dir, name)
		if !ok {
			continue
		}
		old := pluginmgr.OldOf(dir, name)
		if old == "" {
			if setPluginLock(dir, name, entry) == nil {
				_ = dir.Remove(filepath.Join(name, pluginEntryFile))
			}
			continue
		}
		keep, err := p.previousPlace(name, readPluginLock(dir)[name], log)
		if err == nil {
			err = p.record(dir, keep, old, name, entry)
			keep.close()
		}
		if err != nil {
			waiting = append(waiting, name)
			log.report("the replaced files of the plugin "+name+" could not be kept yet and stay in plugins/"+old, err)
		}
	}
	pluginmgr.RestoreOld(dir, waiting...)
	return held
}
