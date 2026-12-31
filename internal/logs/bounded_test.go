package logs

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
)

func TestProbeContext(t *testing.T) {
	type key struct{}
	ctx := context.WithValue(context.Background(), key{}, "mine")
	var out string
	var fail error
	withStream(t, func(ctx context.Context, name string, args []string, stdout io.Writer) error {
		if ctx.Value(key{}) != "mine" || name != "ssh" {
			t.Errorf("%s runs with another context", name)
		}
		_, _ = io.WriteString(stdout, out)
		return fail
	})
	src := sshSource()
	out = "ok\n"
	if err := ProbeContext(ctx, src); err != nil {
		t.Errorf("readable file: %v", err)
	}
	out, fail = errPrefix+"missing\n", errors.New("exit status 12")
	var missing *RemoteFileNotFoundError
	if err := ProbeContext(ctx, src); !errors.As(err, &missing) {
		t.Errorf("missing file: %v", err)
	}
	src.Type, src.Container = config.SourceDocker, "web"
	out = errPrefix + "inspect:Error: No such container: web\n"
	var gone *ContainerNotFoundError
	if err := ProbeContext(ctx, src); !errors.As(err, &gone) {
		t.Errorf("missing container: %v", err)
	}
	// A host that sends without end is cut off.
	out, fail = strings.Repeat("x", 2<<20), nil
	if err := ProbeContext(ctx, src); !errors.Is(err, ErrOutputTooLarge) {
		t.Errorf("endless answer: %v", err)
	}
	if _, err := ListDirContext(ctx, src, "/var"); !errors.Is(err, ErrOutputTooLarge) {
		t.Errorf("endless listing: %v", err)
	}
}

func TestListDirContextRemote(t *testing.T) {
	withStream(t, func(_ context.Context, _ string, args []string, stdout io.Writer) error {
		if cmd := args[len(args)-1]; !strings.Contains(cmd, "/var/log") {
			t.Errorf("command %q", cmd)
		}
		_, _ = io.WriteString(stdout, "b.log\nnginx/\na.log\n")
		return nil
	})
	got, err := ListDirContext(context.Background(), sshSource(), "/var/log")
	if want := []DirEntry{{"nginx", true}, {"a.log", false}, {"b.log", false}}; err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%v %v", got, err)
	}
}

func TestListDirContextStaysInRoot(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "logs")
	for _, d := range []string{filepath.Join(root, "sub"), filepath.Join(base, "secret", "deep")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "a.log"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"in": "sub", "out": filepath.Join(base, "secret")} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Skip("no symlinks:", err)
		}
	}
	loc := config.Source{Type: config.SourceLocal, Root: root}
	got, err := ListDirContext(context.Background(), loc, root)
	if want := []DirEntry{{"in", true}, {"sub", true}, {"a.log", false}, {"out", false}}; err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%v %v", got, err)
	}
	for _, dir := range []string{filepath.Join(root, "out"), filepath.Join(root, "out", "deep"), filepath.Join(root, ".."), filepath.Join(base, "secret")} {
		if got, err := ListDirContext(context.Background(), loc, dir); err == nil {
			t.Errorf("%s is listed: %v", dir, got)
		}
	}
	// Without a root nothing is local.
	if _, err := ListDirContext(context.Background(), config.Source{Type: config.SourceLocal}, root); err == nil {
		t.Error("a folder is listed without a root")
	}
}

// The local shell must not leave its children behind when the caller goes.
func TestBoundedEndsChildren(t *testing.T) {
	if !endsGroups {
		t.Skip("no process groups here")
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "alive")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := runBounded(ctx, config.Source{Type: config.SourceDocker}, "sleep 60 & echo $! > "+shellQuote(file)+".tmp; mv "+shellQuote(file)+".tmp "+shellQuote(file)+"; wait")
		done <- err
	}()
	var pid string
	for end := time.Now().Add(20 * time.Second); pid == "" && time.Now().Before(end); time.Sleep(time.Millisecond) {
		b, _ := os.ReadFile(file)
		pid = strings.TrimSpace(string(b))
	}
	if pid == "" {
		t.Fatal("the child did not start")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Error("no error")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the call waits for the child")
	}
	for end := time.Now().Add(20 * time.Second); alive(pid); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the child is still running")
		}
	}
}
