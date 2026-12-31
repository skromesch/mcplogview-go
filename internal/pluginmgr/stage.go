package pluginmgr

import (
	"crypto/rand"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
)

// New files are put together in a folder with stagePrefix next to the plugin's
// own, which is of no use once that has ended. One with oldPrefix, the plugin's
// name, a dot and a random text is the version that was being replaced: it is
// the only copy if the program ended at that moment.
const (
	stagePrefix = ".sync-"
	oldPrefix   = ".old-"
)

// NewStage makes an empty folder in dir for new files.
func NewStage(dir *os.Root) (name string, err error) {
	name = stagePrefix + rand.Text()
	return name, dir.Mkdir(name, 0o700)
}

// RemoveStages removes the stages older than age that an earlier run left,
// except those with the names in keep.
func RemoveStages(dir *os.Root, age time.Duration, keep ...string) {
	entries, _ := fs.ReadDir(dir.FS(), ".")
	for _, e := range entries {
		if !IsStage(e.Name()) || slices.Contains(keep, e.Name()) {
			continue
		}
		if st, err := e.Info(); err == nil && time.Since(st.ModTime()) >= age {
			_ = dir.RemoveAll(e.Name())
		}
	}
}

// IsStage reports whether a folder with this name is a stage.
func IsStage(name string) bool { return strings.HasPrefix(name, stagePrefix) }

// Exchange makes stage the folder name in dir. old is the folder with the files
// that were replaced, "" if there were none. done then records the exchange, and
// may move old away; when it fails, or anything else, everything is as it was.
// If old is still there afterwards, the caller calls Discard.
func Exchange(dir *os.Root, stage, name string, done func(old string) error) (old string, err error) {
	old = oldPrefix + name + "." + rand.Text()
	if err = dir.Rename(name, old); errors.Is(err, fs.ErrNotExist) {
		old = ""
	} else if err != nil {
		return "", err
	}
	if err = dir.Rename(stage, name); err == nil {
		if err = done(old); err == nil {
			return old, nil
		}
		_ = dir.Rename(name, stage)
	}
	if old != "" {
		_ = dir.Rename(old, name)
	}
	return "", err
}

// Discard removes a folder of dir. It gets the name of a stage first, so that
// one that is half removed never comes back.
func Discard(dir *os.Root, name string) error {
	gone := stagePrefix + rand.Text()
	if err := dir.Rename(name, gone); err != nil {
		return err
	}
	return dir.RemoveAll(gone)
}

// RestoreOld puts back the versions whose replacement did not get into place,
// and removes those that were replaced, except of the plugins in keep. Of
// several versions the newest comes back, and the others stay for the next time.
// Nothing else may be changing dir.
func RestoreOld(dir *os.Root, keep ...string) { restoreOldOf(dir, "", keep...) }

// restoreOldOf is RestoreOld for one plugin, or for all.
func restoreOldOf(dir *os.Root, only string, keep ...string) {
	entries, _ := fs.ReadDir(dir.FS(), ".")
	done := map[string]bool{}
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), oldPrefix)
		name, _, _ := strings.Cut(rest, ".")
		if !ok || !e.IsDir() || done[name] || only != "" && name != only || slices.Contains(keep, name) || (config.PluginRef{Name: name}).Validate() != nil {
			continue
		}
		done[name] = true
		olds := oldsOf(dir, name)
		if _, err := dir.Lstat(name); errors.Is(err, fs.ErrNotExist) {
			_ = dir.Rename(olds[0], name)
		} else if err == nil {
			for _, old := range olds {
				_ = Discard(dir, old)
			}
		}
	}
}

// OldOf returns the folder with the version of the plugin that was being
// replaced when the program ended, or "". Of several it is the newest.
func OldOf(dir *os.Root, name string) string {
	if olds := oldsOf(dir, name); len(olds) > 0 {
		return olds[0]
	}
	return ""
}

// oldsOf returns all of them, the newest first. One that still has its EntryFile
// is newer than one without: it got into place while the other one waited.
func oldsOf(dir *os.Root, name string) (olds []string) {
	type age struct {
		noted bool
		at    time.Time
	}
	ages := map[string]age{}
	entries, _ := fs.ReadDir(dir.FS(), ".")
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), oldPrefix+name+".") {
			var a age
			if st, err := e.Info(); err == nil {
				a.at = st.ModTime()
			}
			_, err := dir.Lstat(filepath.Join(e.Name(), EntryFile))
			a.noted = err == nil
			ages[e.Name()] = a
			olds = append(olds, e.Name())
		}
	}
	slices.SortStableFunc(olds, func(x, y string) int {
		a, b := ages[x], ages[y]
		if a.noted != b.noted {
			if a.noted {
				return -1
			}
			return 1
		}
		return b.at.Compare(a.at)
	})
	return olds
}
