package logs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
)

func tmpLog(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "a.log")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReadLocalPaging(t *testing.T) {
	p := tmpLog(t, "a\nb\nc\nd\n")

	r1, err := ReadLocal(p, "", 2)
	if err != nil || strings.Join(r1.Lines, ",") != "a,b" || r1.EOF {
		t.Fatalf("page1: %+v %v", r1, err)
	}
	r2, _ := ReadLocal(p, r1.Cursor, 2)
	if strings.Join(r2.Lines, ",") != "c,d" || !r2.EOF {
		t.Fatalf("page2 (exact fit must report eof): %+v", r2)
	}
	r3, _ := ReadLocal(p, r2.Cursor, 2)
	if len(r3.Lines) != 0 || !r3.EOF || r3.Lines == nil {
		t.Fatalf("page3 must be an empty non-nil slice: %+v", r3)
	}

	// appended data is picked up from the old cursor
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	_, _ = f.WriteString("e\n")
	_ = f.Close()
	r4, _ := ReadLocal(p, r3.Cursor, 10)
	if strings.Join(r4.Lines, ",") != "e" {
		t.Fatalf("append: %+v", r4)
	}
}

func TestReadLocalPartialLastLineAndMultibyte(t *testing.T) {
	p := tmpLog(t, "héllo\nwör")
	r, _ := ReadLocal(p, "", 10)
	if strings.Join(r.Lines, "|") != "héllo" || !r.EOF {
		t.Fatalf("a half-written last line must wait: %+v", r)
	}
	r2, _ := ReadLocal(p, r.Cursor, 10)
	if len(r2.Lines) != 0 {
		t.Fatalf("%+v", r2)
	}
	// the writer finishes the line: it arrives whole, not split
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	_, _ = f.WriteString("ld\n")
	_ = f.Close()
	r3, _ := ReadLocal(p, r2.Cursor, 10)
	if strings.Join(r3.Lines, "|") != "wörld" || !r3.EOF {
		t.Fatalf("%+v", r3)
	}
}

func TestReadLocalCapsHugeLine(t *testing.T) {
	p := tmpLog(t, strings.Repeat("x", maxSSHBytes+1000)+"\nnext\n")
	r, err := ReadLocal(p, "", 10)
	if err != nil || len(r.Lines) != 1 || len(r.Lines[0]) != maxSSHBytes || r.EOF {
		t.Fatalf("one read must stop at %d bytes: lines=%d err=%v eof=%v", maxSSHBytes, len(r.Lines), err, r.EOF)
	}
	r2, _ := ReadLocal(p, r.Cursor, 10)
	if strings.Join(r2.Lines, "|") != strings.Repeat("x", 1000)+"|next" || !r2.EOF {
		t.Fatalf("rest of the long line, then the next: %d lines", len(r2.Lines))
	}
}

func TestBuildSSHArgsRefusesChangedHostKeysByDefault(t *testing.T) {
	got := strings.Join(BuildSSHArgs(sshSource(), "cmd"), " ")
	if !strings.Contains(got, "StrictHostKeyChecking=accept-new") {
		t.Fatalf("default must be accept-new, got %q", got)
	}
}

func TestReadLocalTruncationAndBadCursor(t *testing.T) {
	p := tmpLog(t, "one\ntwo\nthree\n")
	r, _ := ReadLocal(p, "", 10)

	if err := os.WriteFile(p, []byte("x\n"), 0o644); err != nil { // truncate in place
		t.Fatal(err)
	}
	r2, _ := ReadLocal(p, r.Cursor, 10)
	if strings.Join(r2.Lines, ",") != "x" {
		t.Fatalf("truncated file must restart from 0: %+v", r2)
	}

	r3, err := ReadLocal(p, "%%%not-base64%%%", 10)
	if err != nil || strings.Join(r3.Lines, ",") != "x" {
		t.Fatalf("bad cursor must restart: %+v %v", r3, err)
	}
}

func TestReadLocalMissingFile(t *testing.T) {
	if _, err := ReadLocal(filepath.Join(t.TempDir(), "nope"), "", 1); err == nil {
		t.Fatal("expected error")
	}
}

func TestReadLocalLargeFileDoesNotNeedWholeRead(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 200000; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	p := tmpLog(t, b.String())
	r, _ := ReadLocal(p, "", 3)
	if strings.Join(r.Lines, ",") != "line 0,line 1,line 2" || r.EOF {
		t.Fatalf("%+v", r)
	}
}

func sshSource() config.Source {
	return config.Source{Type: config.SourceSSH, ID: "r", Label: "R", Host: "h", Port: 22, User: "u", IdentityFile: "/k", Path: "/var/log/it's.log"}
}

func withSSH(t *testing.T, fn func(args []string) ([]byte, error)) {
	t.Helper()
	old := sshRun
	sshRun = func(_ context.Context, args []string) ([]byte, error) {
		out, err := fn(args)
		return append(beginOf(args), out...), err
	}
	t.Cleanup(func() { sshRun = old })
}

var beginID = regexp.MustCompile(` BEGIN ([0-9a-f]{32}); `)

// beginOf is the line that the remote command in args prints first.
func beginOf(args []string) []byte {
	if m := beginID.FindStringSubmatch(args[len(args)-1]); m != nil {
		return []byte(beginPrefix + m[1] + "\n")
	}
	return nil
}

// scriptOf is the remote command in args without its random part.
func scriptOf(args []string) string {
	return beginID.ReplaceAllString(args[len(args)-1], " BEGIN; ")
}

func TestBuildSSHArgs(t *testing.T) {
	s := sshSource()
	s.StrictHostKeyChecking = true
	got := strings.Join(BuildSSHArgs(s, "cmd"), " ")
	want := "-i /k -p 22 -o BatchMode=yes -o StrictHostKeyChecking=yes -- u@h cmd"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestReadSSHHappyPathAndCursor(t *testing.T) {
	var gotArgs []string
	withSSH(t, func(args []string) ([]byte, error) {
		gotArgs = args
		return []byte("__MCPLOGVIEW_SIZE__:12\nl1\nl2\nl3\n"), nil
	})
	r, err := ReadSSH(context.Background(), sshSource(), "", 2)
	if err != nil || strings.Join(r.Lines, ",") != "l1,l2" || r.EOF {
		t.Fatalf("%+v %v", r, err)
	}
	remote := gotArgs[len(gotArgs)-1]
	if !strings.Contains(remote, `'\''`) || !strings.Contains(remote, "REQ_OFFSET=0") || !strings.Contains(remote, "head -c") {
		t.Fatalf("remote command: %s", remote)
	}

	// the returned cursor drives the next request offset
	r2, _ := ReadSSH(context.Background(), sshSource(), r.Cursor, 2)
	_ = r2
	if !strings.Contains(gotArgs[len(gotArgs)-1], "REQ_OFFSET=6") {
		t.Fatalf("second request must continue at byte 6: %s", gotArgs[len(gotArgs)-1])
	}

	// cursor from another source is ignored
	other := sshSource()
	other.Host = "elsewhere"
	_, _ = ReadSSH(context.Background(), other, r.Cursor, 2)
	if !strings.Contains(gotArgs[len(gotArgs)-1], "REQ_OFFSET=0") {
		t.Fatal("foreign cursor must be ignored")
	}
}

func TestReadSSHErrors(t *testing.T) {
	t.Run("missing file via exit status", func(t *testing.T) {
		withSSH(t, func([]string) ([]byte, error) {
			return []byte("__MCPLOGVIEW_ERR__:missing\n"), errors.New("exit status 12")
		})
		var nf *RemoteFileNotFoundError
		if _, err := ReadSSH(context.Background(), sshSource(), "", 1); !errors.As(err, &nf) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("transport failure surfaces", func(t *testing.T) {
		withSSH(t, func([]string) ([]byte, error) { return nil, errors.New("permission denied") })
		if _, err := ReadSSH(context.Background(), sshSource(), "", 1); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("bad header", func(t *testing.T) {
		withSSH(t, func([]string) ([]byte, error) { return []byte("garbage\nx\n"), nil })
		var inv *InvalidSSHResponseError
		if _, err := ReadSSH(context.Background(), sshSource(), "", 1); !errors.As(err, &inv) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("no newline at all", func(t *testing.T) {
		withSSH(t, func([]string) ([]byte, error) { return []byte("x"), nil })
		var inv *InvalidSSHResponseError
		if _, err := ReadSSH(context.Background(), sshSource(), "", 1); !errors.As(err, &inv) {
			t.Fatalf("got %v", err)
		}
	})
}

func TestReadSSHCapKeepsWholeLinesOnly(t *testing.T) {
	line := strings.Repeat("x", 99) + "\n"
	body := strings.Repeat(line, maxSSHBytes/len(line)+1)
	body = body[:maxSSHBytes-7] // cap hit in the middle of a line
	// make len(body) hit exactly the cap, as `head -c` would
	out := "__MCPLOGVIEW_SIZE__:999999999\n" + body
	out += strings.Repeat("y", maxSSHBytes-len(body))
	withSSH(t, func([]string) ([]byte, error) { return []byte(out), nil })

	r, err := ReadSSH(context.Background(), sshSource(), "", 1_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if r.EOF {
		t.Fatal("capped read must not claim eof")
	}
	for _, l := range r.Lines {
		if strings.Contains(l, "y") {
			t.Fatal("partial trailing line leaked into the result")
		}
	}
}

func TestReadSSHRangeMatchesReadSSH(t *testing.T) {
	var scripts []string
	withSSH(t, func(args []string) ([]byte, error) {
		scripts = append(scripts, scriptOf(args))
		return []byte("__MCPLOGVIEW_SIZE__:12\nl1\nl2\nl3\n"), nil
	})
	src := sshSource()
	chunk, err := ReadSSH(context.Background(), src, "", 2)
	if err != nil {
		t.Fatal(err)
	}
	r, err := ReadSSHRange(context.Background(), src, src.Path, 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	if scripts[0] != scripts[1] {
		t.Fatalf("remote command differs:\n%s\n%s", scripts[0], scripts[1])
	}
	if strings.Join(r.Lines, ",") != strings.Join(chunk.Lines, ",") || r.EOF != chunk.EOF {
		t.Fatalf("range %+v vs chunk %+v", r, chunk)
	}
	if r.Offset != 6 || r.Size != 12 {
		t.Fatalf("offset/size: %+v", r)
	}

	// offset is passed through and an offset past the end restarts at 0
	if _, err := ReadSSHRange(context.Background(), src, "/other/p", 6, 2); err != nil || !strings.Contains(scripts[2], "REQ_OFFSET=6") || !strings.Contains(scripts[2], "/other/p") {
		t.Fatalf("offset/path not passed: %v %s", err, scripts[2])
	}
	r, err = ReadSSHRange(context.Background(), src, src.Path, 99, 10)
	if err != nil {
		t.Fatal(err)
	}
	if r.Offset != 9 || strings.Join(r.Lines, ",") != "l1,l2,l3" || !r.EOF {
		t.Fatalf("past-end offset must restart at 0: %+v", r)
	}
}

func TestRunScriptUsesSSHForRemoteSources(t *testing.T) {
	var got []string
	withSSH(t, func(args []string) ([]byte, error) { got = args; return []byte("out"), nil })
	out, err := RunScript(context.Background(), sshSource(), "echo 'x'")
	if err != nil || string(out) != "out" {
		t.Fatalf("%q %v", out, err)
	}
	if scriptOf(got) != "sh -lc "+shellQuote(`printf "__MCPLOGVIEW_%s__:%s\n" BEGIN; echo 'x'`) || !strings.Contains(strings.Join(got, " "), "-i /k") {
		t.Fatalf("args: %q", got)
	}
}

// withStream replaces the bounded runner; fn gets the command name and args.
func withStream(t *testing.T, fn func(ctx context.Context, name string, args []string, stdout io.Writer) error) {
	t.Helper()
	old := streamRun
	streamRun = func(ctx context.Context, name string, args []string, stdout io.Writer) error {
		if name == "ssh" {
			if _, err := stdout.Write(beginOf(args)); err != nil {
				return err
			}
		}
		return fn(ctx, name, args, stdout)
	}
	t.Cleanup(func() { streamRun = old })
}

func TestRunScriptLimitStopsAtLimit(t *testing.T) {
	const limit = 1000
	var ctxErr error
	writes := 0
	withStream(t, func(ctx context.Context, name string, args []string, stdout io.Writer) error {
		chunk := bytes.Repeat([]byte("x"), 300)
		for ctx.Err() == nil && writes < 1_000_000 { // an endless remote "cat"
			writes++
			if _, err := stdout.Write(chunk); err != nil {
				break
			}
		}
		ctxErr = ctx.Err()
		return errors.New("signal: killed")
	})
	out, err := RunScriptLimit(context.Background(), sshSource(), "cat /huge", limit)
	if !errors.Is(err, ErrOutputTooLarge) || out != nil {
		t.Fatalf("got %d bytes, %v", len(out), err)
	}
	if ctxErr == nil {
		t.Fatal("the command's context must be cancelled once the limit is exceeded")
	}
	if writes > 5 {
		t.Fatalf("runner kept writing after the limit: %d writes", writes)
	}
}

func TestCapWriterRetainsAtMostLimit(t *testing.T) {
	cancelled := false
	w := &capWriter{limit: 10, cancel: func() { cancelled = true }}
	for i := 0; i < 5; i++ {
		_, _ = w.Write([]byte("abcdefgh"))
	}
	if w.buf.Len() > 10 || !w.over || !cancelled {
		t.Fatalf("len %d over %v cancelled %v", w.buf.Len(), w.over, cancelled)
	}
}

func TestRunScriptLimitExactlyAtLimitSucceeds(t *testing.T) {
	var gotName string
	var gotArgs []string
	withStream(t, func(_ context.Context, name string, args []string, stdout io.Writer) error {
		gotName, gotArgs = name, args
		_, err := stdout.Write(bytes.Repeat([]byte("y"), 1000))
		return err
	})
	out, err := RunScriptLimit(context.Background(), sshSource(), "echo 'x'", 1000)
	if err != nil || len(out) != 1000 {
		t.Fatalf("%d %v", len(out), err)
	}
	if gotName != "ssh" || scriptOf(gotArgs) != "sh -lc "+shellQuote(`printf "__MCPLOGVIEW_%s__:%s\n" BEGIN; echo 'x'`) {
		t.Fatalf("ran %s %q", gotName, gotArgs)
	}
}

func TestRunScriptLimitPassesCommandErrors(t *testing.T) {
	withStream(t, func(_ context.Context, _ string, _ []string, stdout io.Writer) error {
		_, _ = stdout.Write([]byte("partial"))
		return errors.New("exit status 2: boom")
	})
	if _, err := RunScriptLimit(context.Background(), sshSource(), "false", 1000); err == nil || errors.Is(err, ErrOutputTooLarge) || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("got %v", err)
	}
}

func TestRunScriptLimitKillsRealProcess(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := RunScriptLimit(ctx, config.Source{}, "yes", 1<<20) // endless output
	if !errors.Is(err, ErrOutputTooLarge) || ctx.Err() != nil {
		t.Fatalf("got %v (ctx %v)", err, ctx.Err())
	}
}

func TestRunScriptLimitLargeStderrDoesNotStall(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// ~1 MiB of stderr, far past maxStderrBytes, then a real exit status.
	script := `i=0; while [ $i -lt 16384 ]; do echo 'permission denied: 0123456789012345678901234567890123456789012345' >&2; i=$((i+1)); done; echo out; exit 3`
	start := time.Now()
	out, err := RunScriptLimit(ctx, config.Source{}, script, 1<<20)
	if ctx.Err() != nil || time.Since(start) > 4*time.Second {
		t.Fatalf("stalled: %v after %s", ctx.Err(), time.Since(start))
	}
	if err == nil || !strings.Contains(err.Error(), "exit status 3") || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("exit status must survive: %.200v", err)
	}
	if len(err.Error()) > maxStderrBytes+100 {
		t.Fatalf("retained stderr not capped: %d bytes", len(err.Error()))
	}
	if out != nil {
		t.Fatalf("out on error: %q", out)
	}
}

func TestDiscardExcessNeverFails(t *testing.T) {
	w := &discardExcess{limit: 10}
	for i := 0; i < 5; i++ {
		if n, err := w.Write([]byte("abcdefgh")); n != 8 || err != nil {
			t.Fatalf("write %d: %d %v", i, n, err)
		}
	}
	if w.buf.Len() != 10 {
		t.Fatalf("kept %d", w.buf.Len())
	}
}

func TestBuildSSHArgsNoMultiplexByDefault(t *testing.T) {
	got := strings.Join(BuildSSHArgs(sshSource(), "cmd"), " ")
	if strings.Contains(got, "Control") || strings.Contains(got, "ConnectTimeout") {
		t.Fatalf("plain source must not multiplex: %q", got)
	}
}

func TestBuildSSHArgsMultiplex(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("never multiplexes on windows")
	}
	s := sshSource()
	s.Multiplex = true
	args := BuildSSHArgs(s, "cmd")
	got := strings.Join(args, " ")
	dir := defaultMuxDir()
	for _, w := range []string{"-o ConnectTimeout=10", "-o ControlMaster=auto", "-o ControlPersist=60", "-o ControlPath=" + dir + "/%C"} {
		if !strings.Contains(got, w) {
			t.Fatalf("missing %q in %q", w, got)
		}
	}
	if !strings.HasSuffix(got, "-- u@h cmd") {
		t.Fatalf("target and command must stay last: %q", got)
	}
	if len(dir)+1+40 > 104 {
		t.Fatalf("control path too long for a unix socket: %d", len(dir)+1+40)
	}
	fi, err := os.Lstat(dir)
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("dir %s: %v %v", dir, fi, err)
	}
}

func TestPrepareMuxDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix only")
	}
	base := t.TempDir()

	fresh := filepath.Join(base, "fresh")
	if got := PrepareMuxDir(fresh); got != fresh {
		t.Fatalf("fresh: %q", got)
	}
	if fi, _ := os.Stat(fresh); fi.Mode().Perm() != 0o700 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if got := PrepareMuxDir(fresh); got != fresh {
		t.Fatalf("existing good dir: %q", got)
	}

	open := filepath.Join(base, "open")
	if err := os.Mkdir(open, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := PrepareMuxDir(open); got != "" {
		t.Fatalf("wrong mode must fall back: %q", got)
	}

	link := filepath.Join(base, "link")
	if err := os.Symlink(fresh, link); err != nil {
		t.Fatal(err)
	}
	if got := PrepareMuxDir(link); got != "" {
		t.Fatalf("symlink must fall back: %q", got)
	}

	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := PrepareMuxDir(file); got != "" {
		t.Fatalf("regular file must fall back: %q", got)
	}
}

func withMuxDir(t *testing.T, dir string) {
	t.Helper()
	old := muxDirFunc
	muxDirFunc = func() string { return dir }
	t.Cleanup(func() { muxDirFunc = old })
}

// Multiplexed (plugin) sources always get a connect timeout and keepalives,
// even when the control-socket directory is unusable (or on Windows).
func TestBuildSSHArgsMultiplexWithoutMuxDir(t *testing.T) {
	withMuxDir(t, "")
	s := sshSource()
	s.Multiplex = true
	got := strings.Join(BuildSSHArgs(s, "cmd"), " ")
	for _, w := range []string{"-o ConnectTimeout=10", "-o ServerAliveInterval=5", "-o ServerAliveCountMax=2"} {
		if !strings.Contains(got, w) {
			t.Fatalf("missing %q in %q", w, got)
		}
	}
	if strings.Contains(got, "Control") {
		t.Fatalf("no usable mux dir must not add Control options: %q", got)
	}
	if !strings.HasSuffix(got, "-- u@h cmd") {
		t.Fatalf("target and command must stay last: %q", got)
	}
}

func TestBuildSSHArgsMultiplexHasServerAlive(t *testing.T) {
	withMuxDir(t, "/tmp/mcplv-test")
	s := sshSource()
	s.Multiplex = true
	got := strings.Join(BuildSSHArgs(s, "cmd"), " ")
	for _, w := range []string{"-o ConnectTimeout=10", "-o ServerAliveInterval=5", "-o ServerAliveCountMax=2", "-o ControlPath=/tmp/mcplv-test/%C"} {
		if !strings.Contains(got, w) {
			t.Fatalf("missing %q in %q", w, got)
		}
	}
	plain := strings.Join(BuildSSHArgs(sshSource(), "cmd"), " ")
	if strings.Contains(plain, "ServerAlive") {
		t.Fatalf("plain source must not get keepalives: %q", plain)
	}
}

func TestBuildSSHArgsTargetAfterDoubleDash(t *testing.T) {
	a := BuildSSHArgs(sshSource(), "cmd")
	n := len(a)
	if a[n-3] != "--" || a[n-2] != "u@h" || a[n-1] != "cmd" {
		t.Fatalf("tail = %q", a[n-3:])
	}
}

func TestBuildSSHArgsIsolated(t *testing.T) {
	s := sshSource()
	s.Isolated = true
	s.KnownHostsFile = "/p/known_hosts"
	got := strings.Join(BuildSSHArgs(s, "cmd"), " ")
	for _, w := range []string{"-F /dev/null", "-o IdentitiesOnly=yes", "-o UserKnownHostsFile=/p/known_hosts", "-o GlobalKnownHostsFile=/dev/null"} {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in %q", w, got)
		}
	}
	got = strings.Join(BuildSSHArgs(sshSource(), "cmd"), " ")
	for _, w := range []string{"-F", "IdentitiesOnly", "UserKnownHostsFile", "GlobalKnownHostsFile"} {
		if strings.Contains(got, w) {
			t.Errorf("non-isolated args contain %q: %q", w, got)
		}
	}
}

func TestBuildSSHArgsIsolatedAppliesToRemoteDocker(t *testing.T) {
	s := config.Source{Type: config.SourceDocker, ID: "d", Label: "D", Container: "c", Host: "h", User: "u", Isolated: true}
	if got := strings.Join(BuildSSHArgs(s, "cmd"), " "); !strings.Contains(got, "-F /dev/null") {
		t.Fatalf("remote docker must be isolated: %q", got)
	}
}

func TestBuildSSHArgsMuxDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("never multiplexes on windows")
	}
	s := sshSource()
	s.Multiplex = true
	s.MuxDir = "/tmp/a"
	if got := strings.Join(BuildSSHArgs(s, "cmd"), " "); !strings.Contains(got, "-o ControlPath=/tmp/a/%C") {
		t.Fatalf("MuxDir not used: %q", got)
	}
	s.MuxDir = ""
	if got := strings.Join(BuildSSHArgs(s, "cmd"), " "); !strings.Contains(got, "-o ControlPath="+defaultMuxDir()+"/%C") {
		t.Fatalf("shared dir not used: %q", got)
	}
}

func TestLocalRoot(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(root, "a.log"), []byte("A\n"), 0o644))
	must(os.Mkdir(filepath.Join(root, "sub"), 0o755))
	must(os.WriteFile(filepath.Join(root, "sub", "b.log"), []byte("B\n"), 0o644))
	must(os.WriteFile(filepath.Join(outside, "x.log"), []byte("X\n"), 0o644))
	must(os.WriteFile(filepath.Join(filepath.Dir(root), "x"), []byte("X\n"), 0o644))
	t.Cleanup(func() { _ = os.Remove(filepath.Join(filepath.Dir(root), "x")) })
	linked := true
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		linked = false
	}

	src := func(p, r string) config.Source {
		return config.Source{Type: config.SourceLocal, ID: "l", Label: "L", Path: p, Root: r}
	}
	for p, want := range map[string]string{filepath.Join(root, "a.log"): "A", filepath.Join(root, "sub", "b.log"): "B"} {
		c, err := ReadChunk(context.Background(), src(p, root), "", 10)
		if err != nil || strings.Join(c.Lines, "|") != want {
			t.Errorf("%s: %+v %v", p, c, err)
		}
		if err := Probe(src(p, root)); err != nil {
			t.Errorf("probe %s: %v", p, err)
		}
	}
	bad := []string{filepath.Join(root, "..", "x"), filepath.Join(outside, "x.log")}
	if linked {
		bad = append(bad, filepath.Join(root, "link", "x.log"))
	}
	for _, p := range bad {
		if _, err := ReadChunk(context.Background(), src(p, root), "", 10); err == nil {
			t.Errorf("read of %s allowed", p)
		}
		if Probe(src(p, root)) == nil {
			t.Errorf("probe of %s allowed", p)
		}
	}
	if linked {
		p := filepath.Join(root, "link", "x.log")
		c, err := ReadChunk(context.Background(), src(p, ""), "", 10)
		if err != nil || strings.Join(c.Lines, "|") != "X" {
			t.Errorf("without Root a symlink must work: %+v %v", c, err)
		}
	}
}

// sshG returns what ssh would use for these args, per `ssh -G`; it skips the
// test when ssh is not installed. The remote command is dropped.
func sshG(t *testing.T, args []string) map[string][]string {
	t.Helper()
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("ssh not installed")
	}
	out, err := exec.Command("ssh", append([]string{"-G"}, args[:len(args)-1]...)...).Output()
	if err != nil {
		t.Fatalf("ssh -G %q: %v", args, err)
	}
	m := map[string][]string{}
	for _, l := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(l, " "); ok {
			m[k] = append(m[k], v)
		}
	}
	return m
}

func isolatedSource() config.Source {
	s := sshSource()
	s.Isolated = true
	s.KnownHostsFile = "/p/known_hosts"
	return s
}

func TestIsolatedKeyIsTheOnlyIdentity(t *testing.T) {
	for name, key := range map[string]string{"set": "/k", "missing": "/nonexistent/key", "empty": ""} {
		s := isolatedSource()
		s.IdentityFile = key
		args := BuildSSHArgs(s, "cmd")
		if slices.Contains(args, "-i") {
			t.Errorf("%s: isolated must not use -i: %q", name, args)
		}
		g := sshG(t, args)
		want := "none"
		if key != "" {
			want = key
		}
		if got := g["identityfile"]; len(got) != 1 || got[0] != want {
			t.Errorf("%s: identityfile = %q, want only %q", name, got, want)
		}
		if g["identityagent"][0] != "none" || g["identitiesonly"][0] != "yes" {
			t.Errorf("%s: agent/identitiesonly: %v %v", name, g["identityagent"], g["identitiesonly"])
		}
	}
}

func TestIsolatedPathsWithSpaceAndPercent(t *testing.T) {
	s := isolatedSource()
	s.IdentityFile = "/a b/k%x"
	s.KnownHostsFile = "/p q/kh%h"
	g := sshG(t, BuildSSHArgs(s, "cmd"))
	// ssh keeps %% in IdentityFile until it is used (then it means '%').
	if got := g["identityfile"]; len(got) != 1 || got[0] != "/a b/k%%x" {
		t.Errorf("identityfile = %q", got)
	}
	if got := g["userknownhostsfile"]; len(got) != 1 || got[0] != "/p q/kh%h" {
		t.Errorf("userknownhostsfile = %q", got)
	}
}

func TestIsolatedWithoutKnownHostsFailsClosed(t *testing.T) {
	s := isolatedSource()
	s.KnownHostsFile = ""
	g := sshG(t, BuildSSHArgs(s, "cmd"))
	if g["userknownhostsfile"][0] != "/dev/null" || g["stricthostkeychecking"][0] != "true" {
		t.Fatalf("known hosts %v strict %v", g["userknownhostsfile"], g["stricthostkeychecking"])
	}
}

func TestIsolatedMultiplexNeedsOwnMuxDir(t *testing.T) {
	s := isolatedSource()
	s.Multiplex = true
	got := strings.Join(BuildSSHArgs(s, "cmd"), " ")
	if strings.Contains(got, "Control") || !strings.Contains(got, "ConnectTimeout=10") {
		t.Fatalf("no shared mux dir for isolated, keep timeouts: %q", got)
	}
	if runtime.GOOS == "windows" {
		return
	}
	s.MuxDir = "/tmp/a b/%x"
	g := sshG(t, BuildSSHArgs(s, "cmd"))
	if got := g["controlpath"]; len(got) != 1 || !strings.HasPrefix(got[0], "/tmp/a b/%x/") || strings.Contains(got[0], "%C") {
		t.Fatalf("controlpath = %q", got)
	}
}
