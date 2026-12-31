package logs

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/confine"
)

const (
	maxBounded = 1 << 20 // bytes of output
	maxListed  = 10_000  // entries of a local folder
)

// ProbeContext is Probe for a server that trusts neither the source nor its
// host: it ends with ctx, together with the processes it started, and takes a
// limited amount of output.
func ProbeContext(ctx context.Context, src config.Source) error { return probe(ctx, src, runBounded) }

// ListDirContext is ListDir with the limits of ProbeContext. A local folder is
// read through loc.Root, which must be set, so that no link leads out of it; a
// link that does is listed as a file.
func ListDirContext(ctx context.Context, loc config.Source, dir string) ([]DirEntry, error) {
	if loc.Host != "" {
		return listRemote(ctx, loc, dir, runBounded)
	}
	if loc.Root == "" {
		return nil, errors.New("a local folder needs a root")
	}
	rel, err := filepath.Rel(loc.Root, dir)
	if err != nil {
		return nil, err
	}
	root, err := openRoot(loc)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := confine.OpenDir(root, rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	items, err := f.ReadDir(maxListed)
	if len(items) == 0 && err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	var entries []DirEntry
	for _, it := range items {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		isDir := it.IsDir()
		if it.Type()&os.ModeSymlink != 0 {
			st, err := root.Stat(filepath.Join(rel, it.Name()))
			isDir = err == nil && st.IsDir()
		}
		entries = append(entries, DirEntry{Name: it.Name(), IsDir: isDir})
	}
	sortEntries(entries)
	return entries, nil
}

// runBounded is RunScript without output beyond maxBounded and without
// processes that outlive the call.
func runBounded(ctx context.Context, src config.Source, script string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, sshTimeout)
	defer cancel()
	out := &capWriter{limit: maxBounded, cancel: cancel}
	var err error
	if src.Host != "" {
		err = streamRemote(ctx, src, script, out)
	} else {
		cmd := exec.CommandContext(ctx, "sh", "-c", script)
		OwnGroup(cmd)
		err = runStreaming(cmd, out)
	}
	if out.over {
		return nil, ErrOutputTooLarge
	}
	return out.buf.Bytes(), err
}
