package project

import (
	"archive/zip"
	"bytes"
	"cmp"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"text/template"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/configure"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/pluginmgr"
)

// An export has only what is put into it here, field by field and file by file.
// What nobody here knows stays in the hub: a field of the config file, a file
// that belongs to no source or plugin in the export, anything under ssh/keys
// and secrets.

const (
	// MaxTreeFiles and MaxTreeSize limit what an import takes from a folder, and
	// so what an export puts into all its folders.
	MaxTreeFiles = 5000
	MaxTreeSize  = 64 << 20

	maxConfigFile = 8 << 20
	maxKnownHosts = 4 << 20
	maxEntryName  = 1024
)

var (
	errExportConfig = errors.New(lang.T("mcplogview.json is not a regular file or is too large, so the project cannot be downloaded", "a mcplogview.json nem közönséges fájl, vagy túl nagy, ezért a projekt nem tölthető le"))
	errExportFull   = errors.New(lang.T("the settings and skills of the sources are too large to download", "a források beállításai és skilljei túl nagyok a letöltéshez"))
	errFileUnusable = errors.New("not a regular file, or too large")
)

// Export is what somebody gets of a project to use it outside the hub.
type Export struct {
	ID                              string // of the project; the folder in the zip
	Sources, Skills, Plugins, Hosts int    // how many are in it

	files []exportFile
	names entryNames
	size  int

	counting bool // keep no data, for CountExport
}

type exportFile struct {
	name string // with slashes, below the project's folder
	data []byte
}

// add takes a file unless its name is not safe to unpack everywhere, the name
// is taken, or there is too much already.
func (ex *Export) add(name string, data []byte) bool {
	if !ex.canHold(name) || len(ex.files) >= MaxTreeFiles || ex.size+len(data) > MaxTreeSize {
		return false
	}
	if ex.names == nil {
		ex.names = entryNames{}
	}
	ex.names.add(name)
	ex.size += len(data)
	if ex.counting {
		data = nil
	}
	ex.files = append(ex.files, exportFile{name, data})
	return true
}

func (ex *Export) canHold(name string) bool { return safeEntry(name) && ex.names.free(name) }

// Zip packs the files into one folder with the name of the project.
func (ex Export) Zip(now time.Time) ([]byte, error) {
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	folder := ex.ID
	if reservedNames.MatchString(folder) {
		folder = "hub-" + folder
	}
	for _, f := range ex.files {
		h := &zip.FileHeader{Name: folder + "/" + f.name, Method: zip.Deflate, Modified: now}
		h.SetMode(0o600)
		w, err := z.CreateHeader(h)
		if err == nil {
			_, err = w.Write(f.data)
		}
		if err != nil {
			return nil, err
		}
	}
	if err := z.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// SkipCopy tells what is copied neither into the hub nor out of it: git's own
// data, whose config may have a password, what macOS adds, and the mark of
// mcplogview plugin sync.
func SkipCopy(name string) bool {
	return name == ".git" || name == pluginmgr.MarkerFile || name == pluginmgr.EntryFile || name == ".DS_Store" || strings.HasPrefix(name, "._")
}

// leftOut is something that is not in the export, for its readme.
type leftOut struct{ Name, Why string }

type exportKey struct{ Path, UsedBy string }

// exportNotes is what the readme tells beside what is in the files.
type exportNotes struct {
	ID              string
	System          bool // with plugins
	Sources, Skills int
	Keys            []exportKey
	SecretDir       string
	Secrets         []exportKey // tokenFile and caFile of plugins
	PlainHTTP       bool        // a token goes to an http:// address
	Hosts           bool
	NewHosts        []string // servers of sources without an approved key
	MoreHosts       int      // set when there are more than this
	HiddenHosts     int      // lines of known_hosts that name no host
	SkillsElsewhere bool
	Plugins         []string
	NoFiles         []string // plugins in the export without a file
	ToSync          []string // those of them that can be installed from git
	Private         []string // those whose repository needs an access token
	NoFS            []string // plugins that were switched off without their folders
	OtherPlugins    int      // when they are left out
	SourcesOut      []leftOut
	PluginsOut      []leftOut
	FilesOut        []leftOut
	Unknown         []leftOut // Why has the names of the fields
}

//go:embed export_readme.md
var readmeEnglish string

//go:embed export_readme.hu.md
var readmeHungarian string

// exportReadme is the readme of an export: its name there and its text.
type exportReadme struct {
	name string
	text *template.Template
}

var exportReadmes = map[lang.Lang]exportReadme{
	lang.English:   {"README.md", template.Must(template.New("").Parse(readmeEnglish))},
	lang.Hungarian: {"OLVASSEL.md", template.Must(template.New("").Parse(readmeHungarian))},
}

var (
	whyInvalid  = lang.T("its settings are incomplete or invalid", "a beállítása hiányos vagy hibás")
	whyTaken    = lang.T("an earlier entry has the same ID", "egy korábbi bejegyzésnek ugyanez az azonosítója")
	inBlock     = lang.T(" is in its settings", " van a beállításában") // after what own found
	inFile      = lang.T(" is in it", " van benne")
	whyName     = lang.T("its name cannot be used on every system, or clashes with another one", "a neve nem minden rendszeren használható, vagy ütközik egy másikéval")
	whyUnusable = lang.T("a link or another special file, too large, or not readable", "link vagy más különleges fájl, túl nagy, vagy nem olvasható")
)

// ReadExport collects what may leave the hub: the sources that other machines
// can reach, their skills and the approved host keys, and with plugins also
// these with their settings, which only system administrators may see. maxHosts
// limits the hosts in known_hosts that belong to no source. The errors are
// safe to show.
//
// The hub adds no private key, token or path of its own: an identityFile becomes
// a place for the user's own key, and what works only on the hub's server is
// left out. What people wrote goes out as it is, that is labels, descriptions,
// tips, skills, and the options and files of plugins. Where own recognises
// something in it, the entry or file is left out, but it cannot know every
// secret.
func ReadExport(p Paths, plugins bool, maxHosts int, l lang.Lang) (Export, error) {
	ex := Export{ID: filepath.Base(p.Root)}
	own := newOwn(p)
	p, unlock, err := p.lock() // so that all of it is from the same moment
	if err != nil {
		return Export{}, err
	}
	defer unlock()
	top, err := readExportConfig(p)
	if err != nil {
		return Export{}, err
	}
	x := exporter{Export: ex, p: p, own: own, keys: map[string][]string{}}
	x.notes = exportNotes{ID: ex.ID, SecretDir: ownSecretDir(ex.ID), System: plugins}

	x.unknown(lang.T("the top level of the file", "a fájl legfelső szintje"), top.raw, jsonKeys(struct {
		Sources any `json:"sources"`
		Plugins any `json:"plugins"`
	}{}))
	sources := x.sources(top.Sources)
	if err := x.skills(sources, top.raw); err != nil {
		return Export{}, err
	}
	if err := x.hosts(top.Sources, maxHosts); err != nil {
		return Export{}, err
	}
	var blocks []exportPlugin
	if plugins {
		if blocks, err = x.plugins(top.Plugins); err != nil {
			return Export{}, err
		}
	} else {
		x.notes.OtherPlugins = len(top.Plugins)
	}
	cfg, err := exportJSON(struct {
		Sources []config.Source `json:"sources"`
		Plugins []exportPlugin  `json:"plugins,omitempty"`
	}{sources, blocks})
	if err != nil {
		return Export{}, &loadError{errExportConfig.Error(), err}
	}
	x.Sources, x.Plugins = len(sources), len(blocks)
	x.notes.Sources, x.notes.Skills = x.Sources, x.Skills
	for name, users := range x.keys {
		x.notes.Keys = append(x.notes.Keys, exportKey{name, strings.Join(users, ", ")})
	}
	slices.SortFunc(x.notes.Keys, func(a, b exportKey) int { return strings.Compare(a.Path, b.Path) })
	var readme bytes.Buffer
	about := exportReadmes[l]
	if err := about.text.Execute(&readme, x.notes); err != nil {
		return Export{}, &loadError{errExportConfig.Error(), err}
	}
	if !x.add("mcplogview.json", cfg) || !x.add(about.name, []byte(lang.Pick(l, readme.String()))) {
		return Export{}, errExportFull
	}
	return x.Export, nil
}

// ExportCounts is how much of a project an export has, for a look at it before.
type ExportCounts struct{ Sources, AllSources, Skills, Plugins, AllPlugins int }

// CountExport applies the rules of ReadExport without reading known_hosts and
// the files of plugins. So it counts a plugin, too, that does not fit in with
// its files. Without plugins, all of them count as left out.
func CountExport(p Paths, plugins bool) (n ExportCounts, err error) {
	x := exporter{Export: Export{counting: true}, own: newOwn(p), keys: map[string][]string{}}
	p, unlock, err := p.lock()
	if err != nil {
		return n, err
	}
	defer unlock()
	x.p = p
	top, err := readExportConfig(p)
	if err != nil {
		return n, err
	}
	n.AllSources, n.AllPlugins = len(top.Sources), len(top.Plugins)
	sources := x.sources(top.Sources)
	if err := x.skills(sources, top.raw); err != nil {
		return n, err
	}
	n.Sources, n.Skills = len(sources), x.Skills
	if plugins {
		blocks, err := x.plugins(top.Plugins)
		if err != nil {
			return n, err
		}
		n.Plugins = len(blocks)
	}
	return n, nil
}

type exportConfig struct {
	raw     json.RawMessage
	Sources []json.RawMessage `json:"sources"`
	Plugins []json.RawMessage `json:"plugins"`
}

func readExportConfig(p Paths) (c exportConfig, err error) {
	root, err := os.OpenRoot(p.Root)
	if err != nil {
		return c, storageError(errProject, err)
	}
	defer root.Close()
	c.raw, err = readPlain(root, "mcplogview.json", maxConfigFile)
	if errors.Is(err, fs.ErrNotExist) {
		c.raw, err = []byte("{}"), nil
	}
	if err != nil {
		return c, &loadError{errExportConfig.Error(), err}
	}
	if err := json.Unmarshal(c.raw, &c); err != nil {
		return c, parseError(c.raw, err)
	}
	if !isObject(c.raw) {
		return c, errNoObject
	}
	return c, nil
}

// readPlain reads a regular file of a folder and follows no link. The error is
// fs.ErrNotExist for a missing one; otherwise it is for the log only.
func readPlain(dir *os.Root, name string, limit int64) ([]byte, error) {
	st, err := dir.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fs.ErrNotExist
	}
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > limit {
		return nil, errFileUnusable
	}
	f, err := dir.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if now, err := f.Stat(); err != nil || !os.SameFile(st, now) {
		return nil, errFileUnusable
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = errFileUnusable
	}
	return data, err
}

func exportJSON(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	err := enc.Encode(v)
	return b.Bytes(), err
}

type exporter struct {
	Export
	p     Paths
	own   own
	notes exportNotes
	keys  map[string][]string // who uses which identityFile
}

// unknown notes the fields of an object that are not in known. Their values are
// never in the export, nor are their names for those who may not see plugins.
func (x *exporter) unknown(what string, raw json.RawMessage, known []string) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return
	}
	var names []string
	for k := range obj {
		if !slices.ContainsFunc(known, func(s string) bool { return strings.EqualFold(s, k) }) {
			names = append(names, x.shown(k))
		}
	}
	if len(names) > 0 {
		slices.Sort(names)
		x.notes.Unknown = append(x.notes.Unknown, leftOut{what, strings.Join(names, ", ")})
	}
}

// shown makes an id or a name from the config file safe to show.
func (x *exporter) shown(id string) string {
	if x.own.in([]byte(id)) != "" {
		return hiddenName
	}
	if id = showID(id); id == "" {
		return lang.T("(unnamed)", "(névtelen)")
	}
	return id
}

// ownKey is where the user of an export keeps a key of their own in place of
// the hub's one. Import looks for a key by the same file name.
func ownKey(file string) (string, bool) {
	name := file[strings.LastIndexAny(file, `/\`)+1:]
	if !ValidKeyName(name) {
		return "", false
	}
	switch strings.ToLower(name) {
	case "config", "known_hosts", "known_hosts.old", "authorized_keys", "environment", "rc": // these are no keys in ~/.ssh
		name = "hub-" + name
	default:
		if reservedNames.MatchString(name) {
			name = "hub-" + name
		}
	}
	return "~/.ssh/" + name, true
}

// ownSecretDir is where the user of an export keeps the files of ownSecret. Each
// project has its own: the names in two of them may be the same.
func ownSecretDir(project string) string {
	if reservedNames.MatchString(project) {
		project = "hub-" + project
	}
	return "~/.config/mcplogview/secrets/" + project
}

// ownSecret is ownKey for a token or certificate of a plugin.
func ownSecret(project, file string) (string, bool) {
	name := file[strings.LastIndexAny(file, `/\`)+1:]
	if !ValidKeyName(name) {
		return "", false
	}
	if reservedNames.MatchString(name) {
		name = "hub-" + name
	}
	return ownSecretDir(project) + "/" + name, true
}

// secret notes a file that the user of the export has to get.
func (x *exporter) secret(file, user string) {
	if file == "" {
		return
	}
	for i, s := range x.notes.Secrets {
		if s.Path == file {
			x.notes.Secrets[i].UsedBy += ", " + user
			return
		}
	}
	x.notes.Secrets = append(x.notes.Secrets, exportKey{file, user})
}

// sources returns those that work outside the hub's server.
func (x *exporter) sources(items []json.RawMessage) []config.Source {
	out := []config.Source{}
	seen := map[string]bool{}
	for _, item := range items {
		s, err := decode[config.Source](item)
		id := s.ID
		if err != nil {
			id = entryKey(item, "id")
		}
		good, why := config.Source{}, whyInvalid
		if err == nil {
			good, why = x.source(s)
		}
		if id != "" && seen[id] {
			why = whyTaken
		}
		seen[id] = true
		if why != "" {
			x.notes.SourcesOut = append(x.notes.SourcesOut, leftOut{x.shown(id), why})
			continue
		}
		x.unknown(id, item, jsonKeys(config.Source{}))
		x.keys[good.IdentityFile] = append(x.keys[good.IdentityFile], id)
		out = append(out, good)
	}
	return out
}

// source returns the copy of a source for other machines, or why there is
// none. The hub always checks host keys, so the copy does, too.
func (x *exporter) source(s config.Source) (config.Source, string) {
	s = configure.Normalize(s)
	switch {
	case s.Type == config.SourceLocal:
		return s, lang.T("it reads a file of the hub's server, which only the hub can reach", "a hub szerverének egy fájlját olvassa, amelyet csak a hub ér el")
	case s.Type == config.SourceDocker && !s.Remote():
		return s, lang.T("it reads a container on the hub's server, which only the hub can reach", "a hub szerverén futó konténert olvassa, amelyet csak a hub ér el")
	}
	key, ok := ownKey(s.IdentityFile)
	if !ok {
		return s, lang.T("its SSH key is missing, or the name of the key cannot be used", "az SSH kulcsa hiányzik, vagy a neve nem használható")
	}
	out := config.Source{Type: s.Type, ID: s.ID, Label: s.Label, Description: s.Description, Hint: s.Hint, Path: s.Path, Container: s.Container,
		Host: s.Host, Port: s.Port, User: s.User, IdentityFile: key, StrictHostKeyChecking: true, Disabled: s.Disabled}
	if !sourceID.MatchString(s.ID) || hasControl(s.Path) || s.User == "" || config.ValidSSHTarget(s.Host, s.User) != nil || out.Validate() != nil {
		return s, whyInvalid
	}
	// The path is one of the other server, so it cannot be a path of the hub.
	rest := out
	rest.Path = ""
	if what := cmp.Or(x.own.inJSON(rest), secretIn([]byte(out.Path))); what != "" {
		return s, what + inBlock
	}
	return out, ""
}

// skills adds the skill of each source in the export.
func (x *exporter) skills(sources []config.Source, raw json.RawMessage) error {
	var file struct {
		SkillsDir json.RawMessage `json:"skillsDir"`
	}
	_ = json.Unmarshal(raw, &file) // it was parsed before
	used, _ := skillsDir(x.p, file.SkillsDir)
	x.notes.SkillsElsewhere = used != filepath.Clean(x.p.Skills())

	dir, err := x.p.openSkills(false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	for _, s := range sources {
		file, err := skillFile(s.ID)
		if err != nil {
			continue // such a source has none
		}
		name := "log-skills/" + file
		text, err := readPlain(dir, file, MaxSkill)
		what := x.own.in(text)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			x.fileOut(name, whyUnusable)
		case what != "":
			x.fileOut(name, what+inFile)
		case !x.canHold(name):
			x.fileOut(name, whyName)
		case !x.add(name, text):
			x.fileOut(name, lang.T("too much data", "túl sok az adat"))
		default:
			x.Skills++
		}
	}
	return nil
}

func (x *exporter) fileOut(name, why string) {
	if x.own.in([]byte(name)) != "" {
		name = hiddenName
	}
	x.notes.FilesOut = append(x.notes.FilesOut, leftOut{shownPath(name), why})
}

// shownPath makes a path from the disk safe to show. Unlike an id it is not cut.
func shownPath(name string) string {
	return strings.Map(func(r rune) rune {
		if r == utf8.RuneError || !unicode.IsPrint(r) {
			return '?'
		}
		return r
	}, name)
}

// TrustedHost is a server with the keys that the project's known_hosts trusts.
type TrustedHost struct {
	HostAddr
	Keys []HostKey
}

// Trusted lists the servers of the sources, whether or not they have a key, and
// up to limit others that have one. more is set when there are more of these, and
// hidden is as for Others. An export has the keys of this list only, which is
// the one that admins of the project see on the web.
func (k KnownHosts) Trusted(sources []config.Source, limit int) (own, others []TrustedHost, more bool, hidden int) {
	var shown []HostAddr
	for _, s := range sources {
		if !s.Remote() || s.Host == "" {
			continue
		}
		a := HostAddr{Host: s.Host, Port: s.Port}
		if a.Port == 0 {
			a.Port = 22
		}
		if slices.Contains(shown, a) {
			continue
		}
		shown = append(shown, a)
		own = append(own, TrustedHost{a, k.Keys(a.Host, a.Port)})
	}
	rest, hidden := k.Others(shown)
	for _, a := range rest {
		if len(others) == limit {
			more = true
			break
		}
		if keys := k.Keys(a.Host, a.Port); len(keys) > 0 {
			others = append(others, TrustedHost{a, keys})
		}
	}
	return own, others, more, hidden
}

// hosts adds known_hosts, newly written: comments and lines that the web does
// not show are not in it.
func (x *exporter) hosts(items []json.RawMessage, limit int) error {
	var data []byte
	dir, err := x.p.openSSH(false)
	if err == nil {
		defer dir.Close()
		if data, err = readPlain(dir, "known_hosts", maxKnownHosts); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return &loadError{errKnownHosts.Error(), err}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var sources []config.Source
	for _, item := range items {
		if s, err := decode[config.Source](item); err == nil {
			sources = append(sources, s)
		}
	}
	own, others, more, hidden := parseKnownHosts(data).Trusted(sources, limit)
	if x.notes.HiddenHosts = hidden; more {
		x.notes.MoreHosts = limit
	}
	var b bytes.Buffer
	lines := map[string]bool{}
	for _, h := range slices.Concat(own, others) {
		if len(h.Keys) == 0 {
			x.notes.NewHosts = append(x.notes.NewHosts, fmt.Sprintf("%s:%d", x.shown(h.Host), h.Port))
			continue
		}
		x.Hosts++
		for _, k := range h.Keys {
			if !lines[k.Line] {
				lines[k.Line] = true
				b.WriteString(k.Line + "\n")
			}
		}
	}
	x.notes.Hosts = b.Len() > 0
	if b.Len() > 0 && !x.add("known_hosts", b.Bytes()) {
		return errExportFull
	}
	return nil
}

// exportPlugin has the fields of a plugin block that may be in an export.
type exportPlugin struct {
	Name           string             `json:"name"`
	Description    string             `json:"description,omitempty"` // as written
	Enabled        *bool              `json:"enabled,omitempty"`
	Allow          []string           `json:"allow,omitempty"`
	SSH            *config.PluginSSH  `json:"ssh,omitempty"`
	HTTP           *config.PluginHTTP `json:"http,omitempty"`
	TimeoutSeconds int                `json:"timeoutSeconds,omitempty"`
	Instances      int                `json:"instances,omitempty"`
	Opts           json.RawMessage    `json:"opts,omitempty"` // as written
	Git            string             `json:"git,omitempty"`
	Ref            string             `json:"ref,omitempty"`
	Subdir         string             `json:"subdir,omitempty"`
}

func (x *exporter) plugins(items []json.RawMessage) (out []exportPlugin, err error) {
	var dir *os.Root
	if !x.counting {
		if dir, err = x.p.openPlugins(false); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if err == nil {
			defer dir.Close()
		}
	}
	seen := map[string]bool{}
	for _, item := range items {
		r, err := decode[config.PluginRef](item)
		name := r.Name
		if err != nil {
			name = entryKey(item, "name")
		}
		good, why := exportPlugin{}, whyInvalid
		if err == nil {
			good, why = x.block(r, item)
		}
		if name != "" && seen[name] {
			why = whyTaken
		}
		seen[name] = true
		if why == "" {
			n, ok := 0, true
			if dir != nil {
				n, ok = x.pluginFiles(dir, name)
			}
			if !ok {
				why = fmt.Sprintf(lang.T("with its files the download would have more than %[1]d files or %[2]d MB", "a fájljaival együtt a letöltés több lenne %[1]d fájlnál vagy %[2]d MB-nál"), MaxTreeFiles, MaxTreeSize>>20)
			} else if n == 0 {
				x.notes.NoFiles = append(x.notes.NoFiles, name)
				if good.Git != "" {
					x.notes.ToSync = append(x.notes.ToSync, name)
				}
			}
		}
		if why != "" {
			x.notes.PluginsOut = append(x.notes.PluginsOut, leftOut{x.shown(name), why})
			continue
		}
		x.unknown(name, item, pluginKeys)
		if _, ok := blockDescription(item); !ok {
			x.notes.Unknown = append(x.notes.Unknown, leftOut{name, keyDescription + lang.T(" (not a text)", " (nem szöveg)")})
		}
		for _, v := range valuesAt(item, "ssh") {
			x.unknown(name+", ssh", v, jsonKeys(config.PluginSSH{}))
		}
		for _, v := range valuesAt(item, "http") {
			x.unknown(name+", http", v, jsonKeys(config.PluginHTTP{}))
		}
		if r.Allows(config.CapFS) {
			x.notes.NoFS = append(x.notes.NoFS, name)
		}
		for _, c := range []struct {
			name  string
			there bool
		}{{config.CapSSH, r.SSH != nil}, {config.CapFS, r.FS != nil}, {config.CapHTTP, r.HTTP != nil}} {
			if c.there && !r.Allows(c.name) {
				x.notes.Unknown = append(x.notes.Unknown, leftOut{name, c.name + lang.T(" (the allow list does not permit it)", " (az allow lista nem engedi)")})
			}
		}
		if r.Path != "" {
			x.notes.Unknown = append(x.notes.Unknown, leftOut{name, lang.T("path (the hub does not use it)", "path (a hub nem használja)")})
		}
		if r.Git != good.Git {
			x.notes.Unknown = append(x.notes.Unknown, leftOut{name, lang.T("git (its address is not a plain https:// address and may hold a password)", "git (a címe nem egyszerű https:// cím, és jelszó lehet benne)")})
		}
		if !x.counting && good.Git != "" {
			if t, err := x.gitToken(name); err == nil && t.Origin == gitOrigin(good.Git) {
				x.notes.Private = append(x.notes.Private, name)
			}
		}
		if good.SSH != nil {
			x.keys[good.SSH.IdentityFile] = append(x.keys[good.SSH.IdentityFile], name+" (plugin)")
		}
		if h := good.HTTP; h != nil {
			x.secret(h.TokenFile, name+" (token)")
			x.secret(h.CAFile, name+lang.T(" (certificate, PEM)", " (tanúsítvány, PEM)"))
			x.notes.PlainHTTP = x.notes.PlainHTTP || h.TokenFile != "" && strings.HasPrefix(strings.ToLower(h.BaseURL), "http:")
		}
		x.notes.Plugins = append(x.notes.Plugins, name)
		out = append(out, good)
	}
	return out, nil
}

// gitToken needs the lock that the exporter holds.
func (x *exporter) gitToken(name string) (gitToken, error) {
	dir, err := x.p.openSecrets(false)
	if err != nil {
		return gitToken{}, err
	}
	defer dir.Close()
	return readGitTokenFile(dir, gitTokenPrefix+name)
}

// block returns the copy of a plugin block, or why there is none. The
// folders of its fs capability are on the hub's server. mcplogview does not
// start with the capability and no folder, so the copy has neither, and it is
// switched off, as the plugin counts on them.
func (x *exporter) block(r config.PluginRef, raw json.RawMessage) (exportPlugin, string) {
	var file struct {
		Opts json.RawMessage `json:"opts"`
	}
	r.Path = "" // of no effect in the hub
	if json.Unmarshal(raw, &file) != nil || r.Validate() != nil {
		return exportPlugin{}, whyInvalid
	}
	out := exportPlugin{Name: r.Name, Enabled: r.Enabled, TimeoutSeconds: r.TimeoutSeconds, Instances: r.Instances}
	out.Description, _ = blockDescription(raw)
	if r.Opts != nil {
		out.Opts = file.Opts
	}
	for _, a := range r.Allow {
		if a != config.CapFS {
			out.Allow = append(out.Allow, a)
		}
	}
	if r.Allows(config.CapFS) {
		out.Enabled = new(bool)
	}
	if r.Allows(config.CapSSH) {
		key, ok := ownKey(r.SSH.IdentityFile)
		if !ok || config.ValidSSHTarget("localhost", r.SSH.User) != nil {
			return exportPlugin{}, whyInvalid
		}
		out.SSH = &config.PluginSSH{AllowedCIDRs: r.SSH.AllowedCIDRs, User: r.SSH.User, IdentityFile: key, Port: r.SSH.Port, StrictHostKeyChecking: r.SSH.StrictHostKeyChecking}
	}
	if r.Allows(config.CapHTTP) {
		out.HTTP = &config.PluginHTTP{BaseURL: r.HTTP.BaseURL}
		for _, f := range []struct {
			from string
			to   *string
		}{{r.HTTP.TokenFile, &out.HTTP.TokenFile}, {r.HTTP.CAFile, &out.HTTP.CAFile}} {
			if f.from == "" {
				continue
			}
			var ok bool
			if *f.to, ok = ownSecret(x.ID, f.from); !ok {
				return exportPlugin{}, whyInvalid
			}
		}
	}
	if gitURLOK(r.Git) && !strings.ContainsAny(r.Git, "?#") {
		out.Git, out.Ref, out.Subdir = r.Git, r.Ref, r.Subdir
	}
	if what := x.own.inJSON(out); what != "" {
		return exportPlugin{}, what + inBlock
	}
	return out, ""
}

// pluginFiles adds name.lua and the folder name, where the plugin host looks
// for the plugin, and returns how many files these are. It adds none of them
// and returns false when they do not all fit.
func (x *exporter) pluginFiles(dir *os.Root, name string) (n int, ok bool) {
	before, outBefore := x.Export, len(x.notes.FilesOut)
	seen, full := 0, false
	take := func(from *os.Root, file, entry string) {
		data, err := readPlain(from, file, MaxTreeSize)
		what := x.own.in(data)
		if what == "" {
			what = x.own.in([]byte(entry))
		}
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			x.fileOut(entry, whyUnusable)
		case what != "":
			x.fileOut(entry, what+inFile)
		case !x.canHold(entry):
			x.fileOut(entry, whyName)
		case x.add(entry, data):
			n++
		default:
			full = true
		}
	}
	take(dir, name+".lua", "plugins/"+name+".lua")
	folder, err := openDir(dir, name, false)
	if err == nil {
		defer folder.Close()
		_ = fs.WalkDir(folder.FS(), ".", func(file string, d fs.DirEntry, err error) error {
			if seen++; seen > 2*MaxTreeFiles { // folders and what is left out count, too
				full = true
			}
			switch entry := path.Join("plugins", name, file); {
			case full:
				return fs.SkipAll
			case err != nil:
				x.fileOut(entry, whyUnusable)
				return fs.SkipDir
			case file != "." && SkipCopy(d.Name()):
				if d.IsDir() {
					return fs.SkipDir
				}
			case !d.IsDir():
				take(folder, filepath.FromSlash(file), entry)
			}
			return nil
		})
	} else if !errors.Is(err, fs.ErrNotExist) {
		x.fileOut("plugins/"+name, whyUnusable)
	}
	if full {
		x.files, x.size, x.names = before.files, before.size, entryNames{}
		for _, f := range x.files {
			x.names.add(f.name)
		}
		x.notes.FilesOut = x.notes.FilesOut[:outBefore]
		return 0, false
	}
	return n, true
}
