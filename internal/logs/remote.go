package logs

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"

	"github.com/skromesch/mcplogview-go/internal/config"
)

// Remote scripts run in a login shell, whose profile may print something. The
// script therefore starts with a line that nobody can know beforehand, and
// everything up to that line is dropped.

const (
	beginPrefix = "__MCPLOGVIEW_BEGIN__:"
	// maxNoise caps what is read before that line.
	maxNoise = 1 << 20
)

// remoteCommand returns the command that runs script on a remote host, and the
// line that comes before the output of script. The command does not contain
// the line itself, so a profile that lists processes does not print it.
func remoteCommand(script string) (command string, begin []byte) {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails
	id := hex.EncodeToString(b)
	return "sh -lc " + shellQuote(`printf "__MCPLOGVIEW_%s__:%s\n" BEGIN `+id+`; `+script), []byte(beginPrefix + id + "\n")
}

func errNoBegin() error {
	return &InvalidSSHResponseError{Msg: "the remote shell did not run the command"}
}

// runRemote runs script on the host of src and returns its output, also when
// it fails.
func runRemote(ctx context.Context, src config.Source, script string) ([]byte, error) {
	command, begin := remoteCommand(script)
	out, err := sshRun(ctx, BuildSSHArgs(src, command))
	_, out, found := bytes.Cut(out, begin)
	if err == nil && !found {
		err = errNoBegin()
	}
	return out, err
}

// streamRemote is runRemote with the output going to out while it comes in.
func streamRemote(ctx context.Context, src config.Source, script string, out *capWriter) error {
	command, begin := remoteCommand(script)
	w := &afterLine{line: begin, out: out}
	err := streamRun(ctx, "ssh", BuildSSHArgs(src, command), w)
	if err == nil && !w.found {
		err = errNoBegin()
	}
	return err
}

// afterLine passes on what comes after the first occurrence of line.
type afterLine struct {
	line    []byte
	out     *capWriter
	found   bool
	pending []byte // the end of what was dropped: line may have started there
	dropped int
}

var _ io.Writer = (*afterLine)(nil)

func (w *afterLine) Write(p []byte) (int, error) {
	if w.found {
		return w.out.Write(p)
	}
	w.pending = append(w.pending, p...)
	_, rest, found := bytes.Cut(w.pending, w.line)
	if !found {
		if w.dropped += len(p); w.dropped > maxNoise {
			w.out.overflow()
			return 0, ErrOutputTooLarge
		}
		if n := len(w.pending) - len(w.line) + 1; n > 0 {
			w.pending = append(w.pending[:0], w.pending[n:]...)
		}
		return len(p), nil
	}
	w.found, w.pending = true, nil
	if len(rest) > 0 {
		if _, err := w.out.Write(rest); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}
