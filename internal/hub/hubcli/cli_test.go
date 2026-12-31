package hubcli

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

// asProgram makes the test binary behave as the program itself.
const asProgram = "HUBCLI_TEST_AS_PROGRAM"

const adminPassword = "only-for-this-test-1"

func TestMain(m *testing.M) {
	if os.Getenv(asProgram) != "" {
		os.Exit(Run(os.Args[1:], os.Stdout, os.Stderr))
	}
	// The import looks at the ssh config of the user, which must not be the one
	// of whoever runs the tests.
	home, err := os.MkdirTemp("", "hubcli")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", home)
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, path, text string) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(path), 0o700))
	must(t, os.WriteFile(path, []byte(text), 0o600))
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	must(t, err)
	return string(b)
}

func run(args ...string) (code int, stdout, stderr string) {
	var o, e bytes.Buffer
	code = Run(args, &o, &e)
	return code, o.String(), e.String()
}

func withStore(t *testing.T, data string, f func(st *store.Store)) {
	t.Helper()
	st, err := store.Open(filepath.Join(data, "hub.db"), time.Now)
	must(t, err)
	defer st.Close()
	f(st)
}

// hubProcess is a hub in a process of its own.
type hubProcess struct {
	t    *testing.T
	cmd  *exec.Cmd
	data string
	url  string
	out  *bytes.Buffer // to be read after done
	done chan error
}

func program(args []string, env ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], args...)
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "HUB_") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	cmd.Env = append(append(cmd.Env, asProgram+"=1"), env...)
	return cmd
}

var listening = regexp.MustCompile(`listening on (127\.0\.0\.1:\d+)`)

func startHub(t *testing.T, data string, env ...string) *hubProcess {
	t.Helper()
	h := &hubProcess{t: t, data: data, out: &bytes.Buffer{}, done: make(chan error, 1)}
	h.cmd = program([]string{"serve"}, append([]string{"HUB_DATA=" + data, "HUB_LISTEN=127.0.0.1:0",
		"HUB_PUBLIC_URL=http://hub.example", "HUB_ALLOW_HTTP=true",
		"HUB_ADMIN_USER=root", "HUB_ADMIN_PASSWORD=" + adminPassword}, env...)...)
	pipe, err := h.cmd.StderrPipe()
	must(t, err)
	must(t, h.cmd.Start())
	t.Cleanup(func() { h.cmd.Process.Kill() })
	addr := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(pipe)
		for sc.Scan() {
			fmt.Fprintln(h.out, sc.Text())
			if m := listening.FindStringSubmatch(sc.Text()); m != nil {
				addr <- m[1]
			}
		}
		h.done <- h.cmd.Wait()
	}()
	select {
	case a := <-addr:
		h.url = "http://" + a
	case err := <-h.done:
		t.Fatalf("the hub ended: %v\n%s", err, h.out)
	case <-time.After(30 * time.Second):
		t.Fatal("the hub did not start")
	}
	return h
}

// adminToken makes a token of the local admin, who may read every project.
func (h *hubProcess) adminToken() (secret string) {
	h.t.Helper()
	withStore(h.t, h.data, func(st *store.Store) {
		var err error
		secret, _, err = st.CreateToken(store.LocalAdminID, "test", 30)
		must(h.t, err)
	})
	return secret
}

// call calls a tool the way a 2026-07-28 client does.
func (h *hubProcess) call(ctx context.Context, secret, project, tool, args string) (status int, body string, err error) {
	const version = "2026-07-28"
	req, err := http.NewRequestWithContext(ctx, "POST", h.url+"/p/"+project+"/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"`+version+
			`","io.modelcontextprotocol/clientCapabilities":{}},"name":"`+tool+`","arguments":`+args+`}}`))
	if err != nil {
		return 0, "", err
	}
	for k, v := range map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream",
		"Authorization": "Bearer " + secret, "Mcp-Protocol-Version": version, "Mcp-Method": "tools/call", "Mcp-Name": tool} {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), err
}

func eventually(t *testing.T, what string, limit time.Duration, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatal("timed out waiting for: ", what)
}

func TestCommandLine(t *testing.T) {
	for _, c := range []struct {
		args []string
		code int
	}{
		{nil, 2}, {[]string{"nonsense"}, 2}, {[]string{"serve", "extra"}, 2}, {[]string{"serve", "--nonsense"}, 2},
		{[]string{"import"}, 2}, {[]string{"import", "dir"}, 2}, {[]string{"help"}, 0}, {[]string{"version"}, 0},
		{[]string{"import", "--help"}, 0},
	} {
		if code, out, errOut := run(c.args...); code != c.code || out+errOut == "" {
			t.Errorf("%q: exit code %d, want %d; %s%s", c.args, code, c.code, out, errOut)
		}
	}
}

// The local program must stay small and free of what only the hub needs.
func TestCoreHasNoHubDeps(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "github.com/skromesch/mcplogview-go/cmd/mcplogview").Output()
	must(t, err)
	if !strings.Contains(string(out), "mcplogview-go/internal/server\n") {
		t.Fatalf("unexpected list:\n%s", out)
	}
	for dep := range strings.Lines(string(out)) {
		for _, no := range []string{"/internal/hub", "modernc.org/sqlite", "go-oidc"} {
			if strings.Contains(dep, no) {
				t.Error("cmd/mcplogview depends on ", dep)
			}
		}
	}
}
