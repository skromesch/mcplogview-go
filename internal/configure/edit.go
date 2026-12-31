// Package configure edits mcplogview config files without disturbing the
// settings it does not manage, and provides helpers for the interactive wizard.
package configure

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"syscall"

	"github.com/skromesch/mcplogview-go/internal/config"
)

// File is a config file on disk. Unknown or unmanaged keys are kept verbatim.
type File struct {
	Path    string
	raw     map[string]json.RawMessage
	digest  string
	onDisk  []byte // what Open read or Save wrote last; nil: no file
	Sources []config.Source
	// extra holds the keys of each source object that config.Source does not
	// know, by source id, so they survive edits and reordering of Sources.
	extra map[string][]field
	// FileMode is the mode Save gives the file. With 0 an existing file keeps
	// its mode and a new one gets 0644, or 0600 when it holds an auth token.
	FileMode os.FileMode
	// ReplaceLink makes Save put the file in the place of a link instead of
	// writing where the link leads.
	ReplaceLink bool
}

// knownSourceKeys are the JSON keys config.Source reads (its json tags).
var knownSourceKeys = func() []string {
	var keys []string
	t := reflect.TypeOf(config.Source{})
	for i := 0; i < t.NumField(); i++ {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if name != "" && name != "-" {
			keys = append(keys, name)
		}
	}
	return keys
}()

// isKnownSourceKey matches like encoding/json does, ignoring case.
func isKnownSourceKey(k string) bool {
	for _, n := range knownSourceKeys {
		if strings.EqualFold(k, n) {
			return true
		}
	}
	return false
}

// keyOrder is the preferred top-level key order when writing.
var keyOrder = []string{"transport", "logging", "skillsDir", "sources"}

// Open reads path, or returns an empty File if it does not exist yet.
func Open(path string) (*File, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		data, err = nil, nil
	} else if data == nil {
		data = []byte{}
	}
	if err != nil {
		return nil, err
	}
	return parse(path, data)
}

// WithoutChanges returns the File without the changes made since Open or the last
// Save. It does not look at the disk.
func (f *File) WithoutChanges() (*File, error) {
	old, err := parse(f.Path, f.onDisk)
	if err == nil {
		old.FileMode, old.ReplaceLink = f.FileMode, f.ReplaceLink
	}
	return old, err
}

// parse reads the content of a config file; nil stands for no file.
func parse(path string, data []byte) (*File, error) {
	f := &File{Path: path, raw: map[string]json.RawMessage{}, extra: map[string][]field{}, digest: digestOf(data), onDisk: data}
	if len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &f.raw); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
		if f.raw == nil { // the file holds null
			f.raw = map[string]json.RawMessage{}
		}
	}
	if rawSources, ok := f.raw["sources"]; ok {
		if err := json.Unmarshal(rawSources, &f.Sources); err != nil {
			return nil, fmt.Errorf("parse sources in %s: %w", path, err)
		}
		var items []json.RawMessage
		if err := json.Unmarshal(rawSources, &items); err != nil {
			return nil, fmt.Errorf("parse sources in %s: %w", path, err)
		}
		for i, it := range items {
			obj, err := decodeObject(it)
			if err != nil {
				return nil, fmt.Errorf("parse sources in %s: %w", path, err)
			}
			var unknown []field
			for _, fl := range obj {
				if !isKnownSourceKey(fl.key) {
					unknown = append(unknown, fl)
				}
			}
			if _, dup := f.extra[f.Sources[i].ID]; len(unknown) > 0 && !dup {
				f.extra[f.Sources[i].ID] = unknown
			}
		}
	}
	return f, nil
}

// digestOf returns "" for nil, which stands for no file.
func digestOf(data []byte) string {
	if data == nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// ErrChanged is returned by Save when somebody else changed the file since Open
// or the last Save. The file is left as it is.
var ErrChanged = errors.New("the config file was changed by another program meanwhile")

// checkUnchanged compares the file with what this File knows of it.
func (f *File) checkUnchanged() error {
	data, err := os.ReadFile(f.Path)
	missing := errors.Is(err, os.ErrNotExist)
	if err != nil && !missing {
		return err
	}
	if missing != (f.onDisk == nil) || !bytes.Equal(data, f.onDisk) {
		return ErrChanged
	}
	return nil
}

// Digest is the hex SHA-256 of the bytes Open read, or "" for a file that did
// not exist. It does not change when the File is edited or saved.
func (f *File) Digest() string { return f.digest }

// Find returns the index of the source with the given id, or -1.
func (f *File) Find(id string) int {
	for i, s := range f.Sources {
		if s.ID == id {
			return i
		}
	}
	return -1
}

// Add validates and appends a source. Ids must be unique.
func (f *File) Add(s Source) error {
	src := Normalize(s)
	if err := src.Validate(); err != nil {
		return err
	}
	if f.Find(src.ID) >= 0 {
		return fmt.Errorf("source %q already exists", src.ID)
	}
	delete(f.extra, src.ID)
	f.Sources = append(f.Sources, src)
	return nil
}

// Update replaces the source with the given id in place. The new id may be
// the same or any id no other source has. Keys of the source that
// config.Source does not know stay with it.
func (f *File) Update(id string, s Source) error {
	i := f.Find(id)
	if i < 0 {
		return fmt.Errorf("no source with id %q", id)
	}
	src := Normalize(s)
	if err := src.Validate(); err != nil {
		return err
	}
	if src.ID != id && f.Find(src.ID) >= 0 {
		return fmt.Errorf("source %q already exists", src.ID)
	}
	if src.ID != id {
		if x, ok := f.extra[id]; ok {
			delete(f.extra, id)
			f.extra[src.ID] = x
		}
	}
	f.Sources[i] = src
	return nil
}

// Remove deletes a source by id.
func (f *File) Remove(id string) error {
	i := f.Find(id)
	if i < 0 {
		return fmt.Errorf("no source with id %q", id)
	}
	f.Sources = append(f.Sources[:i], f.Sources[i+1:]...)
	delete(f.extra, id)
	return nil
}

// SetDisabled switches a source off (true) or on (false).
func (f *File) SetDisabled(id string, disabled bool) error {
	i := f.Find(id)
	if i < 0 {
		return fmt.Errorf("no source with id %q", id)
	}
	f.Sources[i].Disabled = disabled
	return nil
}

// Source is an alias so callers do not need to import config just for this.
type Source = config.Source

// Normalize drops fields that do not apply to the source type, so files stay
// minimal and `ssh` sources get their default port.
func Normalize(s config.Source) config.Source {
	switch s.Type {
	case config.SourceLocal, "":
		s.Type = config.SourceLocal
		s.Container = ""
		s.Host, s.User, s.IdentityFile, s.Port, s.StrictHostKeyChecking = "", "", "", 0, false
	case config.SourceSSH:
		s.Container = ""
		if s.Port == 0 {
			s.Port = 22
		}
	case config.SourceDocker:
		s.Path = ""
		if s.Host == "" {
			s.User, s.IdentityFile, s.Port, s.StrictHostKeyChecking = "", "", 0, false
		}
	}
	return s
}

// fileMode keeps an existing file's permissions (never widening them) and
// restricts files holding an auth token to the owner.
func (f *File) fileMode() os.FileMode {
	if f.FileMode != 0 {
		return f.FileMode
	}
	mode := os.FileMode(0o644)
	if st, err := os.Stat(f.Path); err == nil {
		mode = st.Mode().Perm()
	}
	if t, ok := f.raw["transport"]; ok && bytes.Contains(t, []byte(`"authToken"`)) {
		mode = 0o600
	}
	return mode
}

// Transport returns the transport settings as written in the file, on top of
// the defaults.
func (f *File) Transport() (config.Transport, error) {
	t := config.Defaults().Transport
	if raw, ok := f.raw["transport"]; ok {
		if err := json.Unmarshal(raw, &t); err != nil {
			return t, fmt.Errorf("parse transport in %s: %w", f.Path, err)
		}
	}
	return t, nil
}

// UpdateTransport sets and removes keys inside the "transport" object while
// keeping every other key in it. A nil value removes the key.
func (f *File) UpdateTransport(changes map[string]any) error {
	obj := map[string]json.RawMessage{}
	if raw, ok := f.raw["transport"]; ok {
		if err := json.Unmarshal(raw, &obj); err != nil {
			return fmt.Errorf("parse transport in %s: %w", f.Path, err)
		}
		if obj == nil { // "transport": null
			obj = map[string]json.RawMessage{}
		}
	}
	for k, v := range changes {
		if v == nil {
			delete(obj, k)
			continue
		}
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		obj[k] = b
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	f.raw["transport"] = b
	return nil
}

// NewToken returns a random URL-safe auth token (192 bits).
func NewToken() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// followLinks returns the file that path leads to, also when that one does not
// exist (yet).
func followLinks(path string) (string, error) {
	for range 40 {
		to, err := os.Readlink(path)
		if err != nil {
			if st, serr := os.Lstat(path); serr == nil && st.Mode()&os.ModeSymlink != 0 {
				return "", err
			}
			return path, nil // no link, or nothing there
		}
		if !filepath.IsAbs(to) {
			// ".." in a link counts from where its folder really is
			dir, err := filepath.EvalSymlinks(filepath.Dir(path))
			if err != nil {
				return "", err
			}
			to = filepath.Join(dir, to)
		}
		path = to
	}
	return "", fmt.Errorf("too many links: %s", path)
}

// Save writes the file atomically (temp file + rename), creating directories. A
// link stays one: the file it leads to is written. When the file is not what
// Open read or Save wrote last, Save returns ErrChanged.
func (f *File) Save() error {
	if f.Sources == nil {
		f.Sources = []config.Source{}
	}
	srcJSON, err := f.marshalSources()
	if err != nil {
		return err
	}
	f.raw["sources"] = srcJSON

	var buf bytes.Buffer
	buf.WriteString("{\n")
	keys := orderedKeys(f.raw)
	for i, k := range keys {
		var pretty bytes.Buffer
		if err := json.Indent(&pretty, f.raw[k], "  ", "  "); err != nil {
			return err
		}
		name, _ := json.Marshal(k)
		fmt.Fprintf(&buf, "  %s: %s", name, pretty.String())
		if i < len(keys)-1 {
			buf.WriteString(",")
		}
		buf.WriteString("\n")
	}
	buf.WriteString("}\n")

	if err := os.MkdirAll(filepath.Dir(f.Path), 0o755); err != nil {
		return err
	}
	target := f.Path
	if !f.ReplaceLink {
		if target, err = followLinks(f.Path); err != nil {
			return err
		}
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".mcplogview-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		tmp.Close()
		return err
	}
	// Else the rename could reach the disk before the content, and a power cut
	// would leave an empty file. Some file systems cannot sync.
	if err := syncFile(tmp); err != nil && !errors.Is(err, errors.ErrUnsupported) && !errors.Is(err, syscall.EINVAL) {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), f.fileMode()); err != nil {
		return err
	}
	if err := f.checkUnchanged(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), target); err != nil {
		return err
	}
	f.onDisk = buf.Bytes()
	return nil
}

// syncFile is replaced by tests.
var syncFile = (*os.File).Sync

func orderedKeys(m map[string]json.RawMessage) []string {
	seen := map[string]bool{}
	var keys []string
	for _, k := range keyOrder {
		if _, ok := m[k]; ok {
			keys = append(keys, k)
			seen[k] = true
		}
	}
	var rest []string
	for k := range m {
		if !seen[k] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	return append(keys, rest...)
}

// marshalSources encodes Sources, appending each source's unknown keys. A
// source without any is written exactly as json.Marshal writes it.
func (f *File) marshalSources() (json.RawMessage, error) {
	if len(f.extra) == 0 {
		return json.Marshal(f.Sources)
	}
	items := make([]json.RawMessage, len(f.Sources))
	for i, s := range f.Sources {
		b, err := json.Marshal(s)
		if err != nil {
			return nil, err
		}
		if x := f.extra[s.ID]; len(x) > 0 {
			obj, err := decodeObject(b)
			if err != nil {
				return nil, err
			}
			b = encodeObject(append(obj, x...))
		}
		items[i] = b
	}
	return json.Marshal(items)
}
