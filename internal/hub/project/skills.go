package project

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
)

// MaxSkill is the size limit of a log skill in bytes.
const MaxSkill = 256 << 10

const maxSkillID = 200 // the file name has to fit the file system

var (
	errSkillID    = errors.New(lang.T("this source cannot have a skill, because its ID cannot be a file name", "ehhez a forráshoz nem tartozhat skill, mert az azonosítója nem lehet fájlnév"))
	errSkillSize  = errors.New(lang.T("a skill can have at most 256 KB", "a skill legfeljebb 256 KB lehet"))
	errSkillText  = errors.New(lang.T("the text of the skill has an invalid character", "a skill szövegében érvénytelen karakter van"))
	errSkillEmpty = errors.New(lang.T("the text of the skill is empty", "a skill szövege üres"))
	errSkillNone  = errors.New(lang.T("there is no skill for this source", "ehhez a forráshoz nincs skill"))
	errSkillFile  = errors.New(lang.T("the skill's file is not a regular file or is too large, so it cannot be edited here", "a skill fájlja nem közönséges fájl, vagy túl nagy, ezért itt nem szerkeszthető"))
	errSkillsDir  = &loadError{lang.T("the project's log-skills folder cannot be used", "a projekt log-skills mappája nem használható"), ErrStorage}
	errSkillStore = &loadError{lang.T("the skill cannot be saved or deleted", "a skill nem menthető vagy nem törölhető"), ErrStorage}
)

func skillFile(id string) (string, error) {
	if !sourceID.MatchString(id) || len(id) > maxSkillID {
		return "", errSkillID
	}
	return id + ".md", nil
}

// openSkills opens log-skills, refusing a link. p.Root must be resolved.
func (p Paths) openSkills(create bool) (*os.Root, error) {
	root, err := os.OpenRoot(p.Root)
	if err != nil {
		return nil, storageError(errProject, err)
	}
	defer root.Close()
	dir, err := openDir(root, "log-skills", create)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, storageError(errSkillsDir, err)
	}
	return dir, err
}

// Skills returns the ids that have a file in log-skills.
func Skills(p Paths) (map[string]bool, error) {
	out := map[string]bool{}
	p, unlock, err := p.lock()
	if err != nil {
		return out, err
	}
	defer unlock()
	dir, err := p.openSkills(false)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	defer dir.Close()
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return out, storageError(errSkillsDir, err)
	}
	for _, e := range entries {
		if id, ok := strings.CutSuffix(e.Name(), ".md"); ok && !e.IsDir() {
			out[id] = true
		}
	}
	return out, nil
}

// SkillsInUse reports whether the clients get the skills from log-skills. The
// config file can name another folder.
func SkillsInUse(p Paths) bool {
	raw, _, err := readConfig(p)
	var file struct {
		SkillsDir json.RawMessage `json:"skillsDir"`
	}
	if err != nil || json.Unmarshal(raw, &file) != nil {
		return true // another page tells about the broken file
	}
	dir, _ := skillsDir(p, file.SkillsDir)
	return dir == filepath.Clean(p.Skills())
}

// ReadSkill returns the skill of a source and its digest for SaveSkill and
// DeleteSkill; both are empty when there is none. The errors here are
// safe to show.
func ReadSkill(p Paths, id string) (text, digest string, err error) {
	name, err := skillFile(id)
	if err != nil {
		return "", "", err
	}
	p, unlock, err := p.lock()
	if err != nil {
		return "", "", err
	}
	defer unlock()
	dir, err := p.openSkills(false)
	if errors.Is(err, fs.ErrNotExist) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	defer dir.Close()
	return readSkill(dir, name)
}

func readSkill(dir *os.Root, name string) (text, digest string, err error) {
	st, err := dir.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return "", "", nil
	}
	if err != nil {
		return "", "", storageError(errSkillsDir, err)
	}
	if !st.Mode().IsRegular() || st.Size() > MaxSkill {
		return "", "", errSkillFile
	}
	f, err := dir.Open(name)
	if err != nil {
		return "", "", storageError(errSkillsDir, err)
	}
	defer f.Close()
	if now, err := f.Stat(); err != nil || !os.SameFile(st, now) {
		return "", "", errSkillFile
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxSkill+1))
	if err != nil {
		return "", "", storageError(errSkillsDir, err)
	}
	if len(data) > MaxSkill {
		return "", "", errSkillFile
	}
	sum := sha256.Sum256(data)
	return string(data), hex.EncodeToString(sum[:]), nil
}

// SaveSkill writes the skill of a source. digest is that of the text the change
// is based on; when the file differs, the error is ErrConflict. Line ends
// become \n, which the front matter needs. The caller has checked that the
// project has the source.
func SaveSkill(p Paths, id, digest, text string) (size int, err error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	switch {
	case !utf8.ValidString(text):
		return 0, errSkillText
	case len(text) > MaxSkill:
		return 0, errSkillSize
	case strings.TrimSpace(text) == "":
		return 0, errSkillEmpty
	}
	return len(text), changeSkill(p, id, digest, func(dir *os.Root, name string) error {
		return replaceFile(dir, name, []byte(text))
	})
}

// DeleteSkill removes the skill of a source, if it is still the one with the
// digest.
func DeleteSkill(p Paths, id, digest string) error {
	if digest == "" {
		return errSkillNone
	}
	return changeSkill(p, id, digest, func(dir *os.Root, name string) error { return dir.Remove(name) })
}

func changeSkill(p Paths, id, digest string, change func(dir *os.Root, name string) error) error {
	name, err := skillFile(id)
	if err != nil {
		return err
	}
	p, unlock, err := p.lock()
	if err != nil {
		return err
	}
	defer unlock()
	dir, err := p.openSkills(true)
	if err != nil {
		return err
	}
	defer dir.Close()
	_, now, err := readSkill(dir, name)
	if err != nil {
		return err
	}
	if now != digest {
		return ErrConflict
	}
	if err := change(dir, name); err != nil {
		return storageError(errSkillStore, err)
	}
	return nil
}
