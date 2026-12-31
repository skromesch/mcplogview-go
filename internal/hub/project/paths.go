// Package project loads the folder of one hub project and applies the rules
// that keep projects apart from each other and from the server. The content
// of mcplogview.json is written by project admins and is not trusted here.
package project

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Paths gives the places inside a project folder. Root is
// <data>/projects/<id>; its last element is the project id.
type Paths struct{ Root string }

func (p Paths) Config() string     { return filepath.Join(p.Root, "mcplogview.json") }
func (p Paths) Keys() string       { return filepath.Join(p.Root, "ssh", "keys") }
func (p Paths) KnownHosts() string { return filepath.Join(p.Root, "ssh", "known_hosts") }
func (p Paths) Secrets() string    { return filepath.Join(p.Root, "secrets") }
func (p Paths) Plugins() string    { return filepath.Join(p.Root, "plugins") }
func (p Paths) Skills() string     { return filepath.Join(p.Root, "log-skills") }

// MuxDir is the project's own folder for ssh control sockets. It is short
// because a socket path is limited to about 100 bytes and ssh adds a 40-byte
// name. Use it only through logs.PrepareMuxDir.
func (p Paths) MuxDir() string {
	sum := sha256.Sum256([]byte(filepath.Base(p.Root)))
	return "/tmp/mlvhub-" + hex.EncodeToString(sum[:])[:12]
}

// dataDir is the hub's data folder.
func (p Paths) dataDir() string {
	dir := filepath.Dir(filepath.Dir(p.Root))
	if abs, err := filepath.Abs(dir); err == nil {
		return abs
	}
	return dir
}

// abs makes a path from the config file absolute: relative ones start at the
// project folder. "~" has no special meaning.
func (p Paths) abs(path string) (string, error) {
	if !filepath.IsAbs(path) {
		path = filepath.Join(p.Root, path)
	}
	return filepath.Abs(path)
}

// relInside returns path relative to dir when path is dir or lies below it.
// It compares path elements only; resolve symlinks first.
func relInside(dir, path string) (string, bool) {
	rel, err := filepath.Rel(dir, path)
	return rel, err == nil && filepath.IsLocal(rel)
}

// resolve returns path without symlinks. When the end of the path does not
// exist, the nearest existing parent is resolved and exists is false. A
// symlink with a missing target is an error, because it may lead anywhere.
func resolve(path string) (real string, exists bool, err error) {
	rest := ""
	for cur := path; ; cur = filepath.Dir(cur) {
		real, err := filepath.EvalSymlinks(cur)
		if err == nil {
			return filepath.Join(real, rest), rest == "", nil
		}
		if !errors.Is(err, fs.ErrNotExist) || cur == filepath.Dir(cur) {
			return "", false, err
		}
		if _, lerr := os.Lstat(cur); !errors.Is(lerr, fs.ErrNotExist) {
			return "", false, err
		}
		rest = filepath.Join(filepath.Base(cur), rest)
	}
}

// keyFile resolves an identityFile to a regular file inside ssh/keys. The
// folder itself must not lead elsewhere either.
func (p Paths) keyFile(name string) (string, bool) {
	// ssh expands ${VAR} in the path it is given, which is the resolved one.
	unsafe := func(s string) bool { return hasControl(s) || strings.Contains(s, "${") }
	if name == "" || unsafe(name) {
		return "", false
	}
	path, err := p.abs(name)
	if err != nil {
		return "", false
	}
	root, err := p.realRoot()
	if err != nil {
		return "", false
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil || unsafe(real) {
		return "", false
	}
	if _, ok := relInside(filepath.Join(root, "ssh", "keys"), real); !ok {
		return "", false
	}
	st, err := os.Lstat(real)
	return real, err == nil && st.Mode().IsRegular()
}

func (p Paths) realRoot() (string, error) {
	abs, err := filepath.Abs(p.Root)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

// skillsDirOK reports whether dir (absolute or relative to the working
// directory) stays inside the project after resolving symlinks. The folders ssh
// and secrets are refused: skills are shown to readers, keys and tokens are not.
func (p Paths) skillsDirOK(dir string) bool {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	root, err := p.realRoot()
	if err != nil {
		return false
	}
	real, _, err := resolve(dir)
	if err != nil {
		return false
	}
	rel, ok := relInside(root, real)
	first, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
	// The file system may ignore case.
	return ok && !strings.EqualFold(first, "ssh") && !strings.EqualFold(first, "secrets")
}

// insideGrant finds the granted root that holds path. It returns the root as
// granted and path below it, so that opening the file through os.Root works.
// The path keeps its symlinks where possible: a "current.log" link must be
// followed at each read, not once.
//
// A root that has to do with the data folder counts for nothing. It was refused
// when it was granted, but a missing one can have become a link since. That can
// also happen after this look, so whoever opens the root checks it again, see
// config.Source.Forbidden and config.PluginFS.
func (p Paths) insideGrant(roots []string, path string) (root, inRoot, real string, exists, ok bool) {
	path = filepath.Clean(path)
	real, exists, err := resolve(path)
	if err != nil {
		return "", "", "", false, false
	}
	for _, r := range roots {
		if !filepath.IsAbs(r) {
			continue
		}
		r = filepath.Clean(r)
		realRoot, err := filepath.EvalSymlinks(r)
		if err != nil {
			continue
		}
		if in, err := touches(p.dataDir(), realRoot); in || err != nil {
			continue
		}
		rel, in := relInside(realRoot, real)
		if !in {
			continue
		}
		for _, base := range []string{r, realRoot} {
			if l, in := relInside(base, path); in {
				rel = l
				break
			}
		}
		return r, filepath.Join(r, rel), real, exists, true
	}
	return "", "", "", false, false
}
