//go:build unix

package cli

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// onLine calls do once, when the program prints a line with the text.
type onLine struct {
	text string
	do   func()
	once sync.Once
}

func (w *onLine) Write(p []byte) (int, error) {
	if strings.Contains(string(p), w.text) {
		w.once.Do(func() {
			if w.do != nil {
				w.do()
			}
		})
	}
	return len(p), nil
}

// The config changes after serve has read it and before it watches the file.
func TestServeSeesAChangeMadeWhileItStarts(t *testing.T) {
	sandbox(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	p := filepath.Join(t.TempDir(), "c.json")
	put := func(token string) {
		text := fmt.Sprintf(`{"logging":{"enabled":false},"transport":{"mode":"http","port":%d,"authToken":%q},"sources":[]}`, port, token)
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Error(err)
		}
	}
	put("old-token-0123456789")
	status := func(token string) int {
		req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/mcp", port), strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	done := make(chan int, 1)
	go func() {
		done <- runServe([]string{"--config", p}, &onLine{text: "mcplogview: config ", do: func() { put("new-token-0123456789-longer") }})
	}()
	wait := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(15 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				t.Errorf("no %s", what)
				return
			}
		}
	}
	wait("answer", func() bool { return status("old-token-0123456789") != 0 })
	wait("new token", func() bool { return status("new-token-0123456789-longer") != http.StatusUnauthorized })
	if got := status("old-token-0123456789"); got != http.StatusUnauthorized {
		t.Errorf("the old token gives %d", got)
	}
	// The server answered, so it handles signals by now.
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != 0 {
		t.Errorf("exit %d", code)
	}
}

// serve warns once about each plugin that is switched on, and loads them all.
func TestServeWarnsAboutPlugins(t *testing.T) {
	work := sandbox(t)
	for name, text := range map[string]string{"bad": "{", "needy": `{"options":{"region":{"type":"string","required":true}}}`, "off": "{"} {
		dir := filepath.Join(work, "plugins", name)
		_ = os.MkdirAll(dir, 0o755)
		_ = os.WriteFile(filepath.Join(dir, "init.lua"), []byte("return { api_version = 1 }"), 0o600)
		_ = os.WriteFile(filepath.Join(dir, "plugin.json"), []byte(text), 0o600)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	log := filepath.Join(work, "self.log")
	text := fmt.Sprintf(`{"logging":{"enabled":true,"path":%q},"transport":{"mode":"http","port":%d,"authToken":"token-0123456789-longer"},"plugins":[{"name":"bad"},{"name":"needy"},{"name":"off","enabled":false}]}`, log, port)
	p := filepath.Join(work, "c.json")
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() { done <- runServe([]string{"--config", p}, new(onLine)) }()
	for end := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
			c.Close()
			break
		}
		if time.Now().After(end) {
			t.Fatal("no answer")
		}
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != 0 {
		t.Errorf("exit %d", code)
	}
	b, _ := os.ReadFile(log)
	if got := string(b); strings.Count(got, "warning: plugin bad:") != 1 || strings.Count(got, "warning: plugin needy:") != 1 || strings.Contains(got, "plugin off") {
		t.Error(got)
	}
}
