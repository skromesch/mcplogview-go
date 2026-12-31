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
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
)

// asRemote runs the remote commands on this machine, in a login shell with the
// given profile and with bin first in its PATH.
func asRemote(t *testing.T, profile, bin string) {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh here")
	}
	home := t.TempDir()
	if bin != "" {
		profile += "\nPATH=" + shellQuote(bin) + ":$PATH\n"
	}
	if err := os.WriteFile(filepath.Join(home, ".profile"), []byte(profile), 0o600); err != nil {
		t.Fatal(err)
	}
	command := func(ctx context.Context, args []string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "sh", "-c", args[len(args)-1])
		cmd.Env = append(os.Environ(), "HOME="+home)
		return cmd
	}
	oldRun, oldStream := sshRun, streamRun
	sshRun = func(ctx context.Context, args []string) ([]byte, error) { return output(command(ctx, args)) }
	streamRun = func(ctx context.Context, _ string, args []string, stdout io.Writer) error {
		return runStreaming(command(ctx, args), stdout)
	}
	t.Cleanup(func() { sshRun, streamRun = oldRun, oldStream })
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
}

// What the profile prints, even the lines of this program and without a
// newline at the end, is no part of the answer.
func TestNoisyProfileIsIgnored(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "docker"), `#!/bin/sh
case $1 in
container) echo id1;;
logs) echo "`+t1+` hi";;
ps) printf 'web\tnginx\tUp\n';;
esac
`)
	forged := beginPrefix + strings.Repeat("0", 32)
	asRemote(t, "echo Welcome; echo "+errPrefix+"missing; echo "+sizeHeaderPrefix+"99; echo "+forged+"; printf 'no newline'", dir)

	src := sshSource()
	src.Path = filepath.Join(dir, "it's a.log")
	text := forged + "\n" + sizeHeaderPrefix + "7\nlast\n"
	write(t, src.Path, text)
	r, err := ReadSSH(context.Background(), src, "", 10)
	if err != nil || strings.Join(r.Lines, "\n")+"\n" != text || !r.EOF {
		t.Errorf("file: %+v %v", r, err)
	}
	for name, probe := range map[string]func(config.Source) error{
		"Probe":        Probe,
		"ProbeContext": func(s config.Source) error { return ProbeContext(context.Background(), s) },
	} {
		if err := probe(src); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		gone := src
		gone.Path += ".gone"
		var missing *RemoteFileNotFoundError
		if err := probe(gone); !errors.As(err, &missing) {
			t.Errorf("%s of a missing file: %v", name, err)
		}
	}
	want := []DirEntry{{"docker", false}, {"it's a.log", false}}
	if got, err := ListDir(src, dir); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("ListDir: %v %v", got, err)
	}
	if got, err := ListDirContext(context.Background(), src, dir); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("ListDirContext: %v %v", got, err)
	}
	if out, err := RunScriptLimit(context.Background(), src, "echo x", 2); err != nil || string(out) != "x\n" {
		t.Errorf("RunScriptLimit: %q %v", out, err)
	}
	cont := dockerSrc()
	cont.Host = "h"
	if r, err := ReadDocker(context.Background(), cont, "", 10); err != nil || len(r.Lines) != 1 || r.Lines[0] != t1+" hi" {
		t.Errorf("docker: %+v %v", r, err)
	}
	if cs, err := ListContainers(cont); err != nil || len(cs) != 1 || cs[0].Name != "web" {
		t.Errorf("containers: %v %v", cs, err)
	}
	// the exit status is still the one of the script
	if _, err := ListDir(src, filepath.Join(dir, "gone")); err == nil {
		t.Error("a missing folder is listed")
	}
}

func TestProfileThatEndsTheShell(t *testing.T) {
	asRemote(t, "echo bye; exit 0", "")
	var invalid *InvalidSSHResponseError
	if _, err := ReadSSH(context.Background(), sshSource(), "", 1); !errors.As(err, &invalid) {
		t.Errorf("ReadSSH: %v", err)
	}
	if err := ProbeContext(context.Background(), sshSource()); !errors.As(err, &invalid) {
		t.Errorf("ProbeContext: %v", err)
	}
}

func TestAfterLineInAnyPieces(t *testing.T) {
	for size := 1; size < 12; size++ {
		out := &capWriter{limit: 100}
		w := &afterLine{line: []byte("ab:1\n"), out: out}
		for in := []byte("abab:ab:1\nx ab:1\ny"); len(in) > 0; {
			n := min(size, len(in))
			if k, err := w.Write(in[:n]); k != n || err != nil {
				t.Fatal(k, err)
			}
			in = in[n:]
		}
		if got := out.buf.String(); got != "x ab:1\ny" {
			t.Errorf("pieces of %d: %q", size, got)
		}
	}
}

func TestReadSSHLineLongerThanTheLimit(t *testing.T) {
	asRemote(t, "", "")
	src := sshSource()
	src.Path = filepath.Join(t.TempDir(), "a.log")
	text := strings.Repeat("x", maxSSHBytes+100) + "\nnext\n"
	write(t, src.Path, text)
	r1, err := ReadSSH(context.Background(), src, "", 10)
	if err != nil || len(r1.Lines) != 1 || len(r1.Lines[0]) != maxSSHBytes || r1.EOF {
		t.Fatalf("%d lines, eof %v, %v", len(r1.Lines), r1.EOF, err)
	}
	r2, err := ReadSSH(context.Background(), src, r1.Cursor, 10)
	if err != nil || len(r2.Lines) != 2 || r1.Lines[0]+r2.Lines[0]+"\n"+r2.Lines[1]+"\n" != text || !r2.EOF {
		t.Fatalf("%d lines, eof %v, %v", len(r2.Lines), r2.EOF, err)
	}
}

func TestReadSSHStartsAgainInAReplacedFile(t *testing.T) {
	asRemote(t, "", "")
	dir := t.TempDir()
	file := filepath.Join(dir, "a.log")
	src := sshSource()
	src.Path = filepath.Join(dir, "current") // a link, as many daemons keep one
	if err := os.Symlink(file, src.Path); err != nil {
		t.Skip("no symlinks:", err)
	}
	read := func(cursor string) (string, string) {
		t.Helper()
		r, err := ReadSSH(context.Background(), src, cursor, 10)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(r.Lines, ","), r.Cursor
	}
	write(t, file, "one\ntwo\n")
	_, cursor := read("")
	old := encodeCursor(map[string]any{"source": sourceFingerprint(src), "offset": 8}) // of a version without inodes
	write(t, file, "one\ntwo\nthree\n")
	for name, c := range map[string]string{"new": cursor, "old": old} {
		if got, _ := read(c); got != "three" {
			t.Errorf("%s cursor, same file: %q", name, got)
		}
	}
	if err := os.Rename(file, file+".1"); err != nil {
		t.Fatal(err)
	}
	write(t, file, "a new and longer file\nsecond\n")
	if got, _ := read(cursor); got != "a new and longer file,second" {
		t.Errorf("replaced file: %q", got)
	}

	// Without inodes the size decides, as before.
	bin := t.TempDir()
	write(t, filepath.Join(bin, "ls"), "#!/bin/sh\nexit 1\n")
	asRemote(t, "", bin)
	write(t, file, "one\ntwo\nthree\n")
	if got, c := read(cursor); got != "three" {
		t.Errorf("no inode: %q", got)
	} else if got, _ := read(c); got != "" {
		t.Errorf("no inode, at the end: %q", got)
	}
}

func TestFolderIsNoLog(t *testing.T) {
	asRemote(t, "", "")
	dir := t.TempDir()
	remote := sshSource()
	remote.Path = dir
	for _, src := range []config.Source{remote, {Type: config.SourceLocal, Path: dir}} {
		var folder *IsFolderError
		if err := Probe(src); !errors.As(err, &folder) || !strings.Contains(err.Error(), "is a folder") {
			t.Errorf("%s: %v", src.Type, err)
		}
	}
}

func TestListDirRemoteFollowsLinksToFolders(t *testing.T) {
	asRemote(t, "", "")
	dir := filepath.Join(t.TempDir(), "it's here")
	for _, d := range []string{"real dir", " lead"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(dir, `a\b.log`), "")
	for link, to := range map[string]string{"app": "real dir", "app.log": `a\b.log`, "broken": "gone"} {
		if err := os.Symlink(to, filepath.Join(dir, link)); err != nil {
			t.Skip("no symlinks:", err)
		}
	}
	got, err := ListDir(sshSource(), dir)
	want := []DirEntry{{" lead", true}, {"app", true}, {"real dir", true}, {`a\b.log`, false}, {"app.log", false}, {"broken", false}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%v %v", got, err)
	}
}

// A docker command that hangs keeps the pipes of its killed shell.
func TestLocalRunEndsWithItsContext(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh here")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := localRun(ctx, "sleep 20; echo x")
	if took := time.Since(start); err == nil || took > 10*time.Second {
		t.Errorf("%v after %v", err, took)
	}
}

// ssh itself is done; only a process it left behind keeps stderr open.
func TestProcessLeftBehindIsNoError(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh here")
	}
	script := "sleep 8 >/dev/null & echo done"
	if out, err := output(exec.Command("sh", "-c", script)); err != nil || string(out) != "done\n" {
		t.Errorf("output: %q %v", out, err)
	}
	var b bytes.Buffer
	if err := runStreaming(exec.Command("sh", "-c", script), &b); err != nil || b.String() != "done\n" {
		t.Errorf("runStreaming: %q %v", b.String(), err)
	}
	if _, err := output(exec.Command("sh", "-c", "sleep 8 >/dev/null & echo no >&2; exit 3")); err == nil || !strings.Contains(err.Error(), "exit status 3") {
		t.Errorf("a failure stays one: %v", err)
	}
}

func TestRealDockerBurst(t *testing.T) {
	requireDocker(t)
	name := "mcplogview-it-burst-" + fmt.Sprint(time.Now().UnixNano())
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })
	if out, err := exec.Command("docker", "run", "--name", name, "alpine:latest", "sh", "-c",
		"seq 1 1000; yes same | head -n 1000; seq 1 500 >&2; printf end").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	want, err := exec.Command("sh", "-c", "docker logs --timestamps "+name+" 2>&1").Output()
	if err != nil {
		t.Fatal(err)
	}
	src := dockerSrc()
	src.Container = name
	for _, maxLines := range []int{1, 100, 500} {
		cursor, got := "", ""
		for i := 0; ; i++ {
			r, err := ReadChunk(context.Background(), src, cursor, maxLines)
			if err != nil {
				t.Fatal(err)
			}
			got += strings.Join(r.Lines, "\n")
			cursor = r.Cursor
			if r.EOF || maxLines == 1 && i == 200 {
				break
			}
			got += "\n"
		}
		if !strings.HasPrefix(string(want), got) || maxLines > 1 && got != string(want) {
			t.Errorf("maxLines %d: %d lines, want %d", maxLines, strings.Count(got, "\n"), strings.Count(string(want), "\n"))
		}
	}
}
