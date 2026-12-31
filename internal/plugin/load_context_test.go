package plugin

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/skromesch/mcplogview-go/internal/config"
)

func TestLoadContextEndsLoading(t *testing.T) {
	dir := t.TempDir()
	src := `return { api_version = 1, setup = function() while true do end end }`
	if err := os.WriteFile(filepath.Join(dir, "loop.lua"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := NewHost(Options{LoadContext: ctx})
	defer h.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.Reload(config.Config{PluginDirs: []string{dir}, Plugins: []config.PluginRef{{Name: "loop"}}})
	}()
	time.AfterFunc(50*time.Millisecond, cancel)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("loading went on after the context ended")
	}
	if st := h.Status(); len(st) != 1 || st[0].OK {
		t.Errorf("%+v", st)
	}
}
