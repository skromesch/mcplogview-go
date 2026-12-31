package project

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

// SourceEntry is one source of the config file, in effect or not.
type SourceEntry struct {
	Source  config.Source // as written; zero when it does not decode
	Checked config.Source // from CheckSource; zero when the entry is refused
	ID      string        // as in Issue, safe to show
	Refused string        // why the entry has no effect, as in Issue.Msg
}

// SourceFile is what the config file says about sources. Digest is for Edit,
// which refuses the file unless it is Editable.
type SourceFile struct {
	Entries  []SourceEntry
	Digest   string
	Editable bool
}

// ReadSources reads the sources from the config file, in its order. The error
// is safe to show, as that of Load.
func ReadSources(p Paths, g store.Grants) (SourceFile, error) {
	raw, exists, err := readConfig(p)
	if err != nil {
		return SourceFile{}, err
	}
	var f SourceFile
	if exists {
		sum := sha256.Sum256(raw)
		f.Digest = hex.EncodeToString(sum[:])
	}
	var file struct {
		Sources []json.RawMessage `json:"sources"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		return f, parseError(raw, err)
	}
	if !isObject(raw) {
		return f, errNoObject
	}
	f.Entries, f.Editable = checkSources(p, g, file.Sources)
	return f, nil
}

var errNoObject = &loadError{msg: lang.T("mcplogview.json is not a JSON object.", "A mcplogview.json nem JSON objektum.")}

// checkSources applies the rules to all sources of a file. decoded is false
// when one of them is not a source at all.
func checkSources(p Paths, g store.Grants, items []json.RawMessage) (out []SourceEntry, decoded bool) {
	decoded = true
	seen := map[string]bool{}
	for _, item := range items {
		var e SourceEntry
		s, err := decode[config.Source](item)
		// The decoded id counts: with repeated keys entryKey may differ.
		id := s.ID
		if err != nil {
			id, decoded = entryKey(item, "id"), false
		} else {
			e.Source = s
			e.Checked, err = CheckSource(p, g, s)
		}
		if id != "" && seen[id] {
			err = errors.New(lang.T("An earlier source already has this ID.", "Ez az azonosító már szerepel egy korábbi forrásnál."))
		}
		seen[id] = true
		e.ID = showID(id)
		if err != nil {
			e.Checked, e.Refused = config.Source{}, err.Error()
		}
		out = append(out, e)
	}
	return out, decoded
}

// CheckDir checks a folder that is to be listed for choosing a local file. The
// result is for logs.ListDirContext: Path is the folder and Root the granted
// one that confines the listing. The error is safe to show.
func CheckDir(p Paths, g store.Grants, dir string) (config.Source, error) {
	path, err := p.abs(dir)
	if dir == "" || hasControl(dir) || err != nil {
		return config.Source{}, errDir
	}
	root, inRoot, real, exists, ok := p.insideGrant(g.Roots, path)
	if !ok || !exists || !isDir(real) {
		return config.Source{}, errDir
	}
	return config.Source{Type: config.SourceLocal, Path: inRoot, Root: root, Forbidden: p.dataDir()}, nil
}

var errDir = errors.New(lang.T("This folder does not exist, or is not allowed for the project.", "Ez a mappa nem létezik, vagy nincs a projekthez engedélyezve."))
