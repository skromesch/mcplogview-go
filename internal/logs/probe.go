package logs

import (
	"bytes"
	"context"
	"fmt"

	"github.com/skromesch/mcplogview-go/internal/config"
)

// IsFolderError is returned for a source whose path is a folder.
type IsFolderError struct{ Path string }

func (e *IsFolderError) Error() string {
	return fmt.Sprintf("%s is a folder, not a log file", e.Path)
}

// Probe checks cheaply that a source is reachable and readable, without
// transferring log content. Used by `mcplogview check` and the configurator.
func Probe(src config.Source) error { return probe(context.Background(), src, RunScript) }

// runner runs a script where src lives and returns its output, also when it
// fails.
type runner func(ctx context.Context, src config.Source, script string) ([]byte, error)

func probe(ctx context.Context, src config.Source, run runner) error {
	switch src.Type {
	case config.SourceLocal:
		f, err := openLocal(src)
		if err != nil {
			return err
		}
		defer f.Close()
		if st, err := f.Stat(); err != nil {
			return err
		} else if st.IsDir() {
			return &IsFolderError{Path: src.Path}
		}
		return nil
	case config.SourceSSH:
		return probeScript(ctx, run, src, fmt.Sprintf(
			`test -r %[1]s || { echo "%[2]smissing"; exit 12; }; test ! -d %[1]s || { echo "%[2]sfolder"; exit 12; }; echo ok`, shellQuote(src.Path), errPrefix))
	case config.SourceDocker:
		return probeScript(ctx, run, src, dockerScript(src.Container, "", "", 0, 0, true))
	}
	return fmt.Errorf("unknown source type %q", src.Type)
}

func probeScript(ctx context.Context, run runner, src config.Source, script string) error {
	ctx, cancel := context.WithTimeout(ctx, sshTimeout)
	defer cancel()

	out, err := run(ctx, src, script)
	if bytes.HasPrefix(out, []byte(errPrefix)) {
		if src.Type == config.SourceDocker {
			return parseDockerFailure(src, out)
		}
		if bytes.HasPrefix(out, []byte(errPrefix+"folder")) {
			return &IsFolderError{Path: src.Path}
		}
		return &RemoteFileNotFoundError{Path: src.Path}
	}
	return err
}
