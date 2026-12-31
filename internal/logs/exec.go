package logs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
)

// localRun executes a POSIX shell script on this machine. Replaced in tests.
var localRun = func(ctx context.Context, script string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "sh", "-c", script)
	OwnGroup(cmd) // a docker command that hangs must end, too
	return output(cmd)
}

// PipeDelay is how long to wait for the output of a command that has ended: a
// process it left behind (a ControlPersist master, a killed shell's child) can
// keep the pipes open.
const PipeDelay = 2 * time.Second

// Ended returns the error of a finished command without exec.ErrWaitDelay: that
// one only says that a process left behind kept a pipe open after the command
// itself had succeeded.
func Ended(err error) error {
	if errors.Is(err, exec.ErrWaitDelay) {
		return nil
	}
	return err
}

// output runs cmd and returns its stdout, also when it fails.
func output(cmd *exec.Cmd) ([]byte, error) {
	cmd.WaitDelay = PipeDelay
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	err = Ended(err)
	if msg := strings.TrimSpace(stderr.String()); err != nil && msg != "" {
		err = fmt.Errorf("%w: %s", err, msg)
	}
	return out, err
}

// RunScript runs a shell script where the source lives: locally, or on the
// remote host through the system ssh client, and returns its stdout. The call
// is bounded by ctx and sshTimeout.
func RunScript(ctx context.Context, src config.Source, script string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, sshTimeout)
	defer cancel()
	if src.Host != "" {
		return runRemote(ctx, src, script)
	}
	return localRun(ctx, script)
}

// ErrOutputTooLarge is returned by RunScriptLimit when stdout exceeds the limit.
var ErrOutputTooLarge = errors.New("output too large")

// maxStderrBytes bounds the stderr kept for error messages by streamRun.
const maxStderrBytes = 64 << 10

// streamRun runs name with args, streaming stdout into the given writer.
// Replaced in tests.
var streamRun = func(ctx context.Context, name string, args []string, stdout io.Writer) error {
	return runStreaming(exec.CommandContext(ctx, name, args...), stdout)
}

func runStreaming(cmd *exec.Cmd, stdout io.Writer) error {
	stderr := &discardExcess{limit: maxStderrBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.WaitDelay = PipeDelay
	err := Ended(cmd.Run())
	if msg := strings.TrimSpace(stderr.buf.String()); err != nil && msg != "" {
		err = fmt.Errorf("%w: %s", err, msg)
	}
	return err
}

// discardExcess keeps the first limit bytes and silently drops the rest. It
// never fails: a failing writer would stop os/exec draining the pipe, and the
// process would block (or die of SIGPIPE) and lose its real exit status.
type discardExcess struct {
	buf   bytes.Buffer
	limit int
}

func (w *discardExcess) Write(p []byte) (int, error) {
	if room := w.limit - w.buf.Len(); room > 0 {
		w.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

// capWriter keeps at most limit bytes. On the first write past the limit it
// records the overflow, calls cancel (if set) and fails the write.
type capWriter struct {
	buf    bytes.Buffer
	limit  int64
	over   bool
	cancel func()
}

func (w *capWriter) Write(p []byte) (int, error) {
	if w.over {
		return 0, ErrOutputTooLarge
	}
	room := w.limit - int64(w.buf.Len())
	if int64(len(p)) > room {
		w.buf.Write(p[:room])
		w.overflow()
		return int(room), ErrOutputTooLarge
	}
	return w.buf.Write(p)
}

func (w *capWriter) overflow() {
	w.over = true
	if w.cancel != nil {
		w.cancel()
	}
}

// RunScriptLimit is RunScript with stdout bounded to limit bytes while it
// streams in: once more arrives, the command is killed and ErrOutputTooLarge
// returned, so memory use never exceeds limit regardless of the output size.
func RunScriptLimit(ctx context.Context, src config.Source, script string, limit int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, sshTimeout)
	defer cancel()
	out := &capWriter{limit: limit, cancel: cancel}
	var err error
	if src.Host != "" {
		err = streamRemote(ctx, src, script, out)
	} else {
		err = streamRun(ctx, "sh", []string{"-c", script}, out)
	}
	if out.over {
		return nil, ErrOutputTooLarge
	}
	if err != nil {
		return nil, err
	}
	return out.buf.Bytes(), nil
}
