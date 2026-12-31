package project

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/configure"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
	"github.com/skromesch/mcplogview-go/internal/logs"
)

// Issue is one part of the config file that is not in effect.
type Issue struct {
	Kind string // "config", "source" or "plugin"
	ID   string // source id or plugin name as written, shortened, safe to show
	Msg  string // without server paths
}

// maxIssueID is how many characters of an id an Issue shows.
const maxIssueID = 64

var sourceID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

var (
	msgKey     = lang.T("identityFile can only be an existing file in the project's ssh/keys folder.", "Az identityFile csak a projekt ssh/keys mappájában lévő, létező fájl lehet.")
	msgUser    = lang.T("The user name is missing or invalid.", "A felhasználónév hiányzik vagy érvénytelen.")
	msgLocal   = lang.T("The file is not in a folder that is allowed for the project.", "A fájl nincs a projekthez engedélyezett mappában.")
	msgPort    = lang.T("The port must be a number from 1 to 65535.", "A port 1 és 65535 közötti szám lehet.")
	msgFormat  = lang.T("The entry has the wrong format.", "A bejegyzés formátuma hibás.")
	msgSkills  = lang.T("skillsDir can only be a folder inside the project folder, other than ssh and secrets; the default folder is in effect.", "A skillsDir csak a projekt mappáján belüli mappa lehet, az ssh és a secrets mappa kivételével; az alapértelmezett mappa van érvényben.")
	msgDefault = lang.T("The log-skills folder points outside the project folder, so it is not used.", "A log-skills mappa a projekt mappáján kívülre mutat, ezért nincs használatban.")
)

// loadError is safe to show; the cause, which may name a path, is only
// reachable through Unwrap.
type loadError struct {
	msg   string
	cause error
}

func (e *loadError) Error() string { return e.msg }
func (e *loadError) Unwrap() error { return e.cause }

// storageError is one of the fixed errors with ErrStorage and its cause.
func storageError(fixed *loadError, cause error) error {
	return &loadError{fixed.msg, errors.Join(fixed.cause, cause)}
}

// Detail returns err for the hub's log: with the cause, which pages must not
// show because it may name a path of the server.
func Detail(err error) error {
	var e *loadError
	if !errors.As(err, &e) || e.cause == nil {
		return err
	}
	return fmt.Errorf("%w (%s)", err, strings.Join(strings.FieldsFunc(Detail(e.cause).Error(), isLineEnd), "; "))
}

// Load reads the project's config file and keeps what the rules allow. A bad
// source or plugin is left out with an Issue, the others stay in order. The
// error means that the file as a whole cannot be read or parsed; a missing
// file is an empty config. Transport, logging and pluginDirs in the file have
// no effect.
func Load(p Paths, g store.Grants) (config.Config, []Issue, error) {
	raw, _, err := readConfig(p)
	if err != nil {
		return config.Config{}, nil, err
	}
	return check(p, g, raw)
}

// readConfig reads the config file; a missing one reads as an empty config.
func readConfig(p Paths) (raw []byte, exists bool, err error) {
	raw, err = os.ReadFile(p.Config())
	if errors.Is(err, fs.ErrNotExist) {
		return []byte("{}"), false, nil
	}
	if err != nil {
		return nil, false, &loadError{lang.T("mcplogview.json cannot be read.", "A mcplogview.json nem olvasható."), err}
	}
	return raw, true, nil
}

// check is Load for the content of a config file.
func check(p Paths, g store.Grants, raw []byte) (config.Config, []Issue, error) {
	var file struct {
		Sources   []json.RawMessage `json:"sources"`
		Plugins   []json.RawMessage `json:"plugins"`
		SkillsDir json.RawMessage   `json:"skillsDir"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		return config.Config{}, nil, parseError(raw, err)
	}
	if !isObject(raw) {
		return config.Config{}, nil, errNoObject
	}

	cfg := config.Defaults()
	cfg.Logging.Enabled = false
	cfg.Logging.SelfSourceID, cfg.Logging.SelfSourceLabel = "", ""
	cfg.ConfineSkills = true
	cfg.PluginDirs = []string{p.Plugins()}
	cfg.Plugins = []config.PluginRef{}

	var issues []Issue
	var msg string
	if cfg.SkillsDir, msg = skillsDir(p, file.SkillsDir); msg != "" {
		issues = append(issues, Issue{Kind: "config", Msg: msg})
	}

	entries, _ := checkSources(p, g, file.Sources)
	for _, e := range entries {
		if e.Refused != "" {
			issues = append(issues, Issue{"source", e.ID, e.Refused})
			continue
		}
		cfg.Sources = append(cfg.Sources, e.Checked)
	}

	for _, e := range checkPlugins(p, g, file.Plugins) {
		if e.Refused != "" {
			issues = append(issues, Issue{"plugin", e.Name, e.Refused})
			continue
		}
		cfg.Plugins = append(cfg.Plugins, e.checked)
	}
	return cfg, issues, nil
}

// CheckSource applies the isolation rules to one source and returns the copy
// to run: without fields that do not belong to its type and with the internal
// switches set. The error is safe to show.
func CheckSource(p Paths, g store.Grants, s config.Source) (config.Source, error) {
	bad := func(msg string) (config.Source, error) { return config.Source{}, errors.New(msg) }

	// Only this function decides about the internal switches.
	s.Multiplex, s.Isolated, s.KnownHostsFile, s.MuxDir, s.Root, s.Forbidden = false, false, "", "", "", ""

	if !sourceID.MatchString(s.ID) {
		return bad(lang.T("The ID must start with a letter or digit and can only have letters without accents, digits, dots, hyphens and underscores.", "Az azonosító betűvel vagy számjeggyel kezdődhet, és csak ékezet nélküli betű, számjegy, pont, kötőjel és aláhúzás lehet benne."))
	}
	if s.Label == "" {
		return bad(lang.T("The label is missing.", "A megnevezés (label) hiányzik."))
	}
	if s.Type == config.SourceDocker && s.Host == "" && (s.User != "" || s.IdentityFile != "" || s.Port != 0) {
		// Meant to be remote: never fall back to the server's own docker.
		return bad(lang.T("A remote Docker source needs a host.", "A távoli Docker-forráshoz hoszt kell."))
	}
	s = configure.Normalize(s)
	if s.Type != config.SourceDocker && (s.Path == "" || hasControl(s.Path)) {
		return bad(lang.T("The path of the file is missing or invalid.", "A fájl útvonala hiányzik vagy érvénytelen."))
	}

	switch s.Type {
	case config.SourceLocal:
		path, err := p.abs(s.Path)
		if err != nil {
			return bad(msgLocal)
		}
		root, inRoot, real, exists, ok := p.insideGrant(g.Roots, path)
		if !ok {
			return bad(msgLocal)
		}
		if exists {
			// Opening a FIFO or a device could block or have side effects.
			if st, err := os.Stat(real); err != nil || !st.Mode().IsRegular() {
				return bad(lang.T("The path does not lead to a readable file.", "Az útvonal nem olvasható fájlra mutat."))
			}
		}
		s.Path, s.Root, s.Forbidden = inRoot, root, p.dataDir()
	case config.SourceSSH, config.SourceDocker:
		if !s.Remote() {
			if !slices.Contains(g.Containers, s.Container) {
				return bad(lang.T("This local container is not allowed for the project.", "Ez a helyi konténer nincs engedélyezve a projekthez."))
			}
			break
		}
		if config.ValidSSHTarget(s.Host, "") != nil {
			return bad(lang.T("The host is missing or invalid.", "A hoszt hiányzik vagy érvénytelen."))
		}
		if s.User == "" || config.ValidSSHTarget(s.Host, s.User) != nil {
			return bad(msgUser)
		}
		if s.Port < 0 || s.Port > 65535 {
			return bad(msgPort)
		}
		key, ok := p.keyFile(s.IdentityFile)
		if !ok {
			return bad(msgKey)
		}
		s.IdentityFile = key
		s.Isolated, s.KnownHostsFile, s.StrictHostKeyChecking = true, p.KnownHosts(), true
	default:
		return bad(lang.T("Unknown source type.", "Ismeretlen forrástípus."))
	}
	if s.Validate() != nil {
		if s.Type == config.SourceDocker {
			return bad(lang.T("The container name is missing or invalid.", "A konténer neve hiányzik vagy érvénytelen."))
		}
		return bad(lang.T("The settings of the source are invalid.", "A forrás beállítása érvénytelen."))
	}
	if s.Isolated {
		s.MuxDir = logs.PrepareMuxDir(p.MuxDir())
	}
	return s, nil
}

// msgGitAddress says why as well, as other git clients take such addresses.
var msgGitAddress = lang.T("The git address of a plugin can only be an https:// address without a user name and password. Without https, others on the network could change the code of the plugin; and what is in the address would show in the block, in downloads and in logs. For a private repository, enter an access token instead. An SSH address cannot be used.",
	"A plugin git címe csak https:// cím lehet, felhasználónév és jelszó nélkül. Https nélkül mások a hálózaton megváltoztathatnák a plugin kódját, ami pedig a címben van, az látszana a blokkban, a letöltésekben és a naplókban. Privát repóhoz hozzáférési tokent adj meg helyette. SSH cím nem használható.")

// CheckPlugin does the same for a plugin. The blocks of capabilities the
// plugin is not allowed to use are dropped. r is not changed.
func CheckPlugin(p Paths, g store.Grants, r config.PluginRef) (config.PluginRef, error) {
	bad := func(msg string) (config.PluginRef, error) { return config.PluginRef{}, errors.New(msg) }

	if (config.PluginRef{Name: r.Name}).Validate() != nil {
		return bad(lang.T("The name of a plugin can only have lower-case letters without accents, digits, hyphens and underscores, and starts with a letter or digit.", "A plugin neve csak ékezet nélküli kisbetűt, számjegyet, kötőjelet és aláhúzást tartalmazhat, és betűvel vagy számjeggyel kezdődik."))
	}
	if !gitURLOK(r.Git) {
		return bad(msgGitAddress)
	}
	if r.Subdir != "" && r.Git == "" {
		return bad(lang.T("The folder in the repository (subdir) needs a git address.", "A repón belüli mappához (subdir) git cím is kell."))
	}
	if config.ValidSubdir(r.Subdir) != nil {
		return bad(lang.T("The folder in the repository (subdir) must look like tools/logs: inside the repository, without a slash at its ends, and without .., \\ and :.", "A repón belüli mappa (subdir) tools/logs alakú lehet: a repón belül, az elején és a végén perjel nélkül, és .., \\ meg : nélkül."))
	}
	r.Path = "" // for mcplogview on somebody's own machine

	if !r.Allows(config.CapSSH) {
		r.SSH = nil
	} else if r.SSH == nil {
		return bad(lang.T("The ssh capability needs the ssh settings, which are missing.", "Az ssh képességhez hiányzik az ssh beállítás."))
	} else {
		ssh := *r.SSH
		if ssh.User == "" || config.ValidSSHTarget("localhost", ssh.User) != nil {
			return bad(msgUser)
		}
		if ssh.Port < 0 || ssh.Port > 65535 {
			return bad(msgPort)
		}
		if ssh.Port == 0 {
			ssh.Port = 22
		}
		key, ok := p.keyFile(ssh.IdentityFile)
		if !ok {
			return bad(msgKey)
		}
		ssh.IdentityFile = key
		ssh.Isolated, ssh.KnownHostsFile, ssh.MuxDir = true, p.KnownHosts(), ""
		ssh.HideRange = true // readers see the errors, but only system administrators the block
		r.SSH = &ssh
	}

	if !r.Allows(config.CapFS) {
		r.FS = nil
	} else if r.FS == nil || len(r.FS.Roots) == 0 {
		return bad(lang.T("The fs capability needs the roots setting, which is missing.", "Az fs képességhez hiányzik a roots beállítás."))
	} else {
		checked := config.PluginFS{Forbidden: p.dataDir()}
		for _, dir := range r.FS.Roots {
			// Each must exist now and is passed on resolved. Whoever can write
			// into the granted folder can still replace it by a link, so it
			// goes with the grant, which counts again at each use.
			path, err := p.abs(dir)
			if dir == "" || err != nil {
				return bad(lang.T("A folder in fs.roots is not in a folder that is allowed for the project, or does not exist.", "Az fs.roots egyik mappája nincs a projekthez engedélyezett mappában, vagy nem létezik."))
			}
			grant, _, real, exists, ok := p.insideGrant(g.Roots, path)
			if !ok || !exists || !isDir(real) {
				return bad(lang.T("A folder in fs.roots is not in a folder that is allowed for the project, or does not exist.", "Az fs.roots egyik mappája nincs a projekthez engedélyezett mappában, vagy nem létezik."))
			}
			checked.Roots, checked.Within = append(checked.Roots, real), append(checked.Within, grant)
		}
		r.FS = &checked
	}

	if !r.Allows(config.CapHTTP) {
		r.HTTP = nil
	} else if r.HTTP == nil {
		return bad(lang.T("The http capability needs the http settings, which are missing.", "A http képességhez hiányzik a http beállítás."))
	} else {
		var err error
		if r.HTTP, err = p.checkHTTP(*r.HTTP); err != nil {
			return config.PluginRef{}, err
		}
	}

	if r.Validate() != nil {
		return bad(lang.T("The settings of the plugin are invalid (allow, allowedCIDRs, instances, timeoutSeconds or ref).", "A plugin beállítása érvénytelen (allow, allowedCIDRs, instances, timeoutSeconds vagy ref)."))
	}
	if r.SSH != nil {
		r.SSH.MuxDir = logs.PrepareMuxDir(p.MuxDir())
	}
	return r, nil
}

// gitURLOK accepts no address or a plain https one. Local paths and file://
// would read the server's disk, ssh would use the server's own ssh
// configuration and keys, and credentials would end up in logs.
func gitURLOK(v string) bool {
	if v == "" {
		return true
	}
	u, err := url.Parse(v)
	return err == nil && strings.HasPrefix(v, "https://") && u.Hostname() != "" && u.User == nil
}

// skillsDir returns the folder to read skills from and, when the configured
// one is refused, a message.
func skillsDir(p Paths, raw json.RawMessage) (dir, msg string) {
	var want string
	if len(raw) > 0 && json.Unmarshal(raw, &want) != nil {
		msg = msgSkills
	}
	if want != "" {
		dir := want
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(p.Root, dir)
		}
		if !hasControl(want) && p.skillsDirOK(dir) {
			return filepath.Clean(dir), ""
		}
		msg = msgSkills
	}
	// A default that does not exist yet is fine.
	if _, err := os.Lstat(p.Skills()); err == nil && !p.skillsDirOK(p.Skills()) {
		return "", msgDefault
	}
	return p.Skills(), msg
}

// parseError describes a syntax error by its line.
func parseError(raw []byte, err error) error {
	var syn *json.SyntaxError
	if errors.As(err, &syn) {
		line := 1 + bytes.Count(raw[:min(int(syn.Offset), len(raw))], []byte{'\n'})
		return &loadError{fmt.Sprintf(lang.T("mcplogview.json is not valid JSON (line %[1]d).", "A mcplogview.json hibás JSON (%[1]d. sor)."), line), err}
	}
	return &loadError{lang.T("mcplogview.json has the wrong structure: sources and plugins must be lists.", "A mcplogview.json felépítése hibás: a sources és a plugins lista kell legyen."), err}
}

func isObject(raw []byte) bool { return bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) }

func decode[T any](raw json.RawMessage) (T, error) {
	var v T
	if !isObject(raw) || json.Unmarshal(raw, &v) != nil {
		return v, errors.New(msgFormat)
	}
	return v, nil
}

// entryKey reads the "id" or "name" of an entry that does not decode.
func entryKey(raw json.RawMessage, key string) string {
	var v struct {
		ID   any `json:"id"`
		Name any `json:"name"`
	}
	if !isObject(raw) || json.Unmarshal(raw, &v) != nil {
		return ""
	}
	s, _ := v.ID.(string)
	if key == "name" {
		s, _ = v.Name.(string)
	}
	return s
}

// showID makes an id from the file safe to show.
func showID(id string) string {
	var b strings.Builder
	n := 0
	for _, r := range id {
		if !unicode.IsPrint(r) { // also direction overrides and the like
			continue
		}
		if n++; n > maxIssueID {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}

func hasControl(s string) bool { return strings.ContainsFunc(s, unicode.IsControl) }

func isDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}
