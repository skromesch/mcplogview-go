package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/plugin"
	"github.com/skromesch/mcplogview-go/internal/serverlog"
)

// quietPlugin has a source without lines and a tool that tells how often it
// was read.
const quietPlugin = `local reads = 0
return { api_version = 1, setup = function()
  mcp.source.register{ id = "quiet", label = "Quiet", children = function() return {} end,
    read = function() reads = reads + 1; return { lines = {}, eof = true } end }
  mcp.tool.register{ name = "reads", handler = function() return { n = reads } end }
end }`

func TestFollowPollsRemoteSourcesSlowly(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "quiet.lua"), []byte(quietPlugin), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cfg.Logging.Enabled = false
	cfg.PluginDirs = []string{dir}
	cfg.Plugins = []config.PluginRef{{Name: "quiet"}}
	// 3 s of following; the first read comes at once.
	for _, c := range []struct {
		min  time.Duration
		args map[string]any
		want string
	}{
		{0, map[string]any{"pollIntervalMs": 10}, `{"n":301}`}, // mcplogview
		{0, nil, `{"n":16}`},
		{time.Second, map[string]any{"pollIntervalMs": 10}, `{"n":4}`},
		{time.Second, nil, `{"n":4}`},
	} {
		synctest.Test(t, func(t *testing.T) {
			rt := NewRuntimeWith(cfg, serverlog.Noop(), plugin.Options{})
			defer rt.Close()
			rt.MinRemotePoll = c.min
			st, ct := mcp.NewInMemoryTransports()
			ss, err := New(rt).Connect(context.Background(), st, nil)
			if err != nil {
				t.Fatal(err)
			}
			cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(context.Background(), ct, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cs.Close(); _ = ss.Wait() }()
			args := map[string]any{"sourceId": "quiet", "timeoutMs": 3000}
			for k, v := range c.args {
				args[k] = v
			}
			if text, bad := call(t, cs, "follow_log", args); bad {
				t.Fatal(text)
			}
			if text, _ := call(t, cs, "reads", nil); text != c.want {
				t.Errorf("minimum %v, %v: %s, want %s", c.min, c.args, text, c.want)
			}
		})
	}
}

func TestPollInterval(t *testing.T) {
	ssh := config.Source{Type: config.SourceSSH, Host: "10.0.0.5"}
	farDocker := config.Source{Type: config.SourceDocker, Host: "10.0.0.5"}
	docker, local := config.Source{Type: config.SourceDocker}, config.Source{Type: config.SourceLocal}
	hub := &Runtime{MinRemotePoll: time.Second}
	for _, s := range []config.Source{ssh, farDocker, docker, local} {
		if got := (&Runtime{}).pollInterval(10, s.Remote()); got != 10*time.Millisecond {
			t.Errorf("mcplogview, %+v: %v", s, got)
		}
		want := 10 * time.Millisecond
		if s.Host != "" {
			want = time.Second
		}
		if got := hub.pollInterval(10, s.Remote()); got != want {
			t.Errorf("hub, %+v: %v", s, got)
		}
	}
	hub.MinRemotePoll = time.Millisecond
	if got := hub.pollInterval(200, true); got != 200*time.Millisecond {
		t.Errorf("a longer interval is kept: %v", got)
	}
}
