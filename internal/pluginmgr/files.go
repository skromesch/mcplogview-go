package pluginmgr

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
)

// staleStage is the age at which a stage cannot belong to a sync that runs.
const staleStage = time.Hour

// errNotOurs means that a plugin's folder was not made from a "path".
var errNotOurs = errors.New("not installed by sync from a folder or zip file")

// marker is what Sync leaves in a folder that it made from a "path" or from a
// folder of a repository. The lock file is not enough: it may have come from
// somebody else, with the config.
type marker struct {
	SHA256 string `json:"sha256"` // of the files as installed
	// Of a repository only.
	Git    string `json:"git,omitempty"`
	Subdir string `json:"subdir,omitempty"`
	Commit string `json:"commit,omitempty"`
}

// installedFiles tells what is in the plugin's folder: made is the digest of
// the files that Sync put there, and dirty whether they were changed since. The
// error is errNotOurs for any other folder and fs.ErrNotExist for none.
func (m *Manager) installedFiles(ctx context.Context, name string) (made string, dirty bool, err error) {
	mk, dirty, err := m.installedMarker(ctx, name)
	return mk.SHA256, dirty, err
}

// installedMarker is installedFiles with all that Sync noted.
func (m *Manager) installedMarker(ctx context.Context, name string) (mk marker, dirty bool, err error) {
	st, err := os.Lstat(m.dest(name))
	if err != nil {
		return marker{}, false, err
	}
	if !st.IsDir() {
		return marker{}, false, errNotOurs
	}
	dir, err := os.OpenRoot(m.Dir())
	if err != nil {
		return marker{}, false, err
	}
	defer dir.Close()
	path := filepath.Join(name, MarkerFile)
	if st, err := dir.Lstat(path); err != nil || !st.Mode().IsRegular() || st.Size() > 4096 {
		return marker{}, false, errNotOurs
	}
	if b, err := dir.ReadFile(path); err != nil || json.Unmarshal(b, &mk) != nil || mk.SHA256 == "" {
		return marker{}, false, errNotOurs
	}
	src, err := OpenSource(dir, name)
	if err != nil {
		return marker{}, false, err
	}
	defer src.Close()
	now, err := src.InstalledDigest(ctx)
	if ctx.Err() != nil {
		return marker{}, false, ctx.Err()
	}
	return mk, err != nil || now != mk.SHA256, nil
}

// openPath opens the plugin's "path". Links on the way to it, and it itself
// being one, are the user's own choice.
func (m *Manager) openPath(p config.PluginRef) (*Source, error) {
	real, err := filepath.EvalSymlinks(config.ResolvePath(filepath.Dir(m.LockPath), p.Path))
	if err != nil {
		return nil, err
	}
	if real, err = filepath.Abs(real); err != nil {
		return nil, err
	}
	st, err := os.Stat(real)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() && !strings.EqualFold(filepath.Ext(real), ".zip") {
		return nil, fmt.Errorf("%s is neither a folder nor a .zip file", real)
	}
	// A folder must not be installed into itself.
	if dir, err := filepath.EvalSymlinks(m.Dir()); err == nil && st.IsDir() {
		dest := filepath.Join(dir, p.Name)
		if within(real, dest) || within(dest, real) {
			return nil, fmt.Errorf("%s is, has or lies in the folder that the plugin is installed into; a plugin that is already in a plugin directory needs no \"path\"", real)
		}
	}
	root, err := os.OpenRoot(filepath.Dir(real))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	src, err := OpenSource(root, filepath.Base(real))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", real, err)
	}
	return src, nil
}

// within reports whether path is dir or lies in it.
func within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && filepath.IsLocal(rel)
}

// syncFiles is syncOne for a plugin with a "path".
func (m *Manager) syncFiles(ctx context.Context, p config.PluginRef, lock Lock, update bool, warned *bool) (action, digest string, err error) {
	dest := m.dest(p.Name)
	dir, err := os.OpenRoot(m.Dir())
	if err != nil {
		return "", "", err
	}
	defer dir.Close()
	restoreOldOf(dir, p.Name)

	mk, dirty, err := m.installedMarker(ctx, p.Name)
	made := mk.SHA256
	if mk.Git != "" { // from when it came from a repository
		made = ""
	}
	switch {
	case errors.Is(err, errNotOurs):
		return "", "", fmt.Errorf("%s exists but was %w; move it away or remove it", dest, err)
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return "", "", err
	case dirty:
		return "", "", fmt.Errorf("the files in %s were changed since sync installed them; move the folder away to keep the changes, or remove it", dest)
	}

	locked := ""
	if e, ok := lock[p.Name]; ok && !update && e.Path == p.Path {
		locked = e.SHA256
	}
	src, err := m.openPath(p)
	if err == nil {
		defer src.Close()
		digest, err = src.Digest(ctx)
	}
	if err != nil {
		if locked != "" && made == locked && ctx.Err() == nil {
			return fmt.Sprintf("unchanged (path cannot be read: %v)", err), locked, nil
		}
		return "", "", err
	}
	if locked != "" && digest != locked {
		if made == locked {
			return fmt.Sprintf("unchanged (path has other files, %s; take them with --update)", short(digest)), locked, nil
		}
		return "", "", fmt.Errorf("path has the files %s, but the lock file wants %s; take the new ones with sync --update", short(digest), short(locked))
	}
	if made == digest {
		return "unchanged", digest, nil
	}

	if made == "" && !*warned {
		fmt.Fprintln(m.Out, installWarning)
		*warned = true
	}
	got, old, err := putFiles(ctx, dir, src, p.Name, marker{SHA256: digest})
	if err != nil {
		return "", "", err
	}
	if !old {
		return "installed", got, nil
	}
	return "updated", got, nil
}

// putFiles installs the files of src as the folder name of dir, with mk in it, and
// tells whether they replaced others. They must have the digest in mk, if there
// is one.
func putFiles(ctx context.Context, dir *os.Root, src *Source, name string, mk marker) (digest string, replaced bool, err error) {
	RemoveStages(dir, staleStage)
	stage, err := NewStage(dir)
	if err != nil {
		return "", false, err
	}
	defer dir.RemoveAll(stage)
	files, err := dir.OpenRoot(stage)
	if err != nil {
		return "", false, err
	}
	defer files.Close()
	digest, err = src.Install(ctx, files)
	if err != nil {
		return "", false, err
	}
	if mk.SHA256 != "" && digest != mk.SHA256 {
		return "", false, errors.New("the files in path changed while they were read; try again")
	}
	mk.SHA256 = digest
	b, err := json.Marshal(mk)
	if err != nil {
		return "", false, err
	}
	if err := files.WriteFile(MarkerFile, append(b, '\n'), 0o644); err != nil {
		return "", false, err
	}
	if err := dir.Chmod(stage, 0o755); err != nil {
		return "", false, err
	}
	files.Close() // Windows renames no open folder
	old, err := Exchange(dir, stage, name, func(string) error { return nil })
	if err != nil {
		return "", false, err
	}
	if old != "" {
		_ = Discard(dir, old) // the next sync tries again
	}
	return digest, old != "", nil
}

// syncSubdir is syncOne for a plugin in a folder of its repository. The clone
// is only made for the time of the sync.
func (m *Manager) syncSubdir(ctx context.Context, p config.PluginRef, lock Lock, update bool, warned *bool) (action, commit string, err error) {
	dest := m.dest(p.Name)
	dir, err := os.OpenRoot(m.Dir())
	if err != nil {
		return "", "", err
	}
	defer dir.Close()
	restoreOldOf(dir, p.Name)

	made, dirty, err := m.installedMarker(ctx, p.Name)
	switch {
	case errors.Is(err, errNotOurs):
		// It may be from before the block had a subdir.
		if m.checkClone(ctx, dest, p.Git) != nil {
			return "", "", fmt.Errorf("%s exists but was not installed by sync; move it away or remove it", dest)
		}
		status, err := gitRun(ctx, dest, "status", "--porcelain")
		if err != nil {
			return "", "", err
		}
		dirty = strings.TrimSpace(status) != ""
	case errors.Is(err, fs.ErrNotExist):
		if !*warned {
			fmt.Fprintln(m.Out, installWarning)
			*warned = true
		}
	case err != nil:
		return "", "", err
	}
	if dirty {
		return "", "", fmt.Errorf("the files in %s were changed since sync installed them; move the folder away to keep the changes, or remove it", dest)
	}

	e := lock[p.Name]
	locked := !update && e.Git == p.Git && e.Ref == p.Ref && e.Subdir == p.Subdir && e.Commit != ""
	if locked && !commitRe.MatchString(e.Commit) {
		return "", "", fmt.Errorf("lock file has an invalid commit %q; fix it or run sync --update", e.Commit)
	}
	same := func(commit string) bool { return made.Git == p.Git && made.Subdir == p.Subdir && made.Commit == commit }
	if locked && same(e.Commit) {
		return "unchanged", e.Commit, nil
	}

	RemoveStages(dir, staleStage)
	clone, err := NewStage(dir)
	if err != nil {
		return "", "", err
	}
	defer dir.RemoveAll(clone)
	work := filepath.Join(m.Dir(), clone)
	if _, err := gitRun(ctx, m.Dir(), "clone", "--quiet", "--no-checkout", "--", p.Git, work); err != nil {
		return "", "", err
	}
	if commit = e.Commit; !locked {
		if commit, err = resolveRef(ctx, work, p.Ref); err != nil {
			return "", "", err
		}
	}
	if same(commit) {
		return "unchanged", commit, nil
	}
	if _, err := revParse(ctx, work, commit); err != nil {
		return "", "", fmt.Errorf("the repository has no commit %s", commit)
	}
	// git follows no link here, so the folder is one of the repository's own.
	if kind, err := gitRun(ctx, work, "cat-file", "-t", commit+":"+p.Subdir); err != nil || strings.TrimSpace(kind) != "tree" {
		return "", "", fmt.Errorf("the repository has no folder %q at %s", p.Subdir, short(commit))
	}
	if _, err := gitRun(ctx, work, "checkout", "--quiet", "--detach", commit); err != nil {
		return "", "", err
	}
	folder := filepath.Join(clone, filepath.FromSlash(p.Subdir))
	if st, err := dir.Lstat(filepath.Join(folder, "init.lua")); err != nil || !st.Mode().IsRegular() {
		return "", "", fmt.Errorf("the folder %q of the repository has no init.lua at %s", p.Subdir, short(commit))
	}
	src, err := OpenSource(dir, folder)
	if err != nil {
		return "", "", err
	}
	defer src.Close()
	_, replaced, err := putFiles(ctx, dir, src, p.Name, marker{Git: p.Git, Subdir: p.Subdir, Commit: commit})
	if err != nil {
		return "", "", err
	}
	if replaced {
		return "updated", commit, nil
	}
	return "cloned", commit, nil
}

// leaveSubdir takes away what syncSubdir installed, for a block that has no
// subdir any more. It returns how to bring it back if the clone fails.
func (m *Manager) leaveSubdir(ctx context.Context, p config.PluginRef) (back func(ok bool), err error) {
	none := func(bool) {}
	if exists(filepath.Join(m.dest(p.Name), ".git")) {
		return none, nil
	}
	mk, dirty, err := m.installedMarker(ctx, p.Name)
	if err != nil || mk.Git != p.Git {
		return none, nil // syncOne tells what is wrong with it
	}
	dest := m.dest(p.Name)
	if dirty {
		return none, fmt.Errorf("the files in %s were changed since sync installed them; move the folder away to keep the changes, or remove it", dest)
	}
	dir, err := os.OpenRoot(m.Dir())
	if err != nil {
		return none, err
	}
	old := oldPrefix + p.Name + "." + rand.Text() // which restoreOldOf knows, should the program end
	if err := dir.Rename(p.Name, old); err != nil {
		dir.Close()
		return none, err
	}
	return func(ok bool) {
		defer dir.Close()
		if !ok {
			_ = dir.RemoveAll(p.Name)
			_ = dir.Rename(old, p.Name)
			return
		}
		_ = Discard(dir, old)
	}, nil
}

// listFiles fills in the state of a plugin with a "path" or "subdir".
func (m *Manager) listFiles(ctx context.Context, r *Row) {
	mk, dirty, err := m.installedMarker(ctx, r.Name)
	made := mk.SHA256
	if r.Subdir != "" {
		made = mk.Commit
	}
	r.Installed = made
	switch {
	case errors.Is(err, fs.ErrNotExist):
		r.State = StateMissing
	case errors.Is(err, errNotOurs):
		r.State = StateForeign
		if r.Subdir != "" && m.checkClone(ctx, m.dest(r.Name), r.Git) == nil {
			r.State = StateMismatch // from before it had a subdir
		}
	case err != nil || dirty:
		r.State = StateDirty
	case made != r.Locked || mk.Git != r.Git || mk.Subdir != r.Subdir:
		r.State = StateMismatch
	default:
		r.State = StateOK
	}
}
