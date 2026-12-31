//go:build !windows

package hubcli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	stdlog "log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
)

func (h *hubProcess) logText() string {
	b, _ := os.ReadFile(filepath.Join(h.data, "hub.log"))
	return string(b)
}

var cursorIn = regexp.MustCompile(`"cursor\\*":\\*"([^"\\]+)`)

func TestServeShutdown(t *testing.T) {
	base := t.TempDir()
	data, logs := filepath.Join(base, "data"), filepath.Join(base, "logs")
	write(t, filepath.Join(logs, "app.log"), "first line\n")
	withStore(t, data, func(st *store.Store) {
		must(t, st.CreateGroup(store.Group{ID: "acme", Name: "Acme"}))
		must(t, st.CreateProject(store.Project{ID: "shop", GroupID: "acme", Name: "Shop"}))
		must(t, st.SetGrants("shop", store.Grants{Roots: []string{logs}}))
		must(t, st.Audit(store.AuditRow{Time: time.Now().AddDate(0, 0, -40), User: "x", Action: "old-row"}))
		must(t, st.Audit(store.AuditRow{Time: time.Now().AddDate(0, 0, -20), User: "x", Action: "new-row"}))
	})
	write(t, filepath.Join(data, "projects", "shop", "mcplogview.json"),
		`{"sources":[{"type":"local","id":"app","label":"App","path":"`+filepath.Join(logs, "app.log")+`"}]}`)
	// The folder was left open to others; the hub closes it.
	must(t, os.Chmod(data, 0o755))

	h := startHub(t, data, "HUB_AUDIT_DAYS=30",
		// Nobody listens there: the hub has to start without its provider.
		"HUB_OIDC_CORP_ISSUER=http://127.0.0.1:1", "HUB_OIDC_CORP_CLIENT_ID=hub", "HUB_OIDC_CORP_CLIENT_SECRET=provider-secret-x")
	secret := h.adminToken()
	// From the end of the file on, follow_log waits for a line that never comes.
	var cursor string
	eventually(t, "the project to be served", 20*time.Second, func() bool {
		status, body, err := h.call(t.Context(), secret, "shop", "read_log_chunk", `{"sourceId":"app"}`)
		if m := cursorIn.FindStringSubmatch(body); m != nil {
			cursor = m[1]
		}
		return err == nil && status == 200 && strings.Contains(body, "first line") && cursor != ""
	})

	followed := make(chan string, 1)
	go func() {
		_, body, err := h.call(context.Background(), secret, "shop", "follow_log", `{"sourceId":"app","timeoutMs":30000,"cursor":"`+cursor+`"}`)
		if err != nil {
			body += err.Error()
		}
		followed <- body
	}()
	eventually(t, "follow_log to run", 20*time.Second, func() bool { return strings.Contains(h.logText(), "tool=follow_log") })

	select {
	case body := <-followed:
		t.Fatal("follow_log did not wait: ", body)
	case <-time.After(200 * time.Millisecond): // it would have answered by now
	}

	begin := time.Now()
	must(t, h.cmd.Process.Signal(syscall.SIGTERM))
	select {
	case err := <-h.done:
		if err != nil {
			t.Errorf("exit after SIGTERM: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still running 10 s after SIGTERM")
	}
	if took := time.Since(begin); took < streamGrace {
		t.Errorf("stopped after %v: the open request had no time to finish", took)
	} else {
		t.Logf("stopped after %v", took.Round(time.Millisecond))
	}
	select {
	case <-followed:
	case <-time.After(5 * time.Second):
		t.Error("the open request did not end with the hub")
	}
	if _, err := http.Get(h.url + "/healthz"); err == nil {
		t.Error("the port is still open")
	}
	out := h.out.String()
	for _, want := range []string{"stopping", "stopped"} {
		if !strings.Contains(out, want) {
			t.Errorf("the output has no %q:\n%s", want, out)
		}
	}
	for _, s := range []string{secret, adminPassword, "provider-secret-x"} {
		if strings.Contains(out+h.logText(), s) {
			t.Errorf("a secret is in the log")
		}
	}

	withStore(t, data, func(st *store.Store) {
		rows, _, err := st.AuditLog("", 100, 0)
		must(t, err)
		seen := map[string]bool{}
		for _, r := range rows {
			seen[r.Action] = true
		}
		if seen["old-row"] || !seen["new-row"] {
			t.Errorf("audit rows after the start: %v", seen)
		}
	})
	for path, mode := range map[string]fs.FileMode{data: 0o700, filepath.Join(data, "hub.db"): 0o600, filepath.Join(data, "hub.log"): 0o600} {
		if st, err := os.Stat(path); err != nil || st.Mode().Perm() != mode {
			t.Errorf("%s: %v %v, want %v", filepath.Base(path), st.Mode(), err, mode)
		}
	}
}

// Without the local admin and before the first sign-in nobody can manage the hub.
func TestServeWarnsWithoutAdmin(t *testing.T) {
	h := startHub(t, filepath.Join(t.TempDir(), "data"), "HUB_ADMIN_USER=", "HUB_ADMIN_PASSWORD=",
		"HUB_OIDC_CORP_ISSUER=http://127.0.0.1:1", "HUB_OIDC_CORP_CLIENT_ID=hub", "HUB_OIDC_CORP_CLIENT_SECRET=provider-secret-x")
	must(t, h.cmd.Process.Signal(os.Interrupt))
	if err := <-h.done; err != nil {
		t.Error(err)
	}
	if !strings.Contains(h.out.String(), "WARNING: no enabled system administrator") {
		t.Errorf("no warning:\n%s", h.out)
	}
}

func TestServeSettingsError(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	out, err := program([]string{"serve"}, "HUB_DATA="+data, "HUB_PUBLIC_URL=https://hub.example",
		"HUB_ADMIN_USER=root", "HUB_ADMIN_PASSWORD=short-pw").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "HUB_ADMIN_PASSWORD") || strings.Contains(string(out), "short-pw") {
		t.Errorf("%v: %s", err, out)
	}
	if _, err := os.Stat(data); !errors.Is(err, fs.ErrNotExist) {
		t.Error("the data folder was made with wrong settings: ", err)
	}
}

type fakeAudit struct{ calls chan time.Time }

func (f fakeAudit) PurgeAudit(older time.Time) (int64, error) {
	f.calls <- older
	return 0, errors.New("busy")
}

func TestPurgeAtStartAndAtEveryTick(t *testing.T) {
	now := time.Date(2026, 5, 20, 8, 0, 0, 0, time.UTC)
	f, ticks := fakeAudit{make(chan time.Time)}, make(chan time.Time)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		purge(ctx, f, &hubLog{file: &memory{}, console: &strings.Builder{}}, 30, func() time.Time { return now }, ticks)
	}()
	for i := range 3 { // also after a failure
		if i > 0 {
			ticks <- now
		}
		if got, want := <-f.calls, now.AddDate(0, 0, -30); !got.Equal(want) {
			t.Errorf("purge %d: older than %v, want %v", i, got, want)
		}
	}
	cancel()
	<-done
	if purgeEvery != 24*time.Hour {
		t.Error("not daily: ", purgeEvery)
	}
}

func TestHealth(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			t.Error(r.URL.Path)
		}
		w.WriteHeader(status)
	}))
	addr := srv.Listener.Addr().String()
	t.Setenv("HUB_LISTEN", "0.0.0.0"+addr[strings.LastIndex(addr, ":"):])
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	if code, _, out := run("health"); code != 0 {
		t.Errorf("a running hub: %d %s", code, out)
	}
	status = http.StatusServiceUnavailable
	if code, _, _ := run("health"); code != 1 {
		t.Error("a failing hub is healthy")
	}
	srv.Close()
	if code, _, _ := run("health"); code != 1 {
		t.Error("a stopped hub is healthy")
	}
}

// memory is a log file in memory.
type memory struct{ strings.Builder }

func (m *memory) Info(s string)             { m.WriteString(s + "\n") }
func (m *memory) Error(s string, err error) { m.WriteString(s + " | " + err.Error() + "\n") }
func (m *memory) Close()                    {}

func TestPanicValueIsNotLogged(t *testing.T) {
	file, console := &memory{}, &strings.Builder{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("key-material-x\ngoroutine secret") }))
	srv.Config.ErrorLog = stdlog.New(httpErrors{&hubLog{file: file, console: console}}, "", 0)
	srv.Start()
	http.Get(srv.URL)
	srv.Close()
	got := file.String() + console.String()
	if !strings.Contains(got, "panic while serving") || !strings.Contains(got, "serve_test.go") || strings.Contains(got, "key-material-x") || strings.Contains(got, "secret") {
		t.Errorf("log after a panic:\n%s", got)
	}
}

// The hub's log is in English, whatever the pages are in.
func TestLogIsInEnglish(t *testing.T) {
	file, console := &memory{}, &strings.Builder{}
	l := &hubLog{file: file, console: console}
	both := lang.T("the key", "a kulcs")
	l.Info("WARNING " + both)
	l.Note(both)
	l.Error(both, fmt.Errorf("x: %w", errors.New(both)))
	if got := console.String(); strings.Contains(got, "kulcs") || strings.Count(got, "the key") != 4 || strings.Contains(fmt.Sprint(file), "kulcs") {
		t.Errorf("%q %v", got, file)
	}
	console.Reset()
	fail(console, errors.New(both))
	if got := console.String(); got != "mcplogview-hub: the key\n" {
		t.Errorf("%q", got)
	}
}
